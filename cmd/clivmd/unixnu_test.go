package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"clivm/internal/adapters/apple"
	"clivm/internal/daemon"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
	"clivm/internal/providers/unixnu"
	"clivm/internal/storage"
)

func TestUnixnuGuestSocket(t *testing.T) {
	if _, err := unixnuGuestBridge("192.0.2.1:7733"); err == nil {
		t.Fatal("accepted non-loopback guest address")
	}
	dir, err := os.MkdirTemp(".", "guest-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", filepath.Join(dir, "guest.sock"))
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: mockGuestHandler("")}
	defer server.Close()
	go server.Serve(ln)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	report, err := probeUnixnuGuest(ctx, ln.Addr().String())
	if err != nil || !report.ChannelOK {
		t.Fatalf("Unix guest barrier: %+v, %v", report, err)
	}
}

// A helper that never answers is reported as unreachable with its last
// transport error, so the provider can name the stalled barrier step.
func TestUnixnuGuestUnreachable(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 600*time.Millisecond)
	defer cancel()
	_, err = probeUnixnuGuest(ctx, addr)
	var unreachable *unixnu.GuestUnreachableError
	if !errors.As(err, &unreachable) || unreachable.Attempts < 2 || !errors.Is(err, context.DeadlineExceeded) ||
		!strings.Contains(unreachable.Err.Error(), "connection refused") {
		t.Fatalf("%#v %v", unreachable, err)
	}
}

// Observe the real host clone driver without replacing its filesystem operations.
type unixnuDisks struct {
	storage.Driver
	data sync.Map // destination path -> storage.CloneReport
}

func (d *unixnuDisks) CloneFile(ctx context.Context, src, dst string) (storage.CloneReport, error) {
	report, err := d.Driver.CloneFile(ctx, src, dst)
	if err == nil && filepath.Base(dst) == "data-store.img" {
		d.data.Store(dst, report)
	}
	return report, err
}

type mockUnixnuStarter struct {
	template string
	mu       sync.Mutex
	guests   []*mockUnixnuGuest
}

type mockUnixnuGuest struct {
	dir          string
	qmp          net.Listener
	control, app *http.Server
	done         chan struct{}
}

func (g *mockUnixnuGuest) Done() <-chan struct{} { return g.done }
func (g *mockUnixnuGuest) Err() error            { return nil }
func (g *mockUnixnuGuest) Stop() error {
	g.control.Close()
	g.app.Close()
	g.qmp.Close()
	<-g.done
	return nil
}

func (s *mockUnixnuStarter) Start(_ context.Context, dir, _ string, args []string) (unixnu.Process, error) {
	data := filepath.Join(dir, "data-store.img")
	system := filepath.Join(s.template, "systemos.img")
	if !slices.Contains(args, "if=none,id=system,format=raw,readonly=on,file.locking=off,file="+system) ||
		!slices.Contains(args, "if=none,id=data,format=raw,readonly=off,file="+data) {
		return nil, fmt.Errorf("wrong guest disk attachments: %q", args)
	}
	var socket, control, app string
	for _, arg := range args {
		if path, ok := strings.CutPrefix(arg, "unix:"); ok {
			socket, _, _ = strings.Cut(path, ",")
		}
		for _, field := range strings.Split(arg, ",") {
			if addr, ok := strings.CutPrefix(field, "hostfwd=tcp:"); ok {
				host, port, _ := strings.Cut(addr, "-:")
				switch port {
				case "7733":
					control = host
				case "7734":
					app = host
				}
			}
		}
	}
	if socket == "" || !strings.HasPrefix(control, "127.0.0.1:") || !strings.HasPrefix(app, "127.0.0.1:") {
		return nil, fmt.Errorf("missing guest endpoints: %q", args)
	}
	qmp, err := net.Listen("unix", socket)
	if err != nil {
		return nil, err
	}
	helper, err := net.Listen("tcp4", control)
	if err != nil {
		qmp.Close()
		return nil, err
	}
	bridge, err := net.Listen("tcp4", app)
	if err != nil {
		helper.Close()
		qmp.Close()
		return nil, err
	}
	g := &mockUnixnuGuest{
		dir: dir, qmp: qmp, done: make(chan struct{}),
		control: &http.Server{Handler: mockGuestHandler(data)},
		app:     &http.Server{Handler: mockAppBridge(data)},
	}
	go g.control.Serve(helper)
	go g.app.Serve(bridge)
	go g.serveQMP()
	s.mu.Lock()
	s.guests = append(s.guests, g)
	s.mu.Unlock()
	return g, nil
}

