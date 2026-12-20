package vision

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"clivm/internal/protocol"
)

type FrameCapturer interface {
	CaptureFrame(ctx context.Context, epoch uint64) (*protocol.FramePacket, error)
}

type RecordReport struct {
	Frames       int    `json:"frames"`
	UniqueFrames int    `json:"unique_frames"`
	DurationMS   int64  `json:"duration_ms"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	MP4Path      string `json:"mp4_path,omitempty"`
	StripPath    string `json:"strip_path,omitempty"`
	Bytes        int64  `json:"bytes"` // combined artifact size
}

// SessionRecorder is reusable. Set Epoch before Start and pair every successful
// Start with Stop, even after canceling the recording context.
type SessionRecorder struct {
	Epoch uint64
	mu    sync.Mutex
	run   *recording
}

type recording struct {
	dir    string
	cancel context.CancelFunc
	done   chan struct{}
	fps    int
	report RecordReport
	err    error
	end    time.Duration // offset of the end of the recording
	// Thinned unique frames for the contact strip. Their number stays
	// bounded however long the recording runs.
	kept []keptFrame
	gap  time.Duration
	// enc streams every frame slot to ffmpeg while recording, so long
	// recordings need neither a frame limit nor one file per frame.
	enc *encoder
}

type keptFrame struct {
	at   time.Duration
	path string
}

const maxKept = 96

func (s *SessionRecorder) Start(ctx context.Context, capturer FrameCapturer, fps int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run != nil {
		return errors.New("already recording")
	}
	if capturer == nil {
		return errors.New("nil frame capturer")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if fps <= 0 {
		fps = 12
	}
	if fps > 120 {
		return errors.New("fps exceeds 120")
	}
	dir, err := os.MkdirTemp("", "clivm-record-*")
	if err != nil {
		return err
	}
	r := &recording{dir: dir, done: make(chan struct{}), fps: fps}
	if ffmpeg, err := exec.LookPath("ffmpeg"); err == nil {
		if r.enc, err = startEncoder(ffmpeg, dir, fps); err != nil {
			os.RemoveAll(dir)
			return err
		}
	}
	ctx, r.cancel = context.WithCancel(ctx)
	s.run = r
	go r.poll(ctx, capturer, s.Epoch)
	return nil
}

// poll timestamps each frame when its capture starts and fills the
// constant-rate output from wall-clock time. A slow capture or a coalesced
// timer repeats the previous frame instead of shortening the video.
func (r *recording) poll(ctx context.Context, c FrameCapturer, epoch uint64) {
	defer close(r.done)
	interval := time.Second / time.Duration(r.fps)
	tick := time.NewTicker(interval)
	defer tick.Stop()
	var latest []byte
	var start time.Time
	var latestAt time.Duration
	defer func() {
		if latest == nil {
			return
		}
		r.end = max(time.Since(start), latestAt+interval)
		r.report.DurationMS = r.end.Milliseconds()
		if r.err == nil && (len(r.kept) == 0 || r.kept[len(r.kept)-1].at != latestAt) {
			r.err = r.keep(latest, latestAt, true)
		}
		if r.err == nil && r.enc != nil {
			r.err = r.enc.fill(r.slot(r.end), latest)
		}
	}()
	for {
		at := time.Now()
		packet, err := c.CaptureFrame(ctx, epoch)
		if err != nil {
			if ctx.Err() == nil {
				r.err = err
			}
			return
		}
		if packet == nil || len(packet.Data) == 0 {
			r.err = errors.New("empty captured frame")
			return
		}
		if !bytes.Equal(packet.Data, latest) {
			data, err := r.normalize(packet.Data)
			if err != nil {
				r.err = err
				return
			}
			if start.IsZero() {
				start = at
			}
			offset := at.Sub(start)
			if latest != nil && r.enc != nil {
				if r.err = r.enc.fill(r.slot(offset), latest); r.err != nil {
					return
				}
			}
			if r.err = r.keep(data, offset, false); r.err != nil {
				return
			}
			latest, latestAt = data, offset
			r.report.UniqueFrames++
		} else if r.enc != nil {
			// Keep ffmpeg fed through static stretches instead of
			// writing all repeated frames when the screen next changes.
			if r.err = r.enc.fill(r.slot(at.Sub(start)), latest); r.err != nil {
				return
			}
		}
		r.report.Frames++
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// slot is the number of output frames due before offset.
func (r *recording) slot(offset time.Duration) int {
	return int((offset*time.Duration(r.fps) + time.Second - 1) / time.Second)
}

// normalize checks the frame size and returns PNG data.
func (r *recording) normalize(data []byte) ([]byte, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("frame format (expected PNG or JPEG): %w", err)
	}
	if r.report.UniqueFrames == 0 {
		r.report.Width, r.report.Height = cfg.Width, cfg.Height
	}
	if cfg.Width != r.report.Width || cfg.Height != r.report.Height {
		return nil, errors.New("frame dimensions changed during recording")
	}
	if format == "png" {
		return data, nil
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	return encodePNG(img)
}

// keep saves a frame for the strip unless it follows the previous one too
// closely. At maxKept frames every other one is dropped and the spacing
// doubles, so coverage stays even across the whole recording.
func (r *recording) keep(data []byte, at time.Duration, final bool) error {
	if n := len(r.kept); !final && n > 0 && at-r.kept[n-1].at < r.gap {
		return nil
	}
	path := filepath.Join(r.dir, fmt.Sprintf("%d.png", r.report.UniqueFrames))
	if final {
		path = filepath.Join(r.dir, "final.png")
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		return err
	}
	r.kept = append(r.kept, keptFrame{at, path})
	if len(r.kept) < maxKept {
		return nil
	}
	thinned := r.kept[:0]
	for i, f := range r.kept {
		if i%2 == 0 || i == len(r.kept)-1 {
			thinned = append(thinned, f)
		} else if err := os.Remove(f.path); err != nil {
			return err
		}
	}
	r.kept = thinned
	r.gap = at / time.Duration(len(r.kept))
	return nil
}

// Stop joins the sampler before reading its files. Without ffmpeg a requested
// movie falls back to a strip beside the movie unless a strip path was supplied.
func (s *SessionRecorder) Stop(ctx context.Context, outMP4Path, outStripPath string) (RecordReport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.run
	if r == nil {
		return RecordReport{}, errors.New("not recording")
	}
	s.run = nil
	r.cancel()
	// A sampler blocked writing to a hung ffmpeg would never return, even
	// for a caller without a deadline. Killing ffmpeg unblocks the write.
	watchdog := time.AfterFunc(30*time.Second, r.enc.abort)
	defer watchdog.Stop()
	select {
	case <-r.done:
		defer os.RemoveAll(r.dir)
		defer r.enc.abort()
	case <-ctx.Done():
		go func() { <-r.done; r.enc.abort(); os.RemoveAll(r.dir) }()
		return RecordReport{}, ctx.Err()
	}
	report := r.report
	if err := ctx.Err(); err != nil {
		return report, err
	}
	if r.err != nil {
		return report, r.err
	}
	if report.Frames == 0 || len(r.kept) == 0 {
		return report, errors.New("no frames captured")
	}
	if outMP4Path != "" && filepath.Clean(outMP4Path) == filepath.Clean(outStripPath) {
		return report, errors.New("movie and strip need different paths")
	}
	if outMP4Path != "" && r.enc == nil && outStripPath == "" {
		outStripPath = strings.TrimSuffix(outMP4Path, filepath.Ext(outMP4Path)) + ".png"
	}
	if outStripPath != "" {
		data, err := r.strip(ctx)
		if err != nil {
			return report, err
		}
		if err = os.WriteFile(outStripPath, data, 0600); err != nil {
			return report, err
		}
		report.StripPath = outStripPath
		report.Bytes = int64(len(data))
	}
	if outMP4Path != "" && r.enc != nil {
		if err := r.enc.finish(ctx); err != nil {
			return report, err
		}
		size, err := moveFile(r.enc.path, outMP4Path)
		if err != nil {
			return report, err
		}
		report.MP4Path = outMP4Path
		report.Bytes += size
	}
	return report, nil
}

// strip picks up to 24 kept frames spread evenly in time, both ends included.
func (r *recording) strip(ctx context.Context) ([]byte, error) {
	n := len(r.kept)
	count := min(n, 24)
	var frames [][]byte
	last := -1
	for i := 0; i < count; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		t := r.end * time.Duration(i) / time.Duration(max(1, count-1))
		idx := sort.Search(n, func(j int) bool { return r.kept[j].at > t }) - 1
		idx = max(last+1, min(idx, n-count+i))
		data, err := os.ReadFile(r.kept[idx].path)
		if err != nil {
			return nil, err
		}
		frames = append(frames, data)
		last = idx
	}
	return BuildContactStrip(frames, 8)
}

// encoder feeds PNG frames to ffmpeg at a constant rate. It is not bound to
// the recording context, which Stop cancels before the movie is finished.
type encoder struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr *bytes.Buffer
	path   string
	slots  int
	done   chan struct{}
	err    error
	once   sync.Once
}

func startEncoder(ffmpeg, dir string, fps int) (*encoder, error) {
	e := &encoder{path: filepath.Join(dir, "stream.mp4"), stderr: new(bytes.Buffer), done: make(chan struct{})}
	e.cmd = exec.Command(ffmpeg, "-v", "error", "-y", "-f", "image2pipe", "-c:v", "png", "-framerate", strconv.Itoa(fps), "-i", "pipe:0",
		"-vf", "pad=ceil(iw/2)*2:ceil(ih/2)*2", "-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p",
		"-movflags", "+faststart", "-f", "mp4", e.path)
	e.cmd.Stderr = &limitedWriter{e.stderr, 8 << 10}
	var err error
	if e.stdin, err = e.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	if err = e.cmd.Start(); err != nil {
		return nil, fmt.Errorf("ffmpeg: %w", err)
	}
	go func() { e.err = e.cmd.Wait(); close(e.done) }()
	return e, nil
}

// fill repeats frame until slots output frames have been written.
func (e *encoder) fill(slots int, frame []byte) error {
	for ; e.slots < slots; e.slots++ {
		if _, err := e.stdin.Write(frame); err != nil {
			e.abort()
			return fmt.Errorf("ffmpeg: %w: %s", errors.Join(err, e.err), strings.TrimSpace(e.stderr.String()))
		}
	}
	return nil
}

func (e *encoder) finish(ctx context.Context) error {
	if e.slots == 0 {
		return errors.New("ffmpeg: no frames encoded")
	}
	e.stdin.Close()
	select {
	case <-e.done:
	case <-ctx.Done():
		e.abort()
		return ctx.Err()
	}
	if e.err != nil {
		return fmt.Errorf("ffmpeg: %w: %s", e.err, strings.TrimSpace(e.stderr.String()))
	}
	return nil
}

// abort stops ffmpeg if it is still running. A nil encoder is a no-op.
func (e *encoder) abort() {
	if e == nil {
		return
	}
	e.once.Do(func() {
		e.stdin.Close()
		select {
		case <-e.done:
		default:
			e.cmd.Process.Kill()
			<-e.done
		}
	})
}

type limitedWriter struct {
	buf *bytes.Buffer
	n   int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if room := w.n - w.buf.Len(); room > 0 {
		w.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// moveFile renames, or copies when the destination is on another volume.
func moveFile(src, dst string) (int64, error) {
	abs, err := filepath.Abs(dst)
	if err != nil {
		return 0, err
	}
	if err = os.Rename(src, abs); err != nil {
		in, err := os.Open(src)
		if err != nil {
			return 0, err
		}
		defer in.Close()
		out, err := os.OpenFile(abs, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err != nil {
			return 0, err
		}
		if _, err = io.Copy(out, in); err != nil {
			out.Close()
			return 0, err
		}
		if err = out.Close(); err != nil {
			return 0, err
		}
	}
	info, err := os.Stat(abs)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}
