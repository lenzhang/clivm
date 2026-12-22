package share

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"io"
	"os"
	"testing"
	"time"

	"clivm/internal/protocol"
)

// The test binary acts as the encoder when this is set.
const fakeEncoderEnv = "CLIVM_TEST_FAKE_ENCODER"

func TestMain(m *testing.M) {
	if mode := os.Getenv(fakeEncoderEnv); mode != "" {
		fakeEncoder(mode)
		return
	}
	// Results must not depend on what is installed on this host.
	real := findEncoder()
	realEncoder, findEncoder = real, func() string { return "" }
	os.Exit(m.Run())
}

var realEncoder string

// fakeEncoder answers with a line that names the request.
func fakeEncoder(mode string) {
	for n := 1; ; n++ {
		var req encodeRequest
		if binary.Read(os.Stdin, binary.LittleEndian, &req) != nil {
			return
		}
		io.CopyN(io.Discard, os.Stdin, int64(req.Width)*int64(req.Height)*4)
		data := fmt.Appendf(nil, "codec %d key %d %dx%d rate %d", req.Codec, req.Key, req.Width, req.Height, req.Bitrate)
		reply := encodeReply{Key: req.Key}
		switch {
		case mode == "refuse":
			reply.Status, data = 1, []byte("no media engine")
		case mode == "crash" && n > 1:
			os.Exit(3)
		case mode == "drop" && n == 2:
			data = nil
		}
		reply.Size = uint32(len(data))
		binary.Write(os.Stdout, binary.LittleEndian, reply)
		os.Stdout.Write(data)
	}
}

func useFakeEncoder(t *testing.T, mode string) {
	t.Helper()
	t.Setenv(fakeEncoderEnv, mode)
	old := findEncoder
	findEncoder = func() string { return os.Args[0] }
	t.Cleanup(func() { findEncoder = old })
}

func encoderScreen() (*screen, func(image.Rectangle)) {
	d := newLiveDevice()
	c := newScreen()
	paint := func(r image.Rectangle) {
		d.paint(r, color.Gray{uint8(c.seq * 40)})
		f, _ := (*liveSession)(d).NextFrame(context.Background())
		c.publish(f, 0)
	}
	paint(d.img.Rect)
	return c, paint
}

// warm waits until the encoder has started for codec.
func warm(t *testing.T, e *coder, codec uint8, size image.Point) {
	t.Helper()
	eventually(t, 5*time.Second, func() bool { return e.ready(codec, size) != nil })
}

func TestCoderPicksCodec(t *testing.T) {
	useFakeEncoder(t, "ok")
	c, paint := encoderScreen()
	full := image.Rect(0, 0, 320, 640)
	e := newCoder()
	defer e.close()
	// The Go encoder serves the viewer while the media engine starts.
	if p, ok := e.next(c, 0, details[0]); !ok || p.format != "jpeg" || p.hardware {
		t.Fatalf("%+v", p)
	}
	warm(t, e, codecJPEG, full.Max)
	shown := c.seq
	paint(full)
	if p, _ := e.next(c, shown, details[0]); p.format != "jpeg" || !p.hardware || p.rect != full {
		t.Fatalf("%+v", p)
	}

	e.video.Store(true)
	warm(t, e, codecH264, full.Max)
	shown = c.seq
	paint(full)
	p, _ := e.next(c, shown, details[0])
	if p.format != "h264-key" || string(p.data) != "codec 1 key 1 320x640 rate 2000000" {
		t.Fatalf("%s %s", p.format, p.data)
	}
	shown = c.seq
	paint(image.Rect(0, 0, 320, 200))
	p, _ = e.next(c, shown, details[2])
	if p.format != "h264" || p.rect != full || string(p.data) != "codec 1 key 0 320x640 rate 1000000" {
		t.Fatalf("%s %v %s", p.format, p.rect, p.data)
	}
	// A key press changes little: only that region, without the encoder.
	shown = c.seq
	paint(image.Rect(100, 100, 120, 120))
	if p, _ = e.next(c, shown, details[0]); p.format != "jpeg" || p.hardware || p.rect != image.Rect(96, 96, 128, 128) {
		t.Fatalf("%s %v", p.format, p.rect)
	}
	e.flow = flow{heavy: true, last: time.Now()}
	if p, _ = e.next(c, c.seq, details[0]); p != nil {
		t.Fatal("nothing changed", p)
	}
	shown = c.seq
	paint(image.Rect(100, 100, 120, 120))
	if p, _ = e.next(c, shown, details[0]); p.format != "h264" {
		t.Fatal("a busy small area must be H.264, got", p.format)
	}
	if p = e.again(c, c.seq, details[0]); p == nil || p.format != "h264" || string(p.data) != "codec 1 key 0 320x640 rate 8000000" {
		t.Fatalf("%+v", p)
	}
	e.key.Store(true) // the viewer's decoder failed
	if p = e.again(c, c.seq, details[0]); p == nil || p.format != "h264-key" {
		t.Fatalf("%+v", p)
	}
}

