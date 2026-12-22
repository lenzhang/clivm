//go:build unix

package android

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
)

// fakeEmulator serves the emulator's gRPC methods.
type fakeEmulator struct {
	frames chan []byte
	mu     sync.Mutex
	calls  []string
}

func grpcMessage(b []byte) []byte {
	return append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(b))), b...)
}

func screenshot(w, h int, rotation uint64, fill byte) []byte {
	format := protoVarint(nil, 1, 1)
	format = protoBytes(format, 2, protoVarint(nil, 1, rotation))
	format = protoVarint(protoVarint(format, 3, uint64(w)), 4, uint64(h))
	return protoBytes(protoBytes(nil, 1, format), 4, bytes.Repeat([]byte{fill}, w*h*4))
}

func (f *fakeEmulator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/grpc")
	if r.Header.Get("Authorization") != "Bearer sesame" || r.ProtoMajor != 2 {
		w.Header().Set("Grpc-Status", "16")
		w.Header().Set("Grpc-Message", "bad token: "+r.Header.Get("Authorization"))
		return
	}
	body, _ := io.ReadAll(r.Body)
	w.Header().Set("Trailer", "Grpc-Status")
	method := strings.TrimPrefix(r.URL.Path, grpcService)
	if method == "streamScreenshot" {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		for {
			select {
			case <-r.Context().Done():
				return
			case b, ok := <-f.frames:
				if !ok {
					w.Header().Set("Grpc-Status", "14")
					return
				}
				w.Write(grpcMessage(b))
				w.(http.Flusher).Flush()
			}
		}
	}
	call := method
	protoFields(body[5:], func(field int, n uint64, data []byte) error {
		if method == "sendKey" {
			call += fmt.Sprintf(" %d=%d%s", field, n, data)
			return nil
		}
		var x, y, pressure uint64
		protoFields(data, func(field int, n uint64, _ []byte) error {
			switch field {
			case 1:
				x = n
			case 2:
				y = n
			case 4:
				pressure = n
			}
			return nil
		})
		call += fmt.Sprintf(" %d,%d down=%t", x, y, pressure > 0)
		return nil
	})
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
	w.Write(grpcMessage(nil))
	w.Header().Set("Grpc-Status", "0")
}

func (f *fakeEmulator) take() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := strings.Join(f.calls, "; ")
	f.calls = nil
	return s
}

func openFake(t *testing.T, token string) (*fakeEmulator, adapters.LiveSession, error) {
	t.Helper()
	fakeADB(t, "echo 'Physical size: 720x1440'\n")
	f := &fakeEmulator{frames: make(chan []byte)}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	srv := &http.Server{Handler: f, Protocols: protocols}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	port := l.Addr().(*net.TCPAddr).Port
	dir := filepath.Join(t.TempDir(), "avd", "running")
	t.Setenv("ANDROID_EMULATOR_HOME", filepath.Dir(filepath.Dir(dir)))
	t.Setenv("XDG_RUNTIME_DIR", "")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(pid, port int, token string, age time.Duration) {
		name := filepath.Join(dir, "pid_"+strconv.Itoa(pid)+".ini")
		if err := os.WriteFile(name, fmt.Appendf(nil, "port.serial=5554\ngrpc.token=%s\ngrpc.port=%d\n", token, port), 0600); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-age)
		os.Chtimes(name, at, at)
	}
	// Another emulator, and one that crashed on the same port.
	write(1, port+1, "other", 0)
	write(2, port, "stale", time.Hour)
	write(3, port, token, time.Minute)
	a, err := NewAdapter("emulator-5554", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.OpenLive(t.Context()); !errors.Is(err, adapters.ErrNoLiveScreen) {
		t.Fatal("an emulator without gRPC must be polled", err)
	}
	a.SetLiveEndpoint(port)
	s, err := a.OpenLive(t.Context())
	if err == nil {
		t.Cleanup(func() { s.Close() })
	}
	return f, s, err
}

