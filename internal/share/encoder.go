package share

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// encoderName is the program in native/macos-encoder. It compresses pictures
// on the media engine of the Mac. Other hosts, and Macs without it, use the
// JPEG encoder of the Go library.
const encoderName = "clivm-macos-encoder"

// findEncoder looks next to the daemon, in the setup folder and in PATH.
var findEncoder = sync.OnceValue(func() string {
	if runtime.GOOS != "darwin" {
		return ""
	}
	var dirs []string
	if self, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(self); err == nil {
			self = real
		}
		dirs = append(dirs, filepath.Dir(self))
	}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".clivm", "bin"))
	}
	for _, dir := range dirs {
		if path, err := exec.LookPath(filepath.Join(dir, encoderName)); err == nil {
			return path
		}
	}
	path, _ := exec.LookPath(encoderName)
	return path
})

const (
	codecH264 = 1
	codecJPEG = 2
)

// maxEncodeTime bounds one picture. The first one also starts the encoder.
const maxEncodeTime = 3 * time.Second

// hardware is one viewer's encoder process. H.264 pictures build on earlier
// ones, so viewers with links of different speed cannot share it.
type hardware struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	in     *os.File
	out    *os.File
	err    error // set once the process is unusable
	exited chan struct{}
}

type encodeRequest struct {
	Codec, Key    uint8
	Quality       uint16 // JPEG, 1 to 100
	Width, Height uint32
	Bitrate       uint32 // H.264
}

type encodeReply struct {
	Status, Key uint8
	_           uint16
	Size        uint32
}

func startHardware(path string) (*hardware, error) {
	if path == "" {
		return nil, errors.ErrUnsupported
	}
	childIn, in, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	out, childOut, err := os.Pipe()
	if err != nil {
		childIn.Close()
		in.Close()
		return nil, err
	}
	cmd := exec.Command(path)
	cmd.Stdin, cmd.Stdout = childIn, childOut
	err = cmd.Start()
	childIn.Close()
	childOut.Close()
	if err != nil {
		in.Close()
		out.Close()
		return nil, err
	}
	h := &hardware{cmd: cmd, in: in, out: out, exited: make(chan struct{})}
	go func() {
		defer close(h.exited)
		cmd.Wait()
	}()
	return h, nil
}

// encode compresses img, which must have no gaps between rows. It returns no
// data for a picture that the encoder left out to keep to the bit rate.
func (h *hardware) encode(req encodeRequest, img *image.RGBA) (data []byte, key bool, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return nil, false, h.err
	}
	size := img.Rect.Size()
	if img.Stride != size.X*4 || len(img.Pix) != size.X*size.Y*4 {
		return nil, false, errors.New("picture has gaps between rows")
	}
	req.Width, req.Height = uint32(size.X), uint32(size.Y)
	deadline := time.Now().Add(maxEncodeTime)
	h.in.SetWriteDeadline(deadline)
	h.out.SetReadDeadline(deadline)
	head, _ := binary.Append(nil, binary.LittleEndian, req)
	var reply encodeReply
	if _, err = h.in.Write(head); err == nil {
		if _, err = h.in.Write(img.Pix); err == nil {
			err = binary.Read(h.out, binary.LittleEndian, &reply)
		}
	}
	if err == nil && reply.Size > 64<<20 {
		err = errors.New("oversized reply")
	}
	if err == nil {
		data = make([]byte, reply.Size)
		_, err = io.ReadFull(h.out, data)
	}
	if err != nil {
		// The two sides no longer agree on where a message starts.
		h.err = fmt.Errorf("%s: %w", encoderName, err)
		h.cmd.Process.Kill()
		return nil, false, h.err
	}
	if reply.Status != 0 {
		return nil, false, fmt.Errorf("%s: %.200s", encoderName, data)
	}
	return data, reply.Key != 0, nil
}

func (h *hardware) close() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.err = os.ErrClosed
	h.in.Close()
	h.out.Close()
	select {
	case <-h.exited:
	case <-time.After(time.Second):
		h.cmd.Process.Kill()
		<-h.exited
	}
}

