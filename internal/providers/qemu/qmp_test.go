package qemu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/color"
	"image/png"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func socketServer(t *testing.T, serve func(net.Conn)) string {
	t.Helper()
	dir, err := os.MkdirTemp(".", "qmp-")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, e := l.Accept()
		if e != nil {
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(4 * time.Second))
		serve(conn)
	}()
	t.Cleanup(func() { l.Close(); <-done; os.RemoveAll(dir) })
	return path
}

type request struct {
	Execute   string
	ID        uint64
	Arguments map[string]any
}

func mockQMP(t *testing.T, steps []string) string {
	return socketServer(t, func(c net.Conn) {
		enc, dec := json.NewEncoder(c), json.NewDecoder(c)
		enc.Encode(map[string]any{"QMP": map[string]any{"version": map[string]any{}, "capabilities": []string{}}})
		for idx, want := range append([]string{"qmp_capabilities"}, steps...) {
			var r request
			if err := dec.Decode(&r); err != nil {
				t.Error(err)
				return
			}
			if r.ID != uint64(idx+1) {
				t.Errorf("bad id %d", r.ID)
			}
			got := r.Execute
			if got == "human-monitor-command" {
				got, _ = r.Arguments["command-line"].(string)
			}
			if got != want {
				t.Errorf("got %q want %q", got, want)
			}
			enc.Encode(map[string]string{"event": "STOP"})
			resp := map[string]any{"id": r.ID, "return": map[string]any{}}
			switch got {
			case "screendump":
				path, _ := r.Arguments["filename"].(string)
				if !filepath.IsAbs(path) || filepath.Ext(path) != ".ppm" {
					t.Errorf("bad screendump filename %q", path)
				}
				if err := os.WriteFile(path, []byte("P6\n# mock QEMU\n2 1\n255\n\n #\xff\x00\x01"), 0600); err != nil {
					t.Error(err)
				}
			case "query-status":
				resp["return"] = Status{Status: "running", Running: true}
			case "savevm one", "loadvm one":
				resp["return"] = ""
			case "loadvm absent":
				resp["return"] = "Error: missing snapshot"
			case "bad":
				delete(resp, "return")
				resp["error"] = map[string]string{"class": "GenericError", "desc": "bad operation"}
			case "wrong":
				resp["id"] = 777
			case "hang":
				dec.Decode(&r)
				return
			}
			if err := enc.Encode(resp); err != nil {
				t.Error(err)
				return
			}
		}
	})
}

func TestQMPCommands(t *testing.T) {
	ctx := t.Context()
	socket := mockQMP(t, []string{"stop", "cont", "system_reset", "query-status", "savevm one", "loadvm one", "loadvm absent", "bad", "query-status", "wrong"})
	c, err := DialQMP(ctx, socket)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for _, f := range []func(context.Context) error{c.Stop, c.Cont, c.SystemReset} {
		if err = f(ctx); err != nil {
			t.Fatal(err)
		}
	}
	s, err := c.QueryStatus(ctx)
	if err != nil || !s.Running || s.Status != "running" {
		t.Fatal(s, err)
	}
	if err = c.SaveVM(ctx, "a\nquit"); err == nil {
		t.Fatal("accepted invalid HMP name")
	}
	if err = c.SaveVM(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	if err = c.LoadVM(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	if err = c.LoadVM(ctx, "absent"); err == nil {
		t.Fatal("lost HMP error")
	}
	if err = c.Execute(ctx, "bad", nil, nil); err == nil || !strings.Contains(err.Error(), "bad operation") {
		t.Fatal(err)
	}
	if _, err = c.QueryStatus(ctx); err != nil {
		t.Fatal(err)
	}
	if err = c.Execute(ctx, "wrong", nil, nil); err == nil {
		t.Fatal("accepted wrong id")
	}
}
func TestQMPGreetingAndCancellation(t *testing.T) {
	socket := socketServer(t, func(c net.Conn) { c.Write([]byte("{}\n")) })
	if _, err := DialQMP(t.Context(), socket); err == nil {
		t.Fatal("accepted invalid greeting")
	}
	c, err := DialQMP(t.Context(), mockQMP(t, []string{"hang"}))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	timer := time.AfterFunc(100*time.Millisecond, cancel)
	defer timer.Stop()
	if err = c.Execute(ctx, "hang", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err = c.QueryStatus(t.Context()); err == nil {
		t.Fatal("stream reused after timeout")
	}
}

func TestQMPConcurrentCallers(t *testing.T) {
	const workers = 12
	steps := make([]string, workers)
	for i := range steps {
		steps[i] = "query-status"
	}
	c, err := DialQMP(t.Context(), mockQMP(t, steps))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	replies := make(chan error, workers)
	for range workers {
		go func() {
			s, err := c.QueryStatus(t.Context())
			if err == nil && !s.Running {
				err = errors.New("invalid status")
			}
			replies <- err
		}()
	}
	for range workers {
		if err := <-replies; err != nil {
			t.Error(err)
		}
	}
}

func TestQMPScreendump(t *testing.T) {
	c, err := DialQMP(t.Context(), mockQMP(t, []string{"screendump"}))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	dir := t.TempDir()
	data, w, h, err := c.ScreendumpPNG(t.Context(), dir)
	if err != nil || w != 2 || h != 1 {
		t.Fatal(w, h, err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	for x, want := range []color.RGBA{{10, 32, 35, 255}, {255, 0, 1, 255}} {
		if got := color.RGBAModel.Convert(img.At(x, 0)); got != want {
			t.Fatalf("pixel %d = %v", x, got)
		}
	}
	if _, _, _, err := c.ScreendumpPNG(t.Context(), dir); err == nil {
		t.Fatal("expected closed QMP stream")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
}

func TestBadPPM(t *testing.T) {
	for _, src := range []string{"", "P3 1 1 255 123", "P6 0 1 255\n", "P6 1 1 65535\n123", "P6 999999999 200 255\n", "P6 1 2 255\n123"} {
		if _, _, _, err := ppmToPNG(strings.NewReader(src)); err == nil {
			t.Fatalf("accepted %q", src)
		}
	}
}

// QEMU queues a second QMP client without a greeting. Fail fast and say why.
func TestQMPBusySocket(t *testing.T) {
	old := QMPGreetingTimeout
	QMPGreetingTimeout = 200 * time.Millisecond
	t.Cleanup(func() { QMPGreetingTimeout = old })
	socket := socketServer(t, func(c net.Conn) { io.Copy(io.Discard, c) })
	start := time.Now()
	_, err := DialQMP(t.Context(), socket)
	if err == nil || !strings.Contains(err.Error(), "another client holds the socket") || time.Since(start) > 2*time.Second {
		t.Fatal(err, time.Since(start))
	}
}
