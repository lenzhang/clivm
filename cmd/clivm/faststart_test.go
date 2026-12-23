package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"clivm/internal/bootstrap"
	p "clivm/internal/protocol"
)

func TestFastStartSetup(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", dir)
	t.Setenv("CLIVM_SOCKET", "")
	t.Setenv("CLIVM_HOST_CONFIG", filepath.Join(dir, "host.json"))
	wait := settle[p.TargetWindows]
	settle[p.TargetWindows] = 0
	defer func() { settle[p.TargetWindows] = wait }()
	target, memory, uses := p.TargetWindows, "saved", true
	var calls, snapshots []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, p.RouteSnapshotByName)
		switch {
		case r.Method == "POST" && r.URL.Path == p.RouteSessions:
			var req p.UpRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Target != target || req.Provider != fastProvider[target] || req.AppID != "" || req.Snapshot != "" {
				t.Errorf("%+v %v", req, err)
			}
			cfg, err := bootstrap.LoadHostConfig()
			if err != nil {
				t.Error(err)
			}
			s := p.SessionInfo{Identity: p.IdentityTuple{SessionID: "s"}, Target: req.Target}
			if !req.Cold && uses {
				s.Snapshot, s.Start = *cfg.FastStart(target), p.StartContinued
			}
			calls = append(calls, map[bool]string{true: "cold", false: "warm"}[req.Cold])
			json.NewEncoder(w).Encode(s)
		case r.Method == "DELETE" && name != r.URL.Path:
			calls = append(calls, "delete")
			snapshots = slices.DeleteFunc(snapshots, func(s string) bool { return s == name })
			fmt.Fprint(w, "{}")
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/down"):
			calls = append(calls, "down")
			fmt.Fprint(w, `{"ok":true}`)
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, p.SubSnapshot):
			var req p.SnapshotSaveRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			calls, snapshots = append(calls, "save"), append(snapshots, req.Name)
			json.NewEncoder(w).Encode(p.SnapshotInfo{Name: req.Name, Provider: "qemu-hvf-win", Metadata: map[string]string{"memory": memory}})
		default:
			t.Error(r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()
	t.Setenv("CLIVM_HOST", srv.URL)
	setup := func(code int, args string) string {
		t.Helper()
		calls = nil
		var out bytes.Buffer
		if got := run(t.Context(), strings.Fields("setup --target "+args), nil, &out, &out); got != code {
			t.Fatalf("exit %d: %s", got, &out)
		}
		return out.String()
	}
	config := func() string {
		t.Helper()
		cfg, err := bootstrap.LoadHostConfig()
		if err != nil {
			t.Fatal(err)
		}
		return cfg.WindowsFastStart
	}
	want := func(list ...string) {
		t.Helper()
		if !slices.Equal(calls, list) {
			t.Fatal(calls)
		}
	}
	for _, args := range []string{"macos --fast-start", "all --fast-start", "windows --fast-start --force", "windows --fast-start --dir x"} {
		setup(1, args)
		want()
	}
	setup(0, "windows --fast-start --dry-run")
	want()
	setup(0, "windows --fast-start")
	want("cold", "save", "down", "warm", "down")
	first := config()
	if !strings.HasPrefix(first, "fast-start-windows-") || !slices.Equal(snapshots, []string{first}) {
		t.Fatal(first, snapshots)
	}

	// A guest without its memory, or one that the daemon does not use, must
	// not replace the one that works.
	if err := bootstrap.SaveHostConfig(bootstrap.HostConfig{WindowsFastStart: "older", WindowsTemplate: "template"}); err != nil {
		t.Fatal(err)
	}
	snapshots = []string{"older"}
	memory = ""
	if out := setup(1, "windows --fast-start"); !strings.Contains(out, "did not save the guest's memory") || config() != "older" {
		t.Fatal(out, config())
	}
	want("cold", "save", "down", "delete")
	memory, uses = "saved", false
	if out := setup(1, "windows --fast-start"); !strings.Contains(out, "did not use the snapshot") || config() != "older" {
		t.Fatal(out, config())
	}
	want("cold", "save", "down", "warm", "down", "delete")
	if !slices.Equal(snapshots, []string{"older"}) {
		t.Fatal(snapshots)
	}

	uses = true
	setup(0, "windows --fast-start")
	want("cold", "save", "down", "warm", "down", "delete")
	if len(snapshots) != 1 || snapshots[0] != config() || config() == "older" {
		t.Fatal(snapshots, config())
	}
	setup(0, "windows --fast-start=false")
	want("delete")
	if b, err := os.ReadFile("host.json"); err != nil || strings.Contains(string(b), "fast_start") || !strings.Contains(string(b), "template") || len(snapshots) != 0 {
		t.Fatal(string(b), err, snapshots)
	}
	setup(0, "windows --fast-start=false")
	want()

	// The Simulator, which iOS sessions use by default, has no fast start.
	target = p.TargetIOS
	defer func(d time.Duration) { settle[target] = d }(settle[target])
	settle[target] = 0
	if out := setup(0, "ios --fast-start"); !strings.Contains(out, "ios --provider vphone now continues") {
		t.Error(out)
	}
	want("cold", "save", "down", "warm", "down")
}
