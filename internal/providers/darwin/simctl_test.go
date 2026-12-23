package darwin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"clivm/internal/adapters/apple"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
)

func TestAppSimulator(t *testing.T) {
	var polls, sources atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.RequestURI {
		case "/status":
			fmt.Fprintf(w, `{"value":{"ready":%t}}`, polls.Add(1) > 1)
		case "/source?format=xml":
			// The 2x2 pixel screenshots below show a 1x1 point screen.
			sources.Add(1)
			fmt.Fprint(w, `{"value":"<XCUIElementTypeApplication width=\"1\" height=\"1\"/>"}`)
		default:
			t.Error(r.RequestURI)
		}
	}))
	defer server.Close()
	t.Setenv("CLIVM_IOS_WDA_URL", server.URL)
	dir := t.TempDir()
	for _, sub := range []string{"Documents", "Library/Preferences", "Library/Caches"} {
		path := filepath.Join(dir, sub)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "file"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	r := NewSimctlProvider("template")
	var calls []string
	r.Run = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args[1:], " "))
		switch args[1] {
		case "clone":
			return []byte("device"), nil
		case "list":
			list, _ := mockDevice(t, args[4])
			return list, nil
		case "get_app_container":
			return []byte(dir), nil
		case "launch":
			return []byte("app: 99"), nil
		case "bootstatus":
			if d, ok := ctx.Deadline(); !ok || time.Until(d) > time.Minute {
				t.Fatal("unbounded boot")
			}
		case "io":
			return mockScreenshot(args[len(args)-1], 2)
		}
		return nil, nil
	}
	ctx := t.Context()
	spec := providers.InstanceSpec{InstanceID: "one"}
	spec.Recipe.AppID = "app"
	if _, err := r.Create(ctx, spec); err != nil {
		t.Fatal(err)
	}
	s, err := r.Adapter("one")
	if err != nil || s.WDA == nil || s.WDA.BaseURL != server.URL || s.WDA.Scale != 0 {
		t.Fatal(s, err)
	}
	if err := r.Reset(ctx, "one", p.ResetAppData); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"Documents", "Library/Preferences"} {
		if entries, err := os.ReadDir(filepath.Join(dir, sub)); err != nil || len(entries) > 0 {
			t.Fatal(entries, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "Library/Caches/file")); err != nil {
		t.Fatal(err)
	}
	if b, err := r.VerifyRestoreBarrier(ctx, "one"); err != nil || !b.ChannelOK || polls.Load() != 2 {
		t.Fatal(b, err)
	}
	if len(calls) != 8 || strings.Join(calls[:6], ",") != "clone template clivm-one,terminate device app,get_app_container device app data,launch device app,bootstatus device -b,list devices --json device" ||
		!strings.HasPrefix(calls[6], "install device /") || !strings.HasPrefix(calls[7], "io device screenshot --type=png ") {
		t.Fatal(calls)
	}
	// The graphics canary already derived the scale for later frames.
	if frame, err := s.CaptureFrame(ctx, 0); err != nil || frame.Scale != 2 || sources.Load() != 1 {
		t.Fatal(frame, err, sources.Load())
	}
}

func TestResetRejectsRedirectedDocuments(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "Caches"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("Caches", filepath.Join(dir, "Documents")); err != nil {
		t.Fatal(err)
	}
	s := &apple.Simulator{Run: func(context.Context, string, ...string) ([]byte, error) { return []byte(dir), nil }}
	if err := clearAppData(t.Context(), s); err == nil {
		t.Fatal("accepted symlinked Documents")
	}
}

func TestSimulatorSnapshotFallback(t *testing.T) {
	ctx := t.Context()
	t.Setenv("CLIVM_IOS_WDA_URL", "")
	src, dst := t.TempDir(), t.TempDir()
	app := filepath.Join(t.TempDir(), "Demo.app")
	if err := os.Mkdir(app, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "state"), []byte("v1"), 0600); err != nil {
		t.Fatal(err)
	}
	r := NewSimctlProvider("template")
	var calls []string
	on := map[string]bool{}
	r.Run = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args[1:], " "))
		switch args[1] {
		case "clone":
			switch args[2] {
			case "source":
				return []byte("saved"), nil
			case "saved":
				return nil, os.ErrNotExist
			}
			return []byte(strings.TrimPrefix(args[3], "clivm-")), nil
		case "boot":
			on[args[2]] = true
		case "shutdown":
			on[args[2]] = false
		case "list":
			list, _ := mockDevice(t, args[4])
			return list, nil
		case "get_app_container":
			if !on[args[2]] {
				return nil, errors.New("connection interrupted") // as simctl does
			}
			if args[4] == "app" {
				return []byte(app), nil
			}
			if args[2] == "source" {
				return []byte(src), nil
			}
			return []byte(dst), nil
		case "launch":
			return []byte("demo: 7"), nil
		case "spawn":
			return []byte("7\t0\tUIKitApplication:demo[1]\n"), nil
		case "io":
			return mockScreenshot(args[len(args)-1], 4)
		}
		return nil, nil
	}
	spec := providers.InstanceSpec{InstanceID: "source", Recipe: p.EnvironmentRecipe{AppID: "demo"}}
	if _, err := r.Create(ctx, spec); err != nil {
		t.Fatal(err)
	}
	defer r.Destroy(ctx, "source")
	if err := r.Start(ctx, "source"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.VerifyRestoreBarrier(ctx, "source"); err != nil {
		t.Fatal(err)
	}
	if s, err := r.Adapter("source"); err != nil {
		t.Fatal(err)
	} else if _, err = s.LaunchApp(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	spec.CheckpointPath = t.TempDir()
	if saved, err := r.SaveSnapshot(ctx, "source", spec.CheckpointPath, providers.SnapshotSaveOptions{Name: "v1"}); err != nil || !saved.Portable {
		t.Fatal(saved, err)
	}
	spec.InstanceID = "fork"
	if _, err := r.Create(ctx, spec); err != nil {
		t.Fatal(err)
	}
	defer r.Destroy(ctx, "fork")
	if err := r.Start(ctx, "fork"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.VerifyRestoreBarrier(ctx, "fork"); err != nil {
		t.Fatal(err)
	}
	log := strings.Join(calls, ",")
	if !strings.Contains(log, "shutdown source,clone source clivm-snap-v1-source,boot source,bootstatus source,launch source demo,clone saved clivm-fork,clone template clivm-fork") ||
		!strings.Contains(log, "bootstatus fork -b,list devices --json fork,install fork ") || !strings.Contains(log, "ios_app/Demo.app,get_app_container fork demo data") {
		t.Fatal(log)
	}
	b, err := os.ReadFile(filepath.Join(dst, "state"))
	if err != nil || string(b) != "v1" {
		t.Fatal(string(b), err)
	}
	if err = os.WriteFile(filepath.Join(dst, "state"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	b, err = os.ReadFile(filepath.Join(spec.CheckpointPath, "ios_data", "state"))
	if err != nil || string(b) != "v1" {
		t.Fatal(string(b), err)
	}
}
