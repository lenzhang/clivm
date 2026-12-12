package darwin

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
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
	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.RequestURI != "/status" {
			t.Error(r.RequestURI)
		}
		fmt.Fprintf(w, `{"value":{"ready":%t}}`, polls.Add(1) > 1)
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
		case "get_app_container":
			return []byte(dir), nil
		case "launch":
			return []byte("app: 99"), nil
		case "bootstatus":
			if d, ok := ctx.Deadline(); !ok || time.Until(d) > time.Minute {
				t.Fatal("unbounded boot")
			}
		case "io":
			var b bytes.Buffer
			err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 2)))
			return b.Bytes(), err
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
	if err != nil || s.WDA == nil || s.WDA.BaseURL != server.URL || s.WDA.Scale != 1 {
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
	if strings.Join(calls, ",") != "clone template clivm-one,terminate device app,get_app_container device app data,launch device app,bootstatus device -b,io device screenshot --type=png -" {
		t.Fatal(calls)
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
