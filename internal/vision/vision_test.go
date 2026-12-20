package vision

import (
	"bytes"
	"context"
	"errors"
	"image"
	"fmt"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"clivm/internal/protocol"
)

func solid(t *testing.T, w, h int, c color.Color) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), image.NewUniform(c), image.Point{}, draw.Src)
	data, err := encodePNG(img)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
func decode(t *testing.T, data []byte) image.Image {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func TestAnnotateSetOfMarks(t *testing.T) {
	input := solid(t, 100, 100, color.Black)
	rect := protocol.Rect{W: 60, H: 60}
	result, marks, err := AnnotateSetOfMarks(input, []protocol.UINode{
		{Bounds: rect, Children: []protocol.UINode{
			{Bounds: rect, Interactive: true, Ref: "@e5", TestID: "submit", Role: "button"},
			{Bounds: protocol.Rect{X: 95, Y: 95, W: 20, H: 20}, Name: "label"},
		}},
		{Bounds: protocol.Rect{X: -80, W: 60, H: 20}, Interactive: true}, {Name: "empty"},
	})
	if err != nil || len(marks) != 2 || marks[0] != (Mark{1, "@e5", "button", "", "submit", rect}) || marks[1].Index != 2 {
		t.Fatalf("%+v %v", marks, err)
	}
	img := decode(t, result)
	if img.Bounds() != image.Rect(0, 0, 100, 100) {
		t.Fatal(img.Bounds())
	}
	for pt, want := range map[image.Point]color.RGBA{
		{0, 0}: palette[0], {5, 3}: {255, 255, 255, 255}, {59, 30}: palette[0], {58, 30}: palette[0],
		{57, 30}: {A: 255}, {20, 59}: palette[0], {99, 99}: palette[1], {78, 79}: palette[1],
	} {
		if got := color.RGBAModel.Convert(img.At(pt.X, pt.Y)); got != want {
			t.Errorf("%v = %v want %v", pt, got, want)
		}
	}
	if _, _, err := AnnotateSetOfMarks(nil, nil); err == nil {
		t.Fatal("accepted invalid PNG")
	}
}

func TestStrip(t *testing.T) {
	a := solid(t, 200, 720, color.White)
	b := solid(t, 400, 720, color.RGBA{G: 255, A: 255})
	c := solid(t, 200, 720, color.Black)
	for cols, w := range map[int]int{1: 116, 2: 224, 6: 432} {
		data, err := BuildContactStrip([][]byte{a, a, b, b, c}, cols)
		if err != nil {
			t.Fatal(err)
		}
		img := decode(t, data)
		if img.Bounds() != image.Rect(0, 0, w, 376) {
			t.Fatal(img.Bounds())
		}
		for x, want := range map[int]uint32{0: 15, 7: 15, 8: 255, 107: 255, 108: 15} {
			r, _, _, _ := img.At(x, 8).RGBA()
			if r>>8 != want {
				t.Fatalf("x=%d red=%d", x, r>>8)
			}
		}
		if cols == 2 {
			_, green, _, _ := img.At(116, 8).RGBA()
			if green != 0 {
				t.Fatal("last frame missing")
			}
		}
	}
	for _, frames := range [][][]byte{nil, {{1}}} {
		if _, err := BuildContactStrip(frames, 1); err == nil {
			t.Fatal("invalid strip")
		}
	}
}

type sampler struct {
	frames [][]byte
	ready  chan struct{}
}

func (s *sampler) CaptureFrame(ctx context.Context, epoch uint64) (*protocol.FramePacket, error) {
	if epoch != 7 {
		return nil, errors.New("wrong epoch")
	}
	if len(s.frames) == 0 {
		close(s.ready)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	data := s.frames[0]
	s.frames = s.frames[1:]
	return &protocol.FramePacket{Data: data, Epoch: epoch}, nil
}
func TestRecorder(t *testing.T) {
	a := solid(t, 431, 863, color.White)
	b := solid(t, 431, 863, color.Black)
	for _, mode := range []string{"ffmpeg", "fallback"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			movie, strip := filepath.Join(dir, "odd.mp4"), filepath.Join(dir, "odd.png")
			requested := strip
			if mode == "fallback" {
				t.Setenv("PATH", dir)
				requested = ""
			} else if _, err := exec.LookPath("ffmpeg"); err != nil {
				t.Skip("ffmpeg not installed")
			}
			r := SessionRecorder{Epoch: 7}
			c := &sampler{[][]byte{a, a, b, b, b}, make(chan struct{})}
			ctx := t.Context()
			if err := r.Start(ctx, c, 20); err != nil {
				t.Fatal(err)
			}
			tmp := r.run.dir
			if err := r.Start(ctx, c, 20); err == nil {
				t.Fatal("double start")
			}
			select {
			case <-c.ready:
			case <-time.After(5 * time.Second):
				t.Fatal("sampler timeout")
			}
			rep, err := r.Stop(ctx, movie, requested)
			if err != nil || rep.Frames != 5 || rep.UniqueFrames != 2 || rep.Width != 431 || rep.Height != 863 || rep.DurationMS < 200 || rep.StripPath != strip {
				t.Fatalf("%+v %v", rep, err)
			}
			if _, err := os.Stat(tmp); !os.IsNotExist(err) {
				t.Fatalf("temporary files remain: %v", err)
			}
			data, err := os.ReadFile(strip)
			if err != nil {
				t.Fatal(err)
			}
			if decode(t, data).Bounds().Dy() != 376 {
				t.Fatal("strip height")
			}
			total := len(data)
			if mode == "ffmpeg" {
				mp4, err := os.ReadFile(movie)
				if err != nil || rep.MP4Path != movie || !bytes.Contains(mp4, []byte("ftyp")) {
					t.Fatalf("movie: %v", err)
				}
				total += len(mp4)
				if probe, err := exec.LookPath("ffprobe"); err == nil {
					out, err := exec.CommandContext(ctx, probe, "-v", "error", "-show_entries", "stream=codec_name,width,height,pix_fmt,nb_frames", "-of", "csv=p=0", movie).Output()
					if err != nil || !bytes.HasPrefix(out, []byte("h264,432,864,yuv420p,")) {
						t.Fatalf("probe: %s %v", out, err)
					}
				}
			} else if rep.MP4Path != "" {
				t.Fatal(rep)
			}
			if rep.Bytes != int64(total) {
				t.Fatal(rep)
			}
			if _, err := r.Stop(ctx, "", ""); err == nil {
				t.Fatal("double stop")
			}
		})
	}
}

