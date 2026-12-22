//go:build unix

package harmony

import (
	"context"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/protocol"
	provider "clivm/internal/providers/harmony"
)

// guestShell makes an hdc whose shell command runs here, with a
// snapshot_display that copies the file screen.jpeg.
func guestShell(t *testing.T, snapshot string) (*HarmonyAdapter, func(color.Color), string) {
	t.Helper()
	dir := t.TempDir()
	tool := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	tool("hdc", `[ "$1 $2 $3" = "-t 127.0.0.1:12345 shell" ] || exit 9
script=$(printf '%s' "$4" | sed "s|/data/local/tmp|`+dir+`|")
# Closing the share kills hdc, not the shell in the guest.
mkfifo "`+dir+`/pipe$$"
"${GUEST_SHELL:-sh}" -c "$script" >"`+dir+`/pipe$$" &
exec cat "`+dir+`/pipe$$"`)
	tool("snapshot_display", snapshot)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("SCREEN", filepath.Join(dir, "screen.jpeg"))
	a, err := NewHarmonyAdapter(provider.HDC{Path: filepath.Join(dir, "hdc"), Target: "127.0.0.1:12345"}, protocol.EnvironmentRecipe{AppID: "a.b"})
	if err != nil {
		t.Fatal(err)
	}
	return a, func(c color.Color) {
		img := image.NewRGBA(image.Rect(0, 0, 64, 128))
		draw.Draw(img, image.Rect(0, 0, 64, 32), image.NewUniform(c), image.Point{}, draw.Src)
		f, err := os.Create(filepath.Join(dir, "next"))
		if err == nil {
			err = errors.Join(jpeg.Encode(f, img, nil), f.Close(), os.Rename(f.Name(), filepath.Join(dir, "screen.jpeg")))
		}
		if err != nil {
			t.Fatal(err)
		}
	}, dir
}

func TestShellScreen(t *testing.T) {
	a, show, dir := guestShell(t, `[ "$1 $2 $3" = "-t jpeg -f" ] && cp "$SCREEN" "$4"`)
	show(color.White)
	s, err := a.OpenLive(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	next := func(wait time.Duration) (*adapters.LiveFrame, error) {
		ctx, cancel := context.WithTimeout(t.Context(), wait)
		defer cancel()
		return s.NextFrame(ctx)
	}
	f, err := next(10 * time.Second)
	if err != nil || f.Dirty != image.Rect(0, 0, 64, 128) || f.Width != 64 || f.Height != 128 {
		t.Fatal(f, err)
	}
	if f, err = next(400 * time.Millisecond); err == nil {
		t.Fatal("a still screen sent a picture", f.Dirty)
	}
	show(color.RGBA{0, 0, 200, 255})
	if f, err = next(10 * time.Second); err != nil || f.Dirty != image.Rect(0, 0, 64, 32) {
		t.Fatal("only the changed part is dirty:", f, err)
	}
	if err := s.Input(t.Context(), protocol.RemoteInputEvent{Kind: "tap"}); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatal(err)
	}
	s.Close()
	// The loop in the guest notices, stops and removes its file.
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		left, _ := filepath.Glob(filepath.Join(dir, "clivm-live-*"))
		if len(left) == 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatal("left behind", left)
		}
	}
}

// The loops take turns while the screen changes. While it is still, they
// capture a few times per second in all.
func TestShellScreenLoops(t *testing.T) {
	// The guest has mksh. These also read with a timeout below one second.
	for _, sh := range []string{"mksh", "ksh", "zsh", "bash"} {
		if path, err := exec.LookPath(sh); err == nil {
			t.Setenv("GUEST_SHELL", path)
			break
		}
	}
	a, show, dir := guestShell(t, `echo "$4" >>"$SCREEN.log"; cp "$SCREEN" "$4"; sleep 0.08`)
	show(color.White)
	s, err := a.OpenLive(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	calls := func() (total int, loops map[string]bool) {
		loops = map[string]bool{}
		b, _ := os.ReadFile(filepath.Join(dir, "screen.jpeg.log"))
		for _, f := range strings.Fields(string(b)) {
			total++
			loops[f[strings.LastIndex(f, "-"):]] = true
		}
		return
	}
	for i, end := 0, time.Now().Add(2*time.Second); time.Now().Before(end); i++ {
		show(color.RGBA{uint8(i * 40), 0, 200, 255})
		time.Sleep(10 * time.Millisecond)
	}
	if busy, loops := calls(); len(loops) != screenLoops {
		t.Fatal("not every loop captured", busy, loops)
	}
	time.Sleep(time.Second)
	before, _ := calls()
	time.Sleep(2 * time.Second)
	if after, _ := calls(); after-before > 24 || after == before {
		t.Fatal("captures of a still screen in 2 seconds:", after-before)
	}
}

func TestShellTouch(t *testing.T) {
	a, show, dir := guestShell(t, `cp "$SCREEN" "$4"`)
	log := filepath.Join(dir, "touch.log")
	// The real tool also stays for a while after its event.
	if err := os.WriteFile(filepath.Join(dir, "uinput"), []byte("#!/bin/sh\necho \"$*\" >>"+log+"\nsleep 0.3\n"), 0700); err != nil {
		t.Fatal(err)
	}
	show(color.White)
	s, err := a.OpenLive(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var want strings.Builder
	for _, e := range []struct {
		kind string
		x, y int
		args string
	}{
		{"pointer_move", 1, 1, ""}, // a mouse passing by
		{"pointer_down", 10, 20, "-T -d 10 20\n"},
		{"pointer_move", 10, 20, ""},
		{"pointer_move", 12, 40, "-T -m 10 20 12 40 20\n"},
		{"pointer_move", -3, 60, "-T -m 12 40 0 60 20\n"},
		{"pointer_up", 0, 60, "-T -u 0 60\n"},
		{"tap", 5, 6, "-T -c 5 6\n"},
		{"pointer_down", 7, 8, "-T -d 7 8\n"},
	} {
		if err := s.Input(t.Context(), protocol.RemoteInputEvent{Kind: e.kind, X: e.x, Y: e.y}); err != nil {
			t.Fatal(e, err)
		}
		want.WriteString(e.args)
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if got, _ := os.ReadFile(log); string(got) == want.String() {
				break
			} else if time.Now().After(end) {
				t.Fatalf("got %q, want %q", got, want.String())
			}
		}
	}
	if err := s.Input(t.Context(), protocol.RemoteInputEvent{Kind: "text"}); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatal(err)
	}
	s.Close()
	want.WriteString("-T -u 7 8\n") // a viewer left during a press
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if got, _ := os.ReadFile(log); string(got) == want.String() {
			break
		} else if time.Now().After(end) {
			t.Fatalf("got %q, want %q", got, want.String())
		}
	}
}

func TestShellScreenUnavailable(t *testing.T) {
	a, _, _ := guestShell(t, "exit 127")
	if _, err := a.OpenLive(t.Context()); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatal(err)
	}
	a, _, _ = guestShell(t, `echo broken > "$4"`)
	if _, err := a.OpenLive(t.Context()); !errors.Is(err, errors.ErrUnsupported) || !strings.Contains(err.Error(), "JPEG") {
		t.Fatal(err)
	}
	if _, err := (provider.HDC{Target: "usb-device"}).Stream("shell"); err == nil {
		t.Fatal("allowed USB")
	}
}
