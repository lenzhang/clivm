package darwin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"clivm/internal/adapters/apple"
	"clivm/internal/providers"
	"clivm/internal/storage"
)

func mockScreenshot(outPath string, size int) ([]byte, error) {
	if outPath == "-" || !strings.HasSuffix(outPath, ".png") {
		return nil, fmt.Errorf("unexpected screenshot path %q", outPath)
	}
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, size, size))); err != nil {
		return nil, err
	}
	return nil, os.WriteFile(outPath, b.Bytes(), 0600)
}

// mockDevice answers "simctl list devices --json UDID" for a device in a
// directory of its own, with app registrations that came from its source.
func mockDevice(t *testing.T, udid string) (list []byte, lsd string) {
	data := filepath.Join(t.TempDir(), udid, "data")
	lsd = filepath.Join(data, "var/db/lsd")
	if err := os.MkdirAll(lsd, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"com.apple.LaunchServices-1-v2.csstore", "SystemDataOnly-com.apple.LaunchServices-1-v2.csstore"} {
		if err := os.WriteFile(filepath.Join(lsd, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	list, err := json.Marshal(map[string]any{"devices": map[string]any{"iOS": []any{map[string]string{"udid": udid, "dataPath": data}}}})
	if err != nil {
		t.Fatal(err)
	}
	return list, lsd
}

func TestSimulator(t *testing.T) {
	r := NewSimctlProvider("template")
	list, lsd := mockDevice(t, "clone-id")
	var calls []string
	var outPath string
	r.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		switch args[1] {
		case "clone":
			return []byte("clone-id\n"), nil
		case "list":
			return list, nil
		case "io":
			outPath = args[len(args)-1]
			return mockScreenshot(outPath, 8)
		}
		return nil, nil
	}
	ctx := t.Context()
	if _, err := r.Create(ctx, providers.InstanceSpec{InstanceID: "test"}); err != nil {
		t.Fatal(err)
	}
	// The clone registers its own apps, not those of the template.
	if left, err := os.ReadDir(lsd); err != nil || len(left) != 1 || !strings.HasPrefix(left[0].Name(), "SystemDataOnly") {
		t.Fatal(left, err)
	}
	if err := r.Start(ctx, "test"); err != nil {
		t.Fatal(err)
	}
	if b, err := r.VerifyRestoreBarrier(ctx, "test"); err != nil || !b.GraphicsCanaryOK {
		t.Fatal(b, err)
	}
	if err := r.Destroy(ctx, "test"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(calls, []string{"xcrun simctl clone template clivm-test", "xcrun simctl list devices --json clone-id", "xcrun simctl boot clone-id", "xcrun simctl bootstatus clone-id", "xcrun simctl io clone-id screenshot --type=png " + outPath, "xcrun simctl delete clone-id"}) {
		t.Fatal(calls)
	}
}

func TestCloneThatCannotBeRepaired(t *testing.T) {
	foreign, lsd := mockDevice(t, "other")
	for _, list := range []string{"", `{"devices":{}}`, strings.Replace(string(foreign), `"udid":"other"`, `"udid":"copy"`, 1)} {
		var calls []string
		r := NewSimctlProvider("template")
		r.Run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			calls = append(calls, strings.Join(args[1:], " "))
			switch args[1] {
			case "clone":
				return []byte("copy"), nil
			case "list":
				return []byte(list), nil
			}
			return nil, nil
		}
		if _, err := r.Create(t.Context(), providers.InstanceSpec{InstanceID: "test"}); err == nil {
			t.Fatal("used a clone that runs the template's apps")
		}
		if calls[len(calls)-1] != "delete copy" {
			t.Fatal(calls)
		}
	}
	if left, err := os.ReadDir(lsd); err != nil || len(left) != 2 {
		t.Fatal("changed another simulator", left, err)
	}
}

type fakeRunner struct {
	addr                string
	failStart, failStop bool
}

func (f *fakeRunner) Start(context.Context, string, string) (apple.GuestBridge, error) {
	if f.failStart {
		return apple.GuestBridge{}, errors.New("start failed")
	}
	return apple.GuestBridge{Dial: func(ctx context.Context) (net.Conn, error) { return (&net.Dialer{}).DialContext(ctx, "tcp", f.addr) }}, nil
}

func (f *fakeRunner) Stop(context.Context, string) error {
	if f.failStop {
		return errors.New("stop failed")
	}
	return nil
}

func TestVMCapacity(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/barrier":
			fmt.Fprint(w, `{"channel_ok":true,"clock_skew_ms":10,"network_reset_ok":true,"graphics_canary_ok":true}`)
		case "/tree":
			fmt.Fprint(w, `{"role":"AXApplication","title":"App"}`)
		default:
			t.Error(r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ctx := t.Context()
	runner := &fakeRunner{addr: server.Listener.Addr().String()}
	a, b := NewVZProvider(runner), NewVZProvider(runner)
	for id, r := range map[string]*VZProvider{"a": a, "b": b, "c": b} {
		r.Clone = func(ctx context.Context, src, dst string) error { return nil }
		if _, err := r.Create(ctx, providers.InstanceSpec{InstanceID: id, TemplateDir: "template", WorkDir: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { runner.failStop = false; r.Destroy(context.Background(), id) })
	}
	runner.failStart = true
	if err := a.Start(ctx, "a"); err == nil {
		t.Fatal("failed start reported success")
	}
	runner.failStart = false
	if err := a.Start(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if err := b.Start(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	if err := b.Start(ctx, "c"); !errors.Is(err, ErrVZCapacity) {
		t.Fatal(err)
	}
	runner.failStop = true
	if err := a.Destroy(ctx, "a"); err == nil {
		t.Fatal("failed stop reported success")
	}
	if err := b.Start(ctx, "c"); !errors.Is(err, ErrVZCapacity) {
		t.Fatal("slot released on failed stop")
	}
	runner.failStop = false
	if err := a.Destroy(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if err := b.Start(ctx, "c"); err != nil {
		t.Fatal(err)
	}
	report, err := b.VerifyRestoreBarrier(ctx, "c")
	if err != nil || !report.GraphicsCanaryOK || report.ClockSkewMS != 10 {
		t.Fatal(report, err)
	}
	bridge, err := b.Bridge("c")
	if err != nil {
		t.Fatal(err)
	}
	tree, err := bridge.Tree(ctx, 123)
	if err != nil || tree.Title != "App" {
		t.Fatal(tree, err)
	}
}

type restoreRunner struct {
	fakeRunner
	id, bundle string
	args       []string
}

func (r *restoreRunner) StartWithOptions(ctx context.Context, id, bundle string, options VZStartOptions) (apple.GuestBridge, error) {
	r.id, r.bundle, r.args = id, bundle, options.Args()
	return r.Start(ctx, id, bundle)
}

func TestVZRestore(t *testing.T) {
	ctx := t.Context()
	spec := providers.InstanceSpec{InstanceID: "saved", WorkDir: t.TempDir(), TemplateDir: "matching-template", CheckpointPath: filepath.Join(t.TempDir(), "warm state.vzvmsave")}
	runner := &restoreRunner{}
	r := NewVZProvider(&runner.fakeRunner)
	r.Clone = func(context.Context, string, string) error { return nil }
	if _, err := r.Create(ctx, spec); err == nil {
		t.Fatal("ignored checkpoint with cold-only runner")
	}
	r.Runner = runner
	h, err := r.Create(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Destroy(ctx, spec.InstanceID)
	if err := r.Start(ctx, spec.InstanceID); err != nil {
		t.Fatal(err)
	}
	if runner.id != spec.InstanceID || runner.bundle != filepath.Join(h.WorkDir, "bundle") ||
		!reflect.DeepEqual(runner.args, []string{"--restore-state", spec.CheckpointPath}) {
		t.Fatal(runner)
	}
}

type saveRunner struct{ restoreRunner }

func (r *saveRunner) SaveSnapshot(ctx context.Context, id, path string) error {
	return os.WriteFile(path, []byte(id), 0600)
}

// busySaveRunner imitates a save that failed while still running in the
// runner, which rejects commands with "VM busy" until it finishes.
type busySaveRunner struct {
	restoreRunner
	busy, resumes int
}

func (r *busySaveRunner) SaveSnapshot(context.Context, string, string) error {
	return errors.New("apple-vz: save-state: context deadline exceeded")
}

func (r *busySaveRunner) Pause(context.Context, string) error { return nil }

func (r *busySaveRunner) Resume(context.Context, string) error {
	r.resumes++
	if r.resumes <= r.busy {
		return errors.New("apple-vz: resume: VM busy")
	}
	return nil
}

func TestVZSnapshotSaveFailureResumes(t *testing.T) {
	ctx := t.Context()
	for _, busy := range []int{0, 2} {
		runner := &busySaveRunner{busy: busy}
		r := NewVZProvider(runner)
		r.Clone = func(context.Context, string, string) error { return nil }
		if _, err := r.Create(ctx, providers.InstanceSpec{InstanceID: "s", TemplateDir: t.TempDir(), WorkDir: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
		defer r.Destroy(ctx, "s")
		if err := r.Start(ctx, "s"); err != nil {
			t.Fatal(err)
		}
		if _, err := r.SaveSnapshot(ctx, "s", t.TempDir(), providers.SnapshotSaveOptions{}); err == nil || !strings.Contains(err.Error(), "deadline exceeded") {
			t.Fatal(err)
		}
		if runner.resumes != busy+1 {
			t.Fatalf("resume attempts = %d, want %d", runner.resumes, busy+1)
		}
	}
}

func TestVZSnapshotBundle(t *testing.T) {
	ctx := t.Context()
	runner := &saveRunner{}
	r := NewVZProvider(runner)
	r.Clone = func(ctx context.Context, src, dst string) error {
		_, err := storage.NewDriver().CloneDir(ctx, src, dst)
		return err
	}
	spec := providers.InstanceSpec{InstanceID: "original", WorkDir: t.TempDir(), TemplateDir: t.TempDir()}
	h, err := r.Create(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Destroy(ctx, h.InstanceID)
	if err = r.Start(ctx, h.InstanceID); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(h.WorkDir, "bundle", "disk"), []byte("v1"), 0600); err != nil {
		t.Fatal(err)
	}
	spec.CheckpointPath = t.TempDir()
	if _, err = r.SaveSnapshot(ctx, h.InstanceID, spec.CheckpointPath, providers.SnapshotSaveOptions{}); err != nil {
		t.Fatal(err)
	}
	spec.InstanceID, spec.Cold = "boot", true
	if _, err := r.Create(ctx, spec); err == nil || !strings.Contains(err.Error(), "--cold") {
		t.Fatal("a saved VM can only continue", err)
	}
	spec.Cold = false
	for _, id := range []string{"warm", "cold"} {
		if id == "cold" {
			r.Runner = &runner.fakeRunner
		}
		spec.InstanceID = id
		fork, err := r.Create(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Destroy(ctx, id)
		if (r.machines[id].options.RestoreStatePath != "") != (id == "warm") {
			t.Fatal(r.machines[id].options)
		}
		path := filepath.Join(fork.WorkDir, "bundle", "disk")
		b, err := os.ReadFile(path)
		if err != nil || string(b) != "v1" {
			t.Fatal(string(b), err)
		}
		if err = os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
}