func TestSharedCornerBadges(t *testing.T) {
	rect := protocol.Rect{W: 70, H: 45}
	nodes := []protocol.UINode{{Name: "container", Bounds: rect, Children: []protocol.UINode{{Interactive: true, Bounds: rect}}}}
	data, marks, err := AnnotateSetOfMarks(solid(t, 100, 80, color.White), nodes)
	if err != nil || len(marks) != 2 {
		t.Fatalf("%v %v", marks, err)
	}
	img := decode(t, data)
	for i, x := range []int{0, 22} {
		if got := color.RGBAModel.Convert(img.At(x, 0)); got != palette[i] {
			t.Errorf("badge %d at x=%d got %v", i+1, x, got)
		}
	}
}

// funcSampler returns frames from next until it reports done.
type funcSampler struct {
	next  func(i int) ([]byte, bool)
	delay time.Duration
	i     int
	ready chan struct{}
}

func (s *funcSampler) CaptureFrame(ctx context.Context, epoch uint64) (*protocol.FramePacket, error) {
	time.Sleep(s.delay)
	data, ok := s.next(s.i)
	if !ok {
		close(s.ready)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	s.i++
	return &protocol.FramePacket{Data: data, Epoch: epoch}, nil
}

// Long recordings keep every change in the count, bounded strip files on
// disk, and no silent cut-off after a fixed number of frames.
func TestRecorderLongRun(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	frames := make([][]byte, 2)
	frames[0], frames[1] = solid(t, 16, 16, color.White), solid(t, 16, 16, color.Black)
	c := &funcSampler{next: func(i int) ([]byte, bool) { return frames[i%2], i < 300 }, ready: make(chan struct{})}
	r := SessionRecorder{}
	if err := r.Start(t.Context(), c, 120); err != nil {
		t.Fatal(err)
	}
	dir := r.run.dir
	<-c.ready
	entries, _ := os.ReadDir(dir)
	if len(entries) > maxKept {
		t.Fatalf("%d strip files kept", len(entries))
	}
	rep, err := r.Stop(t.Context(), "", filepath.Join(t.TempDir(), "strip.png"))
	if err != nil || rep.UniqueFrames != 300 || rep.Frames != 300 {
		t.Fatal(rep, err)
	}
}

// A capture slower than the frame interval repeats frames: the movie keeps
// wall-clock length instead of playing back faster.
func TestRecorderSlowCapture(t *testing.T) {
	probe, err := exec.LookPath("ffprobe")
	if _, ferr := exec.LookPath("ffmpeg"); ferr != nil || err != nil {
		t.Skip("ffmpeg not installed")
	}
	frames := [][]byte{solid(t, 64, 48, color.White), solid(t, 64, 48, color.Black)}
	c := &funcSampler{delay: 100 * time.Millisecond, next: func(i int) ([]byte, bool) { return frames[i%2], i < 12 }, ready: make(chan struct{})}
	r := SessionRecorder{}
	if err := r.Start(t.Context(), c, 30); err != nil {
		t.Fatal(err)
	}
	<-c.ready
	movie := filepath.Join(t.TempDir(), "slow.mp4")
	rep, err := r.Stop(t.Context(), movie, "")
	if err != nil || rep.UniqueFrames != 12 {
		t.Fatal(rep, err)
	}
	out, err := exec.CommandContext(t.Context(), probe, "-v", "error", "-count_frames", "-show_entries", "stream=nb_read_frames:format=duration", "-of", "default=nw=1:nk=1", movie).Output()
	if err != nil {
		t.Fatal(err)
	}
	var count int
	var seconds float64
	if _, err := fmt.Sscan(string(out), &count, &seconds); err != nil {
		t.Fatalf("%q %v", out, err)
	}
	want := float64(rep.DurationMS) / 1000
	if seconds < want-0.1 || seconds > want+0.1 || count < int(want*30)-3 {
		t.Fatalf("movie %d frames %.2fs, recording %.2fs", count, seconds, want)
	}
}