func TestLiveChannel(t *testing.T) {
	f, s, err := openFake(t, "sesame")
	if err != nil {
		t.Fatal(err)
	}
	next := func(b []byte) *adapters.LiveFrame {
		t.Helper()
		f.frames <- b
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		out, err := s.NextFrame(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	send := func(ev p.RemoteInputEvent) {
		t.Helper()
		if err := s.Input(t.Context(), ev); err != nil {
			t.Fatal(err)
		}
	}
	if out := next(screenshot(36, 72, 0, 9)); out.Width != 720 || out.Height != 1440 || out.Image.Rect != image.Rect(0, 0, 36, 72) || out.Image.Pix[5] != 9 {
		t.Fatalf("%+v", out)
	}
	send(p.RemoteInputEvent{Kind: "pointer_move", X: 1, Y: 1}) // no finger down
	send(p.RemoteInputEvent{Kind: "pointer_down", X: 100, Y: 200})
	send(p.RemoteInputEvent{Kind: "pointer_move", X: 110, Y: 210})
	send(p.RemoteInputEvent{Kind: "pointer_up", X: 120, Y: 220})
	if got := f.take(); got != "sendTouch 100,200 down=true; sendTouch 110,210 down=true; sendTouch 120,220 down=true; sendTouch 120,220 down=false" {
		t.Fatal(got)
	}
	send(p.RemoteInputEvent{Kind: "text", Text: "hi!"})
	send(p.RemoteInputEvent{Kind: "key", Key: "Enter"})
	if got := f.take(); got != "sendKey 5=0hi!; sendKey 2=2 4=0Enter" {
		t.Fatal(got)
	}
	// These go through adb.
	for _, ev := range []p.RemoteInputEvent{{Kind: "text", Text: "你好"}, {Kind: "key", Key: "BACK"}, {Kind: "wheel"}} {
		if err := s.Input(t.Context(), ev); !errors.Is(err, errors.ErrUnsupported) {
			t.Fatal(ev, err)
		}
	}
	// Landscape: touches use the panel's natural orientation.
	if out := next(screenshot(72, 36, 1, 8)); out.Width != 1440 || out.Height != 720 {
		t.Fatalf("%+v", out)
	}
	send(p.RemoteInputEvent{Kind: "pointer_down", X: 1000, Y: 100})
	s.Close()
	if got := f.take(); got != "sendTouch 619,1000 down=true; sendTouch 619,1000 down=false" {
		t.Fatal("closing must lift the finger: ", got)
	}
}

func TestLiveChannelEnds(t *testing.T) {
	f, s, err := openFake(t, "sesame")
	if err != nil {
		t.Fatal(err)
	}
	close(f.frames)
	if _, err := s.NextFrame(t.Context()); err == nil || !strings.Contains(err.Error(), "status 14") {
		t.Fatal(err)
	}
}

func TestLiveChannelToken(t *testing.T) {
	// The daemon logs this error, and the emulator puts the token into it.
	if _, _, err := openFake(t, "wrong"); err == nil || !strings.Contains(err.Error(), "bad token") || strings.Contains(err.Error(), "wrong") {
		t.Fatal(err)
	}
	if _, err := grpcToken([]string{t.TempDir()}, 5); err == nil {
		t.Fatal("token without an emulator")
	}
}

func TestParseImageRejectsDamage(t *testing.T) {
	b := screenshot(4, 4, 0, 1)
	for _, bad := range [][]byte{b[:len(b)-1], {0xff}, {0x0a, 0x7f}} {
		if _, err := parseImage(bad); err == nil {
			t.Errorf("% x", bad[:min(len(bad), 8)])
		}
	}
	format := protoVarint(protoVarint(protoVarint(nil, 1, 1), 3, 4), 4, 4)
	if _, err := parseImage(protoBytes(protoBytes(nil, 1, format), 4, make([]byte, 60))); err == nil {
		t.Error("short pixels")
	}
}