// Both startup and the restore barrier open a fresh QMP connection.
func (g *mockUnixnuGuest) serveQMP() {
	defer close(g.done)
	for {
		conn, err := g.qmp.Accept()
		if err != nil {
			return
		}
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		fmt.Fprintln(conn, `{"QMP":{"version":{}}}`)
		dec := json.NewDecoder(conn)
		for _, cmd := range []string{"qmp_capabilities", "query-status"} {
			var req struct {
				Execute string
				ID      uint64
			}
			if dec.Decode(&req) != nil || req.Execute != cmd {
				break
			}
			fmt.Fprintf(conn, "{\"id\":%d,\"return\":{\"running\":true}}\n", req.ID)
		}
		conn.Close()
	}
}

// The text field lives on the actual disk attached to this guest.
func mockGuestHandler(data string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /barrier", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(providers.BarrierReport{ChannelOK: true, NetworkResetOK: true, GraphicsCanaryOK: true, ClockSkewMS: -42})
	})
	mux.HandleFunc("GET /frame", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(p.FramePacket{Epoch: 1, Data: []byte("frame")})
	})
	mux.HandleFunc("POST /deploy", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			AppID    string `json:"app_id"`
			Artifact string `json:"artifact_path"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.AppID == "" || req.Artifact != req.AppID+".app" {
			http.Error(w, "wrong deployment app ID", http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, `{"pid":123}`)
	})
	mux.HandleFunc("GET /tree", func(w http.ResponseWriter, r *http.Request) {
		value, err := os.ReadFile(data)
		if err != nil || r.URL.Query().Get("pid") != "123" {
			http.Error(w, "invalid app or disk", http.StatusBadRequest)
			return
		}
		field := apple.AXNode{Role: "AXTextField", Title: "Message", Value: string(value), Enabled: true}
		field.Position.X, field.Position.Y, field.Size.Width, field.Size.Height = 10, 10, 200, 24
		json.NewEncoder(w).Encode(field)
	})
	// The adapter resolves the field on the host and types at its centre.
	mux.HandleFunc("POST /input", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Action p.ActionRequest }
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Action.Kind != p.ActionType || req.Action.From == nil ||
			req.Action.From.X != 110 || req.Action.From.Y != 22 {
			http.Error(w, "invalid action", http.StatusBadRequest)
			return
		}
		if err := os.WriteFile(data, []byte(req.Action.Text), 0600); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, `{"ok":true}`)
	})
	return mux
}

func mockAppBridge(data string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /__clivm/rpc", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     uint64
			Method string
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "invalid RPC", http.StatusBadRequest)
			return
		}
		var result any
		switch req.Method {
		case "ping":
			result = map[string]bool{"ok": true}
		case "capabilities":
			result = map[string]any{"capabilities": map[string]p.CapabilityDescriptor{
				"mock.data": {Status: p.CapAvailable, Source: data},
			}}
		default:
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	})
	return mux
}

func TestStorageTiers(t *testing.T) {
	base, work := t.TempDir(), t.TempDir()
	t.Setenv("CLIVM_TEMPLATE_DIR", base)
	t.Setenv("CLIVM_EPHEMERAL_DIR", work)
	t.Setenv("CLIVM_UNIXNU_TEMPLATE_DIR", "")
	t.Setenv("CLIVM_UNIXNU_OVERLAY_MODE", "qcow2")
	for _, key := range []string{"CLIVM_UNIXNU_GPU", "CLIVM_UNIXNU_RESOLUTION", "CLIVM_UNIXNU_EXTRA_ARGS"} {
		t.Setenv(key, "")
	}
	cfg := unixnuConfigFromEnv()
	if cfg.TemplateDir != base || cfg.OverlayMode != "qcow2" || cfg.GPU != "" || cfg.Resolution != "" || cfg.ExtraArgs != nil {
		t.Fatal(cfg)
	}
	t.Setenv("CLIVM_UNIXNU_GPU", " Virtio-GPU ")
	t.Setenv("CLIVM_UNIXNU_RESOLUTION", "1280x800")
	t.Setenv("CLIVM_UNIXNU_EXTRA_ARGS", `-device 'usb-storage,drive=iso' -drive "if=none,id=iso,file=/My Disk/tools.iso"`)
	if c := unixnuConfigFromEnv(); c.GPU != "virtio-gpu" || c.Resolution != "1280x800" ||
		!slices.Equal(c.ExtraArgs, []string{"-device", "usb-storage,drive=iso", "-drive", "if=none,id=iso,file=/My Disk/tools.iso"}) {
		t.Fatal(c)
	}
	t.Setenv("CLIVM_UNIXNU_EXTRA_ARGS", `-drive "unterminated`)
	if c := unixnuConfigFromEnv(); c.ExtraArgs != nil {
		t.Fatal(c.ExtraArgs)
	}
	for _, key := range []string{"CLIVM_UNIXNU_GPU", "CLIVM_UNIXNU_RESOLUTION", "CLIVM_UNIXNU_EXTRA_ARGS"} {
		t.Setenv(key, "")
	}
	t.Setenv("CLIVM_QEMU_TEMPLATE_DIR", "")
	t.Setenv("CLIVM_QEMU_KERNEL", "")
	t.Setenv("CLIVM_QEMU_FIRMWARE", "")
	t.Setenv("CLIVM_WIN_FIRMWARE", "legacy.fd")
	if c, dir := qemuConfigFromEnv(base); dir != base || c.Firmware != "legacy.fd" {
		t.Fatal(c, dir)
	}
	t.Setenv("CLIVM_QEMU_RESOLUTION", "1920x1080")
	t.Setenv("CLIVM_QEMU_DISK_BUS", "NVMe")
	t.Setenv("CLIVM_QEMU_EXTRA_ARGS", `-drive "if=none,id=iso,media=cdrom,file=/Volumes/My Disk/virtio-win.iso" -device usb-storage,drive=iso`)
	if c, _ := qemuConfigFromEnv(base); c.DisplayDevice != "virtio-gpu-pci" || c.Resolution != "1920x1080" || c.DiskBus != "nvme" ||
		len(c.ExtraArgs) != 4 || c.ExtraArgs[1] != "if=none,id=iso,media=cdrom,file=/Volumes/My Disk/virtio-win.iso" {
		t.Fatal(c)
	}
	t.Setenv("CLIVM_QEMU_DISPLAY", "ramfb")
	t.Setenv("CLIVM_QEMU_RESOLUTION", "")
	t.Setenv("CLIVM_QEMU_DISK_BUS", "")
	t.Setenv("CLIVM_QEMU_EXTRA_ARGS", "")
	t.Setenv("CLIVM_QEMU_BOOT_TIMEOUT", "20m")
	if c, _ := qemuConfigFromEnv(base); c.DisplayDevice != "ramfb" || c.DiskBus != "" || c.ExtraArgs != nil || c.BootTimeout != 20*time.Minute {
		t.Fatal(c)
	}
	t.Setenv("CLIVM_QEMU_DISPLAY", "")
	t.Setenv("CLIVM_QEMU_BOOT_TIMEOUT", "soon")
	if c, _ := qemuConfigFromEnv(base); c.BootTimeout != 0 {
		t.Fatal(c.BootTimeout)
	}

	linux := t.TempDir()
	t.Setenv("CLIVM_QEMU_TEMPLATE_DIR", linux)
	t.Setenv("CLIVM_QEMU_FIRMWARE", "code.fd")
	t.Setenv("CLIVM_QEMU_KERNEL", "Image")
	t.Setenv("CLIVM_QEMU_INITRD", "initrd")
	t.Setenv("CLIVM_QEMU_APPEND", "console=ttyAMA0 quiet")
	t.Setenv("CLIVM_QEMU_DISABLE_TPM", "1")
	t.Setenv("CLIVM_QEMU_CPUS", "2")
	t.Setenv("CLIVM_QEMU_MEM_MIB", "512")
	c, dir := qemuConfigFromEnv(base)
	if dir != linux || c.Firmware != "code.fd" || c.Target != "linux" || c.KernelPath != "Image" || c.InitrdPath != "initrd" ||
		c.KernelAppend != "console=ttyAMA0 quiet" || !c.DisableTPM || c.CPUs != 2 || c.MemoryMiB != 512 {
		t.Fatal(c, dir)
	}
	d := daemon.New(buildDefaultRegistry(nil))
	defer d.Close()
	// Both registrations must reach their own template even with a kernel set.
	for provider, root := range map[string]string{"qemu-hvf-linux": linux, "qemu-hvf-win": base} {
		if _, err := d.Up(t.Context(), p.UpRequest{Provider: provider}); err == nil || !strings.Contains(err.Error(), root) {
			t.Fatalf("%s did not reach %s: %v", provider, root, err)
		}
	}
	for _, override := range []string{"", t.TempDir()} {
		root := work
		if override != "" {
			root = override
		}
		tiers := storage.ResolveTierConfig()
		tiers.EphemeralRoot = root
		d := daemon.New(buildTieredRegistry(nil, cfg, tiers))
		defer d.Close()
		s, err := d.Up(t.Context(), p.UpRequest{Provider: "torture"})
		if err != nil {
			t.Fatal(err)
		}
		if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 {
			t.Fatal(entries, err)
		}
		if err := d.Down(s.Identity.SessionID); err != nil {
			t.Fatal(err)
		}
		if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
			t.Fatal(entries, err)
		}
	}
}
