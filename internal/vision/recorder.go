package vision

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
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
	times  []time.Duration // offsets of each change followed by end of recording
	report RecordReport
	err    error
}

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
	ctx, cancel := context.WithCancel(ctx)
	r := &recording{dir: dir, cancel: cancel, done: make(chan struct{}), fps: fps}
	s.run = r
	go r.poll(ctx, capturer, s.Epoch)
	return nil
}

func (r *recording) poll(ctx context.Context, c FrameCapturer, epoch uint64) {
	defer close(r.done)
	interval := time.Second / time.Duration(r.fps)
	tick := time.NewTicker(interval)
	defer tick.Stop()
	var previous []byte
	var start time.Time
	defer func() {
		if len(r.times) > 0 {
			duration := max(time.Since(start), r.times[len(r.times)-1]+interval)
			r.times = append(r.times, duration)
			r.report.DurationMS = duration.Milliseconds()
		}
	}()
	for r.report.UniqueFrames < 1800 {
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
		now := time.Now()
		if !bytes.Equal(packet.Data, previous) {
			if start.IsZero() {
				start = now
			}
			if err := r.save(packet.Data); err != nil {
				r.err = err
				return
			}
			r.times = append(r.times, now.Sub(start))
			previous = append(previous[:0], packet.Data...)
			r.report.UniqueFrames++
		}
		r.report.Frames++
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (r *recording) save(data []byte) error {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("frame format (expected PNG or JPEG): %w", err)
	}
	if r.report.UniqueFrames == 0 {
		r.report.Width, r.report.Height = cfg.Width, cfg.Height
	}
	if cfg.Width != r.report.Width || cfg.Height != r.report.Height {
		return errors.New("frame dimensions changed during recording")
	}
	if format != "png" {
		img, _, err := image.Decode(bytes.NewReader(data))
		if err != nil {
			return err
		}
		data, err = encodePNG(img)
		if err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(r.dir, fmt.Sprintf("%d.png", r.report.UniqueFrames)), data, 0600)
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
	select {
	case <-r.done:
		defer os.RemoveAll(r.dir)
	case <-ctx.Done():
		go func() { <-r.done; os.RemoveAll(r.dir) }()
		return RecordReport{}, ctx.Err()
	}
	report := r.report
	if err := ctx.Err(); err != nil {
		return report, err
	}
	if r.err != nil {
		return report, r.err
	}
	if report.Frames == 0 {
		return report, errors.New("no frames captured")
	}
	var ffmpeg string
	if outMP4Path != "" {
		if filepath.Clean(outMP4Path) == filepath.Clean(outStripPath) {
			return report, errors.New("movie and strip need different paths")
		}
		var err error
		ffmpeg, err = exec.LookPath("ffmpeg")
		if err != nil {
			if !errors.Is(err, exec.ErrNotFound) {
				return report, err
			}
			if outStripPath == "" {
				outStripPath = strings.TrimSuffix(outMP4Path, filepath.Ext(outMP4Path)) + ".png"
			}
		}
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
	if ffmpeg != "" {
		size, err := r.movie(ctx, ffmpeg, outMP4Path)
		if err != nil {
			return report, err
		}
		report.MP4Path = outMP4Path
		report.Bytes += size
	}
	return report, nil
}

func (r *recording) strip(ctx context.Context) ([]byte, error) {
	// Bound memory independently of session length. Include both endpoints.
	n := r.report.UniqueFrames
	count := min(n, 24)
	var frames [][]byte
	last := -1
	for i := 0; i < count; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		t := r.times[n] * time.Duration(i) / time.Duration(max(1, count-1))
		idx := sort.Search(n, func(j int) bool { return r.times[j] > t }) - 1
		idx = max(last+1, min(idx, n-count+i))
		data, err := os.ReadFile(filepath.Join(r.dir, fmt.Sprintf("%d.png", idx)))
		if err != nil {
			return nil, err
		}
		frames = append(frames, data)
		last = idx
	}
	return BuildContactStrip(frames, 8)
}

func (r *recording) movie(ctx context.Context, ffmpeg, path string) (int64, error) {
	// The concat demuxer needs a final repeated file to honor the last duration.
	var list strings.Builder
	n := r.report.UniqueFrames
	for i := 0; i < n; i++ {
		fmt.Fprintf(&list, "file %d.png\nduration %.6f\n", i, (r.times[i+1] - r.times[i]).Seconds())
	}
	fmt.Fprintf(&list, "file %d.png\n", n-1)
	manifest := filepath.Join(r.dir, "frames.txt")
	if err := os.WriteFile(manifest, []byte(list.String()), 0600); err != nil {
		return 0, err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return 0, err
	}
	filter := fmt.Sprintf("fps=%d,pad=ceil(iw/2)*2:ceil(ih/2)*2", r.fps)
	cmd := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-y", "-f", "concat", "-i", manifest,
		"-vf", filter, "-t", fmt.Sprintf("%.6f", r.times[n].Seconds()), "-c:v", "libx264", "-pix_fmt", "yuv420p", "-movflags", "+faststart", "-f", "mp4", abs)
	if output, err := cmd.CombinedOutput(); err != nil {
		return 0, fmt.Errorf("ffmpeg: %w: %s", err, output)
	}
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}