// detail is what a viewer gets at one congestion level.
type detail struct {
	quality int    // JPEG
	bitrate uint32 // H.264
	half    bool   // half-size JPEG
}

var details = [...]detail{{80, 8e6, false}, {60, 3e6, false}, {50, 1e6, true}}

const refinedQuality = 92

// moving returns the detail for a picture among many. Three bits per pixel and
// second look the same as more: 47.6 dB instead of 49 for a dragged window. Below
// two, the media engine starts to leave out pictures. The repeats after the
// last picture use the full rate.
func (d detail) moving(size image.Point) detail {
	d.bitrate = min(d.bitrate, max(2e6, uint32(size.X*size.Y*3)))
	return d
}

// flow notices small changes that follow each other for so long that H.264
// would take less than a JPEG region for each. A caret or typed text does not
// get there, and stays sharp.
type flow struct {
	start, last time.Time
	spent       int // bytes of JPEG since start
	heavy       bool
}

const flowPause = 250 * time.Millisecond

func (f *flow) next(now time.Time) (heavy bool) {
	if now.Sub(f.last) > flowPause {
		*f = flow{start: now}
	}
	f.last = now
	return f.heavy
}

func (f *flow) add(bytes int, bitrate uint32) {
	f.spent += bytes
	if budget := (f.last.Sub(f.start) + flowPause).Seconds() * float64(bitrate) / 8; float64(f.spent) > budget {
		f.heavy = true
	}
}

// coder compresses pictures for one viewer. Small changes are JPEG regions,
// which cost little and stay sharp. When much of the screen moves, H.264 is
// many times smaller, as it describes where the old pixels went.
type coder struct {
	video atomic.Bool // the viewer can decode H.264
	key   atomic.Bool // it needs a key picture first
	// scratch holds the pixels being compressed. A screen takes megabytes, up
	// to 60 times per second.
	scratch []byte
	flow    flow

	mu      sync.Mutex
	hw      *hardware
	warm    map[uint8]image.Point // picture size each codec is ready for
	warming bool
	failed  map[uint8]int
	closed  bool
	work    sync.WaitGroup
}

func newCoder() *coder {
	e := &coder{warm: map[uint8]image.Point{}, failed: map[uint8]int{}}
	e.key.Store(true)
	return e
}

func (e *coder) close() {
	e.mu.Lock()
	e.closed = true
	hw := e.hw
	e.mu.Unlock()
	hw.close()
	e.work.Wait()
}

const maxEncoderFailures = 3

// ready returns the encoder if it can take a picture of this size at once.
// Starting it takes up to half a second, so that happens in the background
// while the Go encoder serves the viewer.
func (e *coder) ready(codec uint8, size image.Point) *hardware {
	e.mu.Lock()
	defer e.mu.Unlock()
	// H.264 halves the colour resolution and needs even sizes.
	if e.closed || e.failed[codec] >= maxEncoderFailures || size.X%2+size.Y%2 != 0 || size.X < 64 || size.Y < 64 || findEncoder() == "" {
		return nil
	}
	if e.warm[codec] == size {
		return e.hw
	}
	if !e.warming {
		e.warming = true
		e.work.Add(1)
		go e.warmUp(codec, size)
	}
	return nil
}

func (e *coder) warmUp(codec uint8, size image.Point) {
	defer e.work.Done()
	e.mu.Lock()
	hw := e.hw
	var err error
	if hw == nil && !e.closed {
		if hw, err = startHardware(findEncoder()); err == nil {
			e.hw = hw
		}
	}
	closed := e.closed
	e.mu.Unlock()
	if err == nil && !closed {
		_, _, err = hw.encode(encodeRequest{Codec: codec, Key: 1, Quality: 80, Bitrate: details[0].bitrate},
			image.NewRGBA(image.Rectangle{Max: size}))
	}
	e.mu.Lock()
	e.warming = false
	if err == nil {
		e.warm[codec] = size
	}
	e.mu.Unlock()
	if codec == codecH264 {
		e.key.Store(true)
	}
	if err != nil {
		e.fail(codec, hw)
	}
}

