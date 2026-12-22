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
sh -c "$script" >"`+dir+`/pipe$$" &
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

func TestShellScreenUnavailable(t *testing.T) {
	a, _, _ := guestShell(t, "exit 127")
	if _, err := a.OpenLive(t.Context()); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatal(err)
	}
	a, _, _ = guestShell(t, `echo broken > "$4"`)
	s, err := a.OpenLive(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.NextFrame(t.Context()); err == nil || !strings.Contains(err.Error(), "JPEG") {
		t.Fatal(err)
	}
	if _, err := (provider.HDC{Target: "usb-device"}).Stream("shell"); err == nil {
		t.Fatal("allowed USB")
	}
}
