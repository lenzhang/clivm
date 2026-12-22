package share

import (
	"context"
	"io"
	"net/http"
	"os/exec"
	"runtime"
	"strconv"
	"time"
)

// video shares the capture loop and viewer quota with SSE. The encoder belongs
// to this HTTP request alone and is reaped before releasing its subscription.
func (s *session) video(w http.ResponseWriter, r *http.Request) {
	path, err := exec.LookPath("ffmpeg")
	if err != nil {
		http.Error(w, "video encoder unavailable", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)()
	id := secret()
	v := &viewer{ctx: ctx, format: "video", frame: make(chan []byte, 1)}
	if !s.subscribe(v, id) {
		http.Error(w, "viewer limit reached", http.StatusTooManyRequests)
		return
	}
	defer s.encoders.Done()
	defer s.unsubscribe(id)
	var frame []byte
	select {
	case <-ctx.Done():
		return
	case frame = <-v.frame:
		if len(frame) == 0 {
			http.Error(w, "video requires PNG or JPEG frames", http.StatusUnsupportedMediaType)
			return
		}
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("X-Accel-Buffering", "no")
	out := &videoWriter{w: w, rc: http.NewResponseController(w), cancel: cancel}
	if runtime.GOOS == "darwin" {
		s.encodeVideo(ctx, path, "h264_videotoolbox", v.frame, frame, out)
	}
	if !out.started && ctx.Err() == nil {
		s.encodeVideo(ctx, path, "libx264", v.frame, frame, out)
	}
	if !out.started && ctx.Err() == nil {
		http.Error(w, "video encoder failed", http.StatusServiceUnavailable)
	}
}

type videoWriter struct {
	w       http.ResponseWriter
	rc      *http.ResponseController
	cancel  context.CancelFunc
	started bool
}

func (o *videoWriter) Write(data []byte) (int, error) {
	o.started = true
	o.rc.SetWriteDeadline(time.Now().Add(5 * time.Second))
	n, err := o.w.Write(data)
	if err == nil {
		err = o.rc.Flush()
	}
	o.rc.SetWriteDeadline(time.Time{})
	if err != nil {
		o.cancel()
	}
	return n, err
}

func (s *session) encodeVideo(ctx context.Context, path, codec string, frames <-chan []byte, first []byte, out io.Writer) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	fps := int(time.Second / s.interval)
	args := []string{"-nostdin", "-loglevel", "error", "-probesize", "32", "-analyzeduration", "0",
		"-f", "mjpeg", "-framerate", strconv.Itoa(fps), "-i", "pipe:0", "-an",
		"-vf", "pad=ceil(iw/2)*2:ceil(ih/2)*2", "-pix_fmt", "yuv420p", "-c:v", codec}
	if codec == "libx264" {
		args = append(args, "-preset", "ultrafast", "-tune", "zerolatency")
	} else {
		args = append(args, "-realtime", "1", "-bf", "0")
	}
	args = append(args, "-g", strconv.Itoa(fps), "-movflags", "frag_keyframe+empty_moov+default_base_moof",
		"-frag_duration", "100000", "-flush_packets", "1", "-f", "mp4", "pipe:1")
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stdout = out
	in, err := cmd.StdinPipe()
	if err != nil {
		return
	}
	if cmd.Start() != nil {
		in.Close()
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer in.Close()
		// Repeat only inside the local encoder to keep the video clock
		// running on a static screen, without additional guest captures.
		tick := time.NewTicker(s.interval)
		defer tick.Stop()
		frame := first
		for {
			if _, err := in.Write(frame); err != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			select {
			case next := <-frames:
				if len(next) > 0 {
					frame = next
				}
			default:
			}
		}
	}()
	cmd.Wait()
	cancel()
	<-done
}