// fail makes the Go encoder take over, for good after a few failures.
func (e *coder) fail(codec uint8, hw *hardware) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.failed[codec]++
	delete(e.warm, codec)
	if hw != nil && hw == e.hw && hw.broken() {
		e.hw = nil
		clear(e.warm)
		e.work.Add(1)
		go func() { defer e.work.Done(); hw.close() }()
	}
}

func (h *hardware) broken() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.err != nil
}

// codecFor picks the media engine codec for a change, or 0 for the Go
// encoder, which is quicker for small regions.
func (e *coder) codecFor(area, bounds image.Rectangle, d detail, heavy bool) uint8 {
	changed, all := area.Dx()*area.Dy(), bounds.Dx()*bounds.Dy()
	switch {
	case all == 0 || changed == 0:
		return 0
	case e.video.Load() && (heavy || changed*8 >= all):
		return codecH264
	case !e.video.Load() && changed*2 >= all && !d.half:
		return codecJPEG
	}
	return 0
}

// next compresses what changed on c since picture seq. ok is false if the
// picture has to wait for the bit rate; nil means that nothing changed.
func (e *coder) next(c *screen, seq uint64, d detail) (p *picture, ok bool) {
	area, bounds := c.changed(seq)
	d = d.moving(bounds.Size())
	heavy := e.flow.next(time.Now())
	if codec := e.codecFor(area, bounds, d, heavy); codec != 0 {
		if hw := e.ready(codec, bounds.Size()); hw != nil {
			if p, ok, err := e.whole(hw, codec, c, seq, d); err == nil {
				return p, ok
			}
		}
	}
	p, pixels := c.grab(seq, image.Rectangle{}, &e.scratch)
	if p = still(p, pixels, d.quality, d.half); p != nil {
		e.flow.add(len(p.data), d.bitrate)
	}
	return p, true
}

// again repeats the current picture as H.264, or returns nil if it cannot.
func (e *coder) again(c *screen, seq uint64, d detail) *picture {
	_, bounds := c.changed(seq)
	if !e.video.Load() || bounds.Empty() {
		return nil
	}
	hw := e.ready(codecH264, bounds.Size())
	if hw == nil {
		return nil
	}
	p, _, _ := e.whole(hw, codecH264, c, seq, d)
	return p
}

// whole sends the whole picture through the media engine.
func (e *coder) whole(hw *hardware, codec uint8, c *screen, seq uint64, d detail) (*picture, bool, error) {
	_, bounds := c.changed(seq)
	p, pixels := c.grab(seq, bounds, &e.scratch)
	if p == nil {
		return nil, true, nil
	}
	if pixels == nil {
		return p, true, nil
	}
	req := encodeRequest{Codec: codec, Quality: uint16(d.quality), Bitrate: d.bitrate}
	if codec == codecH264 && e.key.Swap(false) {
		req.Key = 1
	}
	data, key, err := hw.encode(req, pixels)
	if err != nil || len(data) == 0 {
		if req.Key == 1 {
			e.key.Store(true)
		}
		if err != nil {
			e.fail(codec, hw)
		}
		return nil, false, err
	}
	p.data, p.format, p.hardware = data, "jpeg", true
	if codec == codecH264 {
		p.format = "h264"
		if key {
			p.format = "h264-key"
		}
	}
	return p, true, nil
}

// still compresses pixels as JPEG in this process.
func still(p *picture, pixels *image.RGBA, quality int, half bool) *picture {
	if p == nil || pixels == nil {
		return p
	}
	if half && p.rect.Dx() >= 32 && p.rect.Dy() >= 32 {
		pixels = halve(pixels, pixels.Rect)
	}
	var buf bytes.Buffer
	if jpeg.Encode(&buf, pixels, &jpeg.Options{Quality: quality}) != nil {
		return nil
	}
	p.format, p.data = "jpeg", buf.Bytes()
	return p
}
