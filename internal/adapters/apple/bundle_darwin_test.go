package apple

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBundleMetadata(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Test.app")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>CFBundleExecutable</key><string>DifferentName</string></dict></plist>`
	if err := os.WriteFile(filepath.Join(dir, "Info.plist"), []byte(plist), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "DifferentName"), thin(PLATFORM_IOS), 0600); err != nil {
		t.Fatal(err)
	}
	s := Simulator{}
	if _, err := s.ValidateBundle(t.Context(), dir); !errors.Is(err, ErrDeviceBuild) {
		t.Fatal(err)
	}
}

func TestSimulatorHotDelta(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	src := filepath.Join(root, "build", "Demo.app")
	dst := filepath.Join(root, "installed", "Demo.app")
	data := filepath.Join(root, "data")
	for _, dir := range []string{src, dst, data} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(dir, name string, contents []byte) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, contents, 0700); err != nil {
			t.Fatal(err)
		}
		stamp := time.Unix(1700000000, 0)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{src, dst} {
		write(dir, "Demo", thin(PLATFORM_IOSSIMULATOR))
		write(dir, "Info.plist", []byte(`<plist version="1.0"><dict><key>CFBundleExecutable</key><string>Demo</string><key>CFBundleIdentifier</key><string>dev.demo</string></dict></plist>`))
	}
	write(src, "asset", []byte("new"))
	write(dst, "asset", []byte("old"))
	write(dst, "removed", []byte("stale"))
	write(data, "saved", []byte("keep"))
	unchanged, err := os.Stat(filepath.Join(dst, "Demo"))
	if err != nil {
		t.Fatal(err)
	}

	s := Simulator{AppID: "dev.demo", UDID: "sim"}
	var calls []string
	installed := false
	terminations := 0
	s.Run = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		if bin == "/usr/bin/plutil" || bin == "/usr/bin/rsync" {
			return Runner(nil).command(ctx, bin, args...)
		}
		cmd := strings.Join(args, " ")
		calls = append(calls, cmd)
		switch cmd {
		case "simctl get_app_container sim dev.demo app":
			if !installed {
				return nil, errors.New("not installed")
			}
			return []byte(dst + "\n"), nil
		case "simctl install sim " + src:
			installed = true
		case "simctl terminate sim dev.demo":
			if terminations++; terminations == 2 {
				return nil, errors.New(notRunningText)
			}
		case "simctl launch sim dev.demo":
			return []byte("dev.demo: 123"), nil
		default:
			t.Fatal(cmd)
		}
		return nil, nil
	}
	// The last deploy has nothing to sync and finds the app already stopped.
	for i, want := range []string{"simctl install sim " + src, "simctl terminate sim dev.demo", "simctl terminate sim dev.demo"} {
		calls = nil
		rep, err := s.DeployApp(ctx, src, "hot")
		if err != nil || rep.Replaced != (i < 2) || rep.PID != 123 || len(calls) != 3 || calls[1] != want {
			t.Fatal(rep, calls, err)
		}
	}
	if info, err := os.Stat(filepath.Join(dst, "Demo")); err != nil || !os.SameFile(unchanged, info) {
		t.Fatal("rewrote unchanged executable", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "removed")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("stale asset", err)
	}
	for path, want := range map[string]string{filepath.Join(data, "saved"): "keep", filepath.Join(dst, "asset"): "new"} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatal(path, string(got), err)
		}
	}
	redirect := filepath.Join(root, "Redirect.app")
	if err := os.Symlink(data, redirect); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{redirect, src, data, ""} {
		if _, err := s.syncBundle(ctx, src, invalid); err == nil {
			t.Fatal("accepted invalid container", invalid)
		}
	}
}