func TestFlow(t *testing.T) {
	const rate = 3e6 // 375 kB per second
	run := func(gap time.Duration, bytes, n int) (heavyAfter int) {
		var f flow
		now := time.Now()
		for i := range n {
			if now = now.Add(gap); f.next(now) {
				return i
			}
			f.add(bytes, rate)
		}
		return -1
	}
	if n := run(time.Second/60, 38<<10, 60); n < 2 || n > 6 {
		t.Error("a small animation turned to H.264 after", n)
	}
	if n := run(time.Second/60, 2<<10, 600); n != -1 {
		t.Error("cheap regions turned to H.264 after", n)
	}
	if n := run(300*time.Millisecond, 60<<10, 60); n != -1 {
		t.Error("separate changes turned to H.264 after", n)
	}
	f := flow{heavy: true, last: time.Now()}
	if !f.next(f.last.Add(flowPause/2)) || f.next(f.last.Add(flowPause*2)) {
		t.Error("only a pause must end H.264")
	}
	for size, want := range map[image.Point]uint32{{X: 360, Y: 720}: 2e6, {X: 1280, Y: 800}: 3072000, {X: 3840, Y: 2160}: 8e6} {
		if got := details[0].moving(size).bitrate; got != want {
			t.Error(size, got)
		}
	}
	if got := details[2].moving(image.Pt(1280, 800)).bitrate; got != details[2].bitrate {
		t.Error("a congested link got", got)
	}
}

func TestCoderWaitsForBitRate(t *testing.T) {
	useFakeEncoder(t, "drop")
	c, paint := encoderScreen()
	full := image.Rect(0, 0, 320, 640)
	e := newCoder()
	defer e.close()
	e.video.Store(true)
	warm(t, e, codecH264, full.Max)
	shown := c.seq
	paint(full)
	if p, ok := e.next(c, shown, details[0]); p != nil || ok {
		t.Fatal("a dropped picture must be tried again", p, ok)
	}
	// The key picture is still owed.
	if p, ok := e.next(c, shown, details[0]); !ok || p.format != "h264-key" {
		t.Fatalf("%+v", p)
	}
}

func TestCoderFallsBack(t *testing.T) {
	for _, mode := range []string{"refuse", "crash"} {
		t.Run(mode, func(t *testing.T) {
			useFakeEncoder(t, mode)
			c, paint := encoderScreen()
			full := image.Rect(0, 0, 320, 640)
			e := newCoder()
			defer e.close()
			e.video.Store(true)
			eventually(t, 10*time.Second, func() bool {
				shown := c.seq
				paint(full)
				p, ok := e.next(c, shown, details[0])
				if ok && p == nil || ok && p.format == "h264-key" && mode == "refuse" {
					t.Fatalf("%+v", p)
				}
				e.mu.Lock()
				defer e.mu.Unlock()
				return e.failed[codecH264] >= maxEncoderFailures
			})
			shown := c.seq
			paint(full)
			p, ok := e.next(c, shown, details[0])
			if !ok || p.format != "jpeg" || p.hardware {
				t.Fatalf("%+v", p)
			}
			if _, err := jpeg.Decode(bytes.NewReader(p.data)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLiveVideoViewer(t *testing.T) {
	useFakeEncoder(t, "ok")
	d := newLiveDevice()
	_, l := startLive(t, d, protocol.ShareConfig{})
	v, _ := dialLive(t, l.LANURL, nil)
	v.send(map[string]any{"t": "video", "on": true})
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for i := uint8(0); ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				d.paint(d.img.Rect, color.Gray{i})
			}
		}
	}()
	key, _ := v.picture(func(p *pictureHeader) bool { return p.Format >= 4 })
	if key.Format != 4 || key.W != 320 || key.H != 640 {
		t.Fatalf("H.264 must start with a key picture: %+v", key)
	}
	if next, _ := v.picture(func(p *pictureHeader) bool { return true }); next.Format != 5 {
		t.Fatalf("%+v", next)
	}
	v.send(map[string]any{"t": "video", "on": true})
	v.picture(func(p *pictureHeader) bool { return p.Format == 4 })
	v.send(map[string]any{"t": "video", "on": false})
	v.picture(func(p *pictureHeader) bool { return p.Format == 0 })
}

// TestMediaEngine runs the real encoder where it is installed.
func TestMediaEngine(t *testing.T) {
	path := realEncoder
	if env := os.Getenv("CLIVM_MACOS_ENCODER"); env != "" {
		path = env
	}
	if path == "" {
		t.Skip("clivm-macos-encoder is not installed (or set CLIVM_MACOS_ENCODER)")
	}
	h, err := startHardware(path)
	if err != nil {
		t.Fatal(err)
	}
	defer h.close()
	img := image.NewRGBA(image.Rect(0, 0, 322, 640)) // rows with padding in the encoder
	draw.Draw(img, img.Rect, image.NewUniform(color.RGBA{200, 40, 90, 255}), image.Point{}, draw.Src)
	data, _, err := h.encode(encodeRequest{Codec: codecJPEG, Quality: 90}, img)
	if err != nil {
		t.Fatal(err)
	}
	out, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil || out.Bounds() != img.Rect {
		t.Fatal(err)
	}
	r, g, b, _ := out.At(321, 639).RGBA()
	for i, d := range []int{int(r>>8) - 200, int(g>>8) - 40, int(b>>8) - 90} {
		if d < -6 || d > 6 {
			t.Error("channel", i, "is off by", d)
		}
	}
	var sizes []int
	for i := range 3 {
		data, key, err := h.encode(encodeRequest{Codec: codecH264, Key: uint8(1 - min(i, 1)), Bitrate: 8e6}, img)
		if err != nil || len(data) < 8 || key != (i == 0) {
			t.Fatal(i, len(data), key, err)
		}
		// The page reads the profile from the parameter set that comes first.
		if i == 0 && (!bytes.HasPrefix(data, []byte{0, 0, 0, 1}) || data[4]&31 != 7) {
			t.Fatalf("% x", data[:8])
		}
		sizes = append(sizes, len(data))
	}
	if sizes[2] > 2000 {
		t.Error("a still picture must cost next to nothing", sizes)
	}
	// A request it cannot serve leaves it usable.
	if _, _, err := h.encode(encodeRequest{Codec: codecH264, Bitrate: 1e6}, image.NewRGBA(image.Rect(0, 0, 9000, 8))); err == nil {
		t.Log("the media engine took an extreme size")
	}
	if _, _, err := h.encode(encodeRequest{Codec: codecH264, Key: 1, Bitrate: 8e6}, img); err != nil {
		t.Fatal(err)
	}
}
