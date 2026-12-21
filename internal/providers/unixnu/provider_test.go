package unixnu

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"clivm/internal/protocol"
	"clivm/internal/providers"
	"clivm/internal/providers/qemu"
	"clivm/internal/storage"
)

func values(args []string, flag string) []string {
	var out []string
	for n := 0; n+1 < len(args); n++ {
		if args[n] == flag {
			out = append(out, args[n+1])
		}
	}
	return out
}

func expect(t *testing.T, args []string, flag string, want ...string) {
	t.Helper()
	if got := values(args, flag); !slices.Equal(got, want) {
		t.Errorf("%s: got %q, want %q", flag, got, want)
	}
}

func paths() InstancePaths {
	return InstancePaths{
		TemplateBundle: TemplateBundle{"/fw.fd", "/vm/boot.img", "/base/os.raw", "/vm/data-store.img"},
		WorkDir:        "/vm", ControlPort: 8001, AppBridgePort: 8002, VNCPort: 5907,
	}
}

func TestBuildQEMUArgs(t *testing.T) {
	x := paths()
	for _, backend := range []Backend{BackendQEMUHVF, BackendQEMUKVM} {
		t.Run(string(backend), func(t *testing.T) {
			c := Config{Backend: backend, EnableKSM: backend == BackendQEMUKVM}
			a, err := BuildQEMUArgs(c, x)
			if err != nil {
				t.Fatal(err)
			}
			again, _ := BuildQEMUArgs(c, x)
			if !slices.Equal(a, again) {
				t.Fatal("unstable arguments")
			}
			if c.EnableKSM {
				expect(t, a, "-accel", "kvm")
				expect(t, a, "-M", "virt,gic-version=3,highmem=on,memory-backend=ram")
				expect(t, a, "-object", "memory-backend-memfd,id=ram,size=6144M,merge=on,share=on")
			} else {
				expect(t, a, "-accel", "hvf")
				expect(t, a, "-M", "virt,gic-version=3,highmem=on")
				expect(t, a, "-object")
			}
			expect(t, a, "-bios", x.FirmwarePath)
			expect(t, a, "-cpu", "host")
			expect(t, a, "-smp", "6")
			expect(t, a, "-m", "6144")
			expect(t, a, "-display", "none")
			expect(t, a, "-vnc", "127.0.0.1:7")
			expect(t, a, "-qmp", "unix:/vm/qmp.sock,server=on,wait=off")
			expect(t, a, "-drive", "if=none,id=boot,format=raw,readonly=off,file=/vm/boot.img",
				"if=none,id=system,format=raw,readonly=on,file.locking=off,file=/base/os.raw",
				"if=none,id=data,format=raw,readonly=off,file=/vm/data-store.img")
			expect(t, a, "-device", "virtio-gpu-pci", "virtio-blk-pci,drive=boot,bootindex=1",
				"virtio-blk-pci,drive=system,bootindex=2", "virtio-blk-pci,drive=data,bootindex=3",
				"virtio-net-pci,id=nic0,netdev=net0")
			expect(t, a, "-netdev", "user,id=net0,hostfwd=tcp:127.0.0.1:8001-:7733,hostfwd=tcp:127.0.0.1:8002-:7734")
		})
	}
	x.AppBridgePort = 0
	x.SystemOSPath = "/base/os,readonly=off"
	a, err := BuildQEMUArgs(Config{Backend: BackendQEMUHVF, GuestHelperPort: 42, GPU: "ramfb"}, x)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, a, "-netdev", "user,id=net0,hostfwd=tcp:127.0.0.1:8001-:42")
	if !slices.Contains(a, "ramfb") || !strings.HasSuffix(values(a, "-drive")[1], "readonly=on,file.locking=off,file=/base/os,,readonly=off") {
		t.Fatal(a)
	}
	extra := []string{"-drive", "if=none,id=iso,media=cdrom,file=/My Disk/tools.iso", "-device", "usb-storage,drive=iso"}
	a, err = BuildQEMUArgs(Config{Backend: BackendQEMUHVF, Resolution: "1280X800", ExtraArgs: extra}, x)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(a, "virtio-gpu-pci,xres=1280,yres=800") || !slices.Equal(a[len(a)-len(extra):], extra) {
		t.Fatal(a)
	}
}

func TestBuildCrosvmArgs(t *testing.T) {
	x := paths()
	for _, backend := range []Backend{BackendCrosvmGunyah, BackendCrosvmKVM} {
		c := Config{Backend: backend, CPUAffinity: backend == BackendCrosvmGunyah}
		a, err := BuildCrosvmArgs(c, x)
		if err != nil {
			t.Fatal(err)
		}
		if a[0] != "run" {
			t.Fatal(a)
		}
		expect(t, a, "--cpus", "6")
		expect(t, a, "--mem", "6144")
		expect(t, a, "--bios", x.FirmwarePath)
		expect(t, a, "--socket", "/vm/crosvm.sock")
		expect(t, a, "--block", x.BootImagePath, x.SystemOSPath+",ro", x.DataStorePath)
		expect(t, a, "--vnc-server", "host=127.0.0.1,port=5907")
		expect(t, a, "--gpu", "backend=2d,displays=[[hidden=true]]")
		for _, flag := range []string{"--protected-vm-without-firmware", "--hugepages", "--prepare-lend-mthp-mode", "--cpu-affinity"} {
			if slices.Contains(a, flag) != c.CPUAffinity {
				t.Fatal(a)
			}
		}
		if c.CPUAffinity {
			expect(t, a, "--hypervisor", "gunyah")
			expect(t, a, "--prepare-lend-mthp-mode", "chunked")
			expect(t, a, "--cpu-affinity", "0=0:1=1:2=2:3=3:4=4:5=5")
		} else {
			expect(t, a, "--hypervisor", "kvm")
		}
	}
	a, err := BuildCrosvmArgs(Config{Backend: BackendCrosvmGunyah, GPU: "ramfb"}, x)
	if err != nil || slices.Contains(a, "--cpu-affinity") || !slices.Contains(a, "--hugepages") || !slices.Contains(a, "--simplefb") {
		t.Fatal(a, err)
	}
	expect(t, a, "--simplefb", "width=1920,height=1080")
	a, err = BuildCrosvmArgs(Config{Backend: BackendCrosvmKVM, GPU: "ramfb", Resolution: "1280x800"}, x)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, a, "--simplefb", "width=1280,height=800")
}

func TestInvalidArgs(t *testing.T) {
	for _, c := range []Config{{Backend: BackendCrosvmKVM}, {Backend: BackendQEMUHVF, EnableKSM: true},
		{Backend: BackendQEMUKVM, GPU: "bad"}, {Backend: BackendQEMUHVF, CPUs: -1}, {Backend: BackendQEMUHVF, GPU: "droidvm-gpu"}} {
		if _, err := BuildQEMUArgs(c, paths()); err == nil {
			t.Fatal(c)
		}
	}
	for name, c := range map[string]Config{
		"ramfb resolution":  {Backend: BackendQEMUHVF, GPU: "ramfb", Resolution: "1280x800"},
		"bad resolution":    {Backend: BackendQEMUHVF, Resolution: "1280"},
		"tiny resolution":   {Backend: BackendQEMUHVF, Resolution: "10x10"},
		"crosvm virtio-gpu": {Backend: BackendCrosvmKVM, Resolution: "1280x800"},
		"crosvm extra":      {Backend: BackendCrosvmKVM, ExtraArgs: []string{"--gpu", "x"}},
		"window":            {Backend: BackendQEMUHVF, ExtraArgs: []string{"-display", "cocoa"}},
		"monitor":           {Backend: BackendQEMUHVF, ExtraArgs: []string{"--monitor=stdio"}},
		"qmp":               {Backend: BackendQEMUHVF, ExtraArgs: []string{"-qmp", "tcp:0.0.0.0:4444"}},
		"vnc":               {Backend: BackendQEMUKVM, ExtraArgs: []string{"-vnc", ":0"}},
	} {
		build := BuildQEMUArgs
		if !c.Backend.qemu() {
			build = BuildCrosvmArgs
		}
		if a, err := build(c, paths()); err == nil {
			t.Errorf("%s: accepted %q", name, a)
		}
	}
	// DroidVM's crosvm accepts its own GPU name.
	if a, err := BuildCrosvmArgs(Config{Backend: BackendCrosvmGunyah, GPU: "droidvm-gpu"}, paths()); err != nil || !slices.Contains(a, "--gpu") {
		t.Fatal(a, err)
	}
	x := paths()
	x.ControlPort = x.AppBridgePort
	if _, err := BuildQEMUArgs(Config{Backend: BackendQEMUHVF}, x); err == nil {
		t.Fatal("conflicting ports")
	}
	x.DataStorePath = x.SystemOSPath
	if _, err := BuildCrosvmArgs(Config{Backend: BackendCrosvmGunyah}, x); err == nil {
		t.Fatal("aliased disks")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func template(t *testing.T) providers.InstanceSpec {
	t.Helper()
	base := t.TempDir()
	for _, name := range []string{"edk2-aarch64.fd", "boot.img", "systemos.img", "data-store.img"} {
		must(t, os.WriteFile(filepath.Join(base, name), []byte(name), 0400))
	}
	return providers.InstanceSpec{InstanceID: "vm", TemplateDir: base, WorkDir: t.TempDir(),
		Recipe: protocol.EnvironmentRecipe{Target: protocol.TargetMacOS, OSVersion: "27"}}
}

func contents(t *testing.T, path, want string) {
	t.Helper()
	b, err := os.ReadFile(path)
	must(t, err)
	if string(b) != want {
		t.Fatalf("%s contains %q, want %q", path, b, want)
	}
}

func stat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	fi, err := os.Stat(path)
	must(t, err)
	return fi
}

func absent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected %s removed, got %v", path, err)
	}
}

// Every mock VM owns a real listener. Stop joins the accept loop and any
// in-flight connection, so a test cannot succeed with a forgotten server.
type mockVM struct {
	listener net.Listener
	done     chan struct{}
	args     []string
	commands []string // read only after Done
	paused   bool
}

func (m *mockVM) Done() <-chan struct{} { return m.done }
func (m *mockVM) Err() error            { return nil }
func (m *mockVM) Stop() error {
	if m.listener != nil {
		m.listener.Close()
	}
	<-m.done
	return nil
}

func (m *mockVM) serve() {
	defer close(m.done)
	for {
		conn, err := m.listener.Accept()
		if err != nil {
			return
		}
		m.respond(conn)
		conn.Close()
	}
}

func (m *mockVM) respond(conn net.Conn) {
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	enc, dec := json.NewEncoder(conn), json.NewDecoder(conn)
	enc.Encode(map[string]any{"QMP": map[string]any{"version": map[string]any{}}})
	for {
		var req struct {
			Execute   string
			Arguments struct{ Filename string }
			ID        uint64
		}
		if dec.Decode(&req) != nil {
			return
		}
		m.commands = append(m.commands, req.Execute)
		result := map[string]any{}
		switch req.Execute {
		case "screendump":
			if err := os.WriteFile(req.Arguments.Filename, []byte("P6\n1 1\n255\nABC"), 0600); err != nil {
				return
			}
		case "stop":
			m.paused = true
		case "cont":
			m.paused = false
		case "query-status":
			result["running"] = !m.paused
		}
		if enc.Encode(map[string]any{"id": req.ID, "return": result}) != nil {
			return
		}
	}
}

type mockStarter struct {
	mu    sync.Mutex
	procs []*mockVM
}

func (s *mockStarter) Start(ctx context.Context, dir, bin string, args []string) (Process, error) {
	m := &mockVM{args: slices.Clone(args), done: make(chan struct{})}
	var path string
	switch args[0] {
	case "suspend", "resume":
		close(m.done)
	case "run":
		path = values(args, "--socket")[0]
	default:
		path = strings.TrimSuffix(strings.TrimPrefix(values(args, "-qmp")[0], "unix:"), ",server=on,wait=off")
	}
	if path != "" {
		l, err := net.Listen("unix", path)
		if err != nil {
			return nil, err
		}
		m.listener = l
		go m.serve()
	}
	s.mu.Lock()
	s.procs = append(s.procs, m)
	s.mu.Unlock()
	return m, nil
}

func (s *mockStarter) joined(t *testing.T, count int) {
	t.Helper()
	if len(s.procs) != count {
		t.Fatalf("started %d, want %d", len(s.procs), count)
	}
	for _, m := range s.procs {
		select {
		case <-m.Done():
		default:
			t.Fatal("unreaped mock process")
		}
	}
}

func healthy(context.Context, string) (providers.BarrierReport, error) {
	return providers.BarrierReport{ChannelOK: true, NetworkResetOK: true, GraphicsCanaryOK: true}, nil
}

func TestEightConcurrentMacOS(t *testing.T) {
	ctx := t.Context()
	spec := template(t)
	starter := &mockStarter{}
	p := NewProvider(Config{Backend: BackendQEMUHVF, Starter: starter, GuestProbe: healthy})
	sys := filepath.Join(spec.TemplateDir, "systemos.img")
	before := stat(t, sys)
	const count = 8
	var handles [count]*providers.InstanceHandle
	var errs [count]error
	var wg sync.WaitGroup
	start := make(chan struct{})
	for n := range count {
		wg.Go(func() {
			<-start
			s := spec
			s.InstanceID = fmt.Sprintf("vm%d", n)
			h, err := p.Create(ctx, s)
			handles[n] = h
			if err == nil {
				err = p.Start(ctx, s.InstanceID)
			}
			errs[n] = err
		})
	}
	close(start)
	wg.Wait()
	t.Cleanup(func() {
		for _, h := range handles {
			if h != nil {
				_ = p.Destroy(context.Background(), h.InstanceID)
			}
		}
	})
	for _, err := range errs {
		must(t, err)
	}
	seen := map[string]bool{}
	diskInfo := []os.FileInfo{stat(t, filepath.Join(spec.TemplateDir, "data-store.img")), stat(t, filepath.Join(spec.TemplateDir, "boot.img")), before}
	for n, h := range handles {
		if h.ProviderName != "unixnu-virt" || h.Target != protocol.TargetMacOS || h.Execution != protocol.ExecNativeVM {
			t.Fatal(h)
		}
		for _, v := range []string{h.ControlEndpoint, h.AppBridgeAddr, "127.0.0.1:" + h.Metadata["vnc_port"], h.WorkDir, h.Metadata["qmp"]} {
			if v == "" || seen[v] {
				t.Fatal("missing or repeated resource", v)
			}
			seen[v] = true
		}
		if !os.SameFile(before, stat(t, h.Metadata["systemos"])) {
			t.Fatal("SystemOS not shared")
		}
		absent(t, filepath.Join(h.WorkDir, "systemos.img"))
		cowMethod := string(storage.MethodAPFSClone)
		if runtime.GOOS == "linux" {
			cowMethod = string(storage.MethodReflink)
		}
		if p.cfg.Storage.SupportsCoW(spec.TemplateDir) && (h.Metadata["data_clone"] != cowMethod || h.Metadata["boot_clone"] != cowMethod) {
			t.Fatal("expected real CoW clones", h.Metadata)
		}
		for _, name := range []string{"data-store.img", "boot.img"} {
			path := filepath.Join(h.WorkDir, name)
			info := stat(t, path)
			for _, other := range diskInfo {
				if os.SameFile(info, other) {
					t.Fatal("shared writable disk", path)
				}
			}
			diskInfo = append(diskInfo, info)
			contents(t, path, name)
			if n == 0 {
				must(t, os.WriteFile(path, []byte("mutated"), 0600))
			}
			contents(t, filepath.Join(spec.TemplateDir, name), name)
		}
	}
	t.Logf("eight VMs, %s boot and data clones, 24 distinct ports", handles[0].Metadata["data_clone"])
	for _, h := range handles {
		wg.Go(func() {
			for _, op := range []func(context.Context, string) error{p.Pause, p.Resume} {
				if err := op(ctx, h.InstanceID); err != nil {
					t.Error(err)
					return
				}
			}
			if _, err := p.VerifyRestoreBarrier(ctx, h.InstanceID); err != nil {
				t.Error(err)
			}
			if err := p.Destroy(ctx, h.InstanceID); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	starter.joined(t, count)
	for _, m := range starter.procs {
		drives := values(m.args, "-drive")
		if len(drives) != 3 || drives[1] != "if=none,id=system,format=raw,readonly=on,file.locking=off,file="+qemuEscape(sys) {
			t.Fatal(drives)
		}
		if !slices.Equal(m.commands, []string{"qmp_capabilities", "query-status", "qmp_capabilities", "stop", "qmp_capabilities", "cont", "qmp_capabilities", "query-status"}) {
			t.Fatal(m.commands)
		}
	}
	for _, h := range handles {
		absent(t, h.WorkDir)
		absent(t, h.Metadata["qmp"])
		if d := filepath.Dir(h.Metadata["qmp"]); d != h.WorkDir {
			absent(t, d)
		}
	}
	after := stat(t, sys)
	if !os.SameFile(before, after) || before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("modified SystemOS")
	}
	contents(t, sys, "systemos.img")
	if len(p.instances) != 0 {
		t.Fatal("leaked instance")
	}
	ports.Lock()
	defer ports.Unlock()
	for n := range ports.used {
		if seen[loopback(n)] {
			t.Fatal("leaked port", n)
		}
	}
}

func TestResetAndBarrier(t *testing.T) {
	ctx := t.Context()
	spec := template(t)
	spec.Recipe.Target = protocol.TargetIOS
	starter := &mockStarter{}
	report, _ := healthy(ctx, "")
	var probeAddr string
	p := NewProvider(Config{Backend: BackendQEMUKVM, Starter: starter, GuestProbe: func(_ context.Context, addr string) (providers.BarrierReport, error) {
		probeAddr = addr
		return report, nil
	}})
	h, err := p.Create(ctx, spec)
	must(t, err)
	defer p.Destroy(ctx, h.InstanceID)
	must(t, p.Start(ctx, h.InstanceID))
	must(t, p.Pause(ctx, h.InstanceID))
	if _, err := p.VerifyRestoreBarrier(ctx, h.InstanceID); err == nil || probeAddr != "" {
		t.Fatal("paused barrier passed")
	}
	must(t, p.Resume(ctx, h.InstanceID))
	must(t, p.Reset(ctx, h.InstanceID, protocol.ResetDevice))
	data := filepath.Join(h.WorkDir, "data-store.img")
	for _, scope := range []protocol.ResetScope{protocol.ResetAppData, protocol.ResetScenario} {
		must(t, os.WriteFile(data, []byte("dirty"), 0600))
		old := stat(t, data)
		must(t, p.Reset(ctx, h.InstanceID, scope))
		if os.SameFile(old, stat(t, data)) {
			t.Fatal("disk not replaced")
		}
		contents(t, data, "data-store.img")
		absent(t, data+".new")
	}
	if !slices.Contains(starter.procs[0].commands, "system_reset") {
		t.Fatal("missing system_reset")
	}
	for _, skew := range []int64{-1001, -1000, 0, 1000, 1001} {
		report.ClockSkewMS = skew
		r, err := p.VerifyRestoreBarrier(ctx, h.InstanceID)
		pass := skew >= -1000 && skew <= 1000
		if (err == nil) != pass || (r.FailureReason == "") != pass || r.ClockSkewMS != skew || probeAddr != h.ControlEndpoint {
			t.Fatal(skew, r, err)
		}
	}
	report.ClockSkewMS = 0
	for _, field := range []*bool{&report.GraphicsCanaryOK, &report.ChannelOK, &report.NetworkResetOK} {
		*field = false
		if _, err := p.VerifyRestoreBarrier(ctx, h.InstanceID); err == nil {
			t.Fatal("unhealthy guest accepted")
		}
		*field = true
	}
	must(t, starter.procs[2].Stop())
	if _, err := p.VerifyRestoreBarrier(ctx, h.InstanceID); err == nil {
		t.Fatal("dead VM accepted")
	}
	must(t, p.Destroy(ctx, h.InstanceID))
	starter.joined(t, 3)
}

func TestCrosvmLifecycle(t *testing.T) {
	ctx := t.Context()
	s := template(t)
	must(t, os.Rename(filepath.Join(s.TemplateDir, "systemos.img"), filepath.Join(s.TemplateDir, "os.raw")))
	fw := filepath.Join(s.TemplateDir, "edk2-gunyah-novgpu.fd")
	must(t, os.WriteFile(fw, []byte("gunyah"), 0400))
	starter := &mockStarter{}
	p := NewProvider(Config{Backend: BackendCrosvmGunyah, Starter: starter, TemplateDir: s.TemplateDir, GuestProbe: healthy})
	s.TemplateDir = ""
	h, err := p.Create(ctx, s)
	must(t, err)
	defer p.Destroy(ctx, h.InstanceID)
	must(t, p.Start(ctx, h.InstanceID))
	must(t, p.Pause(ctx, h.InstanceID))
	must(t, p.Resume(ctx, h.InstanceID))
	_, err = p.VerifyRestoreBarrier(ctx, h.InstanceID)
	must(t, err)
	must(t, p.Destroy(ctx, h.InstanceID))
	starter.joined(t, 3)
	expect(t, starter.procs[0].args, "--bios", fw)
	expect(t, starter.procs[0].args, "--vnc-server", "host=127.0.0.1,port="+h.Metadata["vnc_port"])
	for n, cmd := range []string{"suspend", "resume"} {
		expect(t, starter.procs[n+1].args, cmd, h.Metadata["crosvm"])
	}
	absent(t, h.Metadata["crosvm"])
}

func TestFailedStartAndDuplicateCleanup(t *testing.T) {
	ctx := t.Context()
	s := template(t)
	p := NewProvider(Config{Backend: BackendQEMUHVF, Binary: filepath.Join(s.WorkDir, "missing")})
	h, err := p.Create(ctx, s)
	must(t, err)
	if _, err := p.Create(ctx, s); err == nil {
		t.Fatal("accepted duplicate")
	}
	if err := p.Start(ctx, s.InstanceID); err == nil {
		t.Fatal("started missing binary")
	}
	must(t, p.Destroy(ctx, h.InstanceID))
	entries, err := os.ReadDir(s.WorkDir)
	must(t, err)
	if len(entries) != 0 {
		t.Fatal(entries)
	}
}

func TestBackgroundProcess(t *testing.T) {
	exe, err := os.Executable()
	must(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	proc, err := (execStarter{}).Start(ctx, t.TempDir(), exe, []string{"-test.run=^$"})
	cancel()
	must(t, err)
	defer proc.Stop()
	select {
	case <-proc.Done():
		must(t, proc.Err())
	case <-time.After(10 * time.Second):
		t.Fatal("child process not reaped")
	}
}

func TestProviderContract(t *testing.T) {
	p := NewProvider(Config{})
	if p.Name() != "unixnu-virt" || p.ExecutionKind() != protocol.ExecNativeVM ||
		!slices.Equal(p.SupportedTargets(), []protocol.TargetOS{protocol.TargetMacOS, protocol.TargetIOS}) {
		t.Fatal("unexpected provider identity")
	}
	want := protocol.LifecycleCapabilities{ColdBoot: protocol.CapConditional, DiskClone: protocol.CapAvailable,
		PauseResume: protocol.CapAvailable, SaveRestore: protocol.CapConditional, ConcurrentMemoryFork: protocol.CapUnsupported}
	if got := p.LifecycleCapabilities(); got != want {
		t.Fatal(got)
	}
	if !errors.Is(p.FocusNativeWindow(t.Context(), "vm"), errors.ErrUnsupported) {
		t.Fatal("expected headless provider")
	}
}

type cloneRecorder struct {
	storage.Driver
	sources []string
	fail    bool
}

func (d *cloneRecorder) CloneFile(ctx context.Context, src, dst string) (storage.CloneReport, error) {
	d.sources = append(d.sources, src)
	if d.fail {
		return storage.CloneReport{}, errors.New("simulated clone failure")
	}
	return d.Driver.CloneFile(ctx, src, dst)
}

func TestFailedResetPreservesGuest(t *testing.T) {
	ctx := t.Context()
	s := template(t)
	base, err := (Config{}).ResolveTemplate(s.TemplateDir)
	must(t, err)
	s.TemplateDir = ""
	starter := &mockStarter{}
	driver := &cloneRecorder{Driver: defaultStorage()}
	p := NewProvider(Config{Backend: BackendQEMUHVF, Template: base, Storage: driver, Starter: starter, GuestProbe: healthy})
	h, err := p.Create(ctx, s)
	must(t, err)
	defer p.Destroy(ctx, h.InstanceID)
	must(t, p.Start(ctx, h.InstanceID))
	data := filepath.Join(h.WorkDir, "data-store.img")
	must(t, os.WriteFile(data, []byte("keep"), 0600))
	driver.fail = true
	if err := p.Reset(ctx, h.InstanceID, protocol.ResetScenario); err == nil {
		t.Fatal("unexpected reset success")
	}
	contents(t, data, "keep")
	absent(t, data+".new")
	_, err = p.VerifyRestoreBarrier(ctx, h.InstanceID)
	must(t, err)
	if len(starter.procs) != 1 {
		t.Fatal("restarted despite clone failure")
	}
	driver.fail = false
	must(t, p.Pause(ctx, h.InstanceID))
	must(t, p.Reset(ctx, h.InstanceID, protocol.ResetAppData))
	if _, err := p.VerifyRestoreBarrier(ctx, h.InstanceID); err == nil {
		t.Fatal("reset lost paused state")
	}
	must(t, p.Resume(ctx, h.InstanceID))
	must(t, p.Destroy(ctx, h.InstanceID))
	starter.joined(t, 2)
	if !slices.Equal(driver.sources, []string{base.BootImagePath, base.DataStorePath, base.DataStorePath, base.DataStorePath}) {
		t.Fatal("unexpected clone sources", driver.sources)
	}
}

func TestRejectSystemOSAlias(t *testing.T) {
	s := template(t)
	base, err := (Config{}).ResolveTemplate(s.TemplateDir)
	must(t, err)
	link := filepath.Join(s.TemplateDir, "alias.img")
	must(t, os.Link(base.SystemOSPath, link))
	base.DataStorePath = link
	p := NewProvider(Config{Backend: BackendQEMUHVF, Template: base})
	if _, err = p.Create(t.Context(), s); err == nil {
		t.Fatal("accepted SystemOS as writable disk")
	}
}

type canceledStart struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (s *canceledStart) Start(context.Context, string, string, []string) (Process, error) {
	s.cancel()
	return s, nil
}
func (s *canceledStart) Done() <-chan struct{} { return s.done }
func (s *canceledStart) Err() error            { return nil }
func (s *canceledStart) Stop() error           { close(s.done); return nil }

func TestCanceledStartReapsProcess(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := template(t)
	starter := &canceledStart{cancel: cancel, done: make(chan struct{})}
	p := NewProvider(Config{Backend: BackendQEMUHVF, Starter: starter})
	h, err := p.Create(ctx, s)
	must(t, err)
	defer p.Destroy(t.Context(), h.InstanceID)
	if err = p.Start(ctx, h.InstanceID); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	select {
	case <-starter.done:
	default:
		t.Fatal("unreaped process after cancellation")
	}
}

func hashDisk(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	must(t, err)
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	must(t, err)
	return string(h.Sum(nil))
}

func TestQCOW2Lifecycle(t *testing.T) {
	bin, err := exec.LookPath("qemu-img")
	if err != nil {
		t.Skip(err)
	}
	ctx := t.Context()
	s := template(t)
	before := map[string]string{}
	for _, name := range []string{"boot.img", "data-store.img", "systemos.img"} {
		path := filepath.Join(s.TemplateDir, name)
		must(t, os.Chmod(path, 0600))
		must(t, os.Truncate(path, 16<<20))
		must(t, os.Chmod(path, 0400))
		before[path] = hashDisk(t, path)
	}
	starter := &mockStarter{}
	driver := &cloneRecorder{fail: true}
	p := NewProvider(Config{Backend: BackendQEMUHVF, QEMUImg: bin, OverlayMode: "qcow2", Storage: driver, Starter: starter})
	h, err := p.Create(ctx, s)
	must(t, err)
	defer func() {
		if p.instances[s.InstanceID] != nil {
			_ = p.Destroy(ctx, s.InstanceID)
		}
	}()
	if h.Metadata["boot_clone"] != string(storage.MethodQCOW2) || h.Metadata["data_clone"] != string(storage.MethodQCOW2) || h.Metadata["systemos"] != filepath.Join(s.TemplateDir, "systemos.img") {
		t.Fatal(h.Metadata)
	}
	for _, name := range []string{"boot", "data-store"} {
		path := filepath.Join(h.WorkDir, name+".qcow2")
		base := filepath.Join(s.TemplateDir, name+".img")
		if stat(t, path).Size() >= stat(t, base).Size()/16 {
			t.Fatal("not thin", path)
		}
		absent(t, filepath.Join(h.WorkDir, name+".img"))
		if ioBin, e := exec.LookPath("qemu-io"); e == nil {
			out, err := exec.CommandContext(ctx, ioBin, "-f", "qcow2", "-c", "write -P 0x5a 0 4096", path).CombinedOutput()
			if err != nil {
				t.Fatal(err, string(out))
			}
		}
	}
	absent(t, filepath.Join(h.WorkDir, "systemos.img"))
	must(t, p.Start(ctx, h.InstanceID))
	drives := values(starter.procs[0].args, "-drive")
	for _, n := range []int{0, 2} {
		if !strings.Contains(drives[n], "format=qcow2,backing.read-only=on,backing.file.locking=off") {
			t.Fatal(drives)
		}
	}
	if !strings.Contains(drives[1], "readonly=on,file.locking=off,file="+qemuEscape(h.Metadata["systemos"])) {
		t.Fatal(drives)
	}
	data, w, height, err := p.CaptureFrame(ctx, h.InstanceID)
	must(t, err)
	if w != 1 || height != 1 || len(data) == 0 {
		t.Fatal("missing screendump")
	}
	path := filepath.Join(h.WorkDir, "data-store.qcow2")
	old := stat(t, path)
	must(t, p.Reset(ctx, h.InstanceID, protocol.ResetScenario))
	format, err := storage.DetectDiskFormat(ctx, bin, path)
	must(t, err)
	if os.SameFile(old, stat(t, path)) || format != "qcow2" || len(driver.sources) != 0 {
		t.Fatal("reset did not replace thin overlay")
	}
	must(t, p.Destroy(ctx, h.InstanceID))
	starter.joined(t, 2)
	absent(t, h.WorkDir)
	absent(t, h.Metadata["qmp"])
	for path, hash := range before {
		if hashDisk(t, path) != hash || stat(t, path).Mode().Perm() != 0400 {
			t.Fatal("modified base", path)
		}
	}
}

func TestOverlayFailureNeverCopies(t *testing.T) {
	s := template(t)
	for _, mode := range []string{"qcow2", "unknown"} {
		driver := &cloneRecorder{fail: true}
		p := NewProvider(Config{Backend: BackendQEMUKVM, OverlayMode: mode, QEMUImg: filepath.Join(s.WorkDir, "missing"), Storage: driver})
		if _, err := p.Create(t.Context(), s); err == nil || len(driver.sources) != 0 {
			t.Fatal(mode, err, driver.sources)
		}
		entries, err := os.ReadDir(s.WorkDir)
		must(t, err)
		if len(entries) != 0 {
			t.Fatal(entries)
		}
	}
}

// Exercise the exact generated drives and monitor on a real headless VM.
func TestHVFOverlayDrives(t *testing.T) {
	if os.Getenv("CLIVM_TEST_HVF") != "1" {
		t.Skip("set CLIVM_TEST_HVF=1 on Apple Silicon")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	s := template(t)
	fw := filepath.Join(s.TemplateDir, "edk2-aarch64.fd")
	must(t, os.Chmod(fw, 0600))
	must(t, os.WriteFile(fw, []byte{0, 0, 0, 0x14}, 0600))
	p := NewProvider(Config{Backend: BackendQEMUHVF, CPUs: 1, MemoryMiB: 256, OverlayMode: "qcow2"})
	h, err := p.Create(ctx, s)
	must(t, err)
	defer p.Destroy(ctx, h.InstanceID)
	if err = p.Start(ctx, h.InstanceID); err != nil {
		log, _ := os.ReadFile(filepath.Join(h.WorkDir, "runtime.log"))
		t.Fatalf("%v: %s", err, log)
	}
	_, w, height, err := p.CaptureFrame(ctx, h.InstanceID)
	must(t, err)
	t.Logf("QMP frame %dx%d", w, height)
}

func TestOverlaySelection(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		backend Backend
		mode    string
		want    bool
	}{
		{BackendQEMUHVF, "clone", false},
		{BackendQEMUHVF, "qcow2", true},
		{BackendQEMUKVM, "auto", true},
		{BackendQEMUHVF, "", true},
		{BackendCrosvmKVM, "qcow2", false},
		{BackendCrosvmGunyah, "auto", false},
	} {
		c := Config{Backend: tc.backend, OverlayMode: tc.mode}
		// /dev and the local scratch directory normally have distinct devices.
		// An unknown device must also avoid a potentially huge ordinary copy.
		data := os.DevNull
		if storage.SameFilesystem(data, dir) {
			data = filepath.Join(dir, "unknown")
		}
		got, err := c.useQCOW2(data, dir)
		if err != nil || got != tc.want {
			t.Fatal(tc, got, err)
		}
	}
}

func TestSnapshotRestore(t *testing.T) {
	ctx := t.Context()
	for _, mode := range []string{"clone", "qcow2"} {
		if _, err := exec.LookPath("qemu-img"); mode == "qcow2" && err != nil {
			continue
		}
		s := template(t)
		p := NewProvider(Config{Backend: BackendQEMUHVF, OverlayMode: mode, Starter: &mockStarter{}})
		h, err := p.Create(ctx, s)
		must(t, err)
		defer p.Destroy(ctx, h.InstanceID)
		must(t, p.Start(ctx, h.InstanceID))
		s.CheckpointPath = t.TempDir()
		_, err = p.SaveSnapshot(ctx, h.InstanceID, s.CheckpointPath, providers.SnapshotSaveOptions{})
		must(t, err)
		if p.instances[h.InstanceID].paused {
			t.Fatal("guest left paused")
		}
		s.InstanceID = "copy"
		copy, err := p.Create(ctx, s)
		must(t, err)
		defer p.Destroy(ctx, copy.InstanceID)
		if mode == "qcow2" {
			backing, err := storage.QCOW2Backing(filepath.Join(copy.WorkDir, "boot.qcow2"))
			must(t, err)
			if backing != filepath.Join(s.CheckpointPath, "boot.qcow2") {
				t.Fatal(backing)
			}
		} else {
			must(t, os.WriteFile(filepath.Join(copy.WorkDir, "data-store.img"), []byte("changed"), 0600))
			contents(t, filepath.Join(s.CheckpointPath, "data-store.img"), "data-store.img")
		}
	}
}

// Startup failures name the step and keep the end of runtime.log, which
// Destroy removes together with the instance.
func TestStartupErrorsIncludeLog(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		timeout      time.Duration
		want         []string
	}{
		{"exit", `echo "qemu-system-aarch64: -device droidvm-gpu: 'droidvm-gpu' is not a valid device model name" >&2; exit 1`, 10 * time.Second,
			[]string{"start qemu: VM process exited: exit status 1", "runtime.log:\nqemu-system-aarch64: -device droidvm-gpu"}},
		// The deadline leaves a loaded host time to start the script and
		// write the warning the error must include.
		{"silent", `echo "qemu-system-aarch64: warning: host does not support a requested feature" >&2; exec sleep 30`, 2 * time.Second,
			[]string{"start qemu: QEMU monitor ", "did not answer within", "last error: ", "context deadline exceeded", "runtime.log:\nqemu-system-aarch64: warning"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := template(t)
			bin := filepath.Join(t.TempDir(), "qemu")
			must(t, os.WriteFile(bin, []byte("#!/bin/sh\n"+tc.script+"\n"), 0700))
			p := NewProvider(Config{Backend: BackendQEMUHVF, Binary: bin})
			h, err := p.Create(t.Context(), s)
			must(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), tc.timeout)
			defer cancel()
			err = p.Start(ctx, h.InstanceID)
			if err == nil {
				t.Fatal("started")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("missing %q in %v", want, err)
				}
			}
			if strings.Count(err.Error(), "runtime.log:") != 1 {
				t.Error("log repeated", err)
			}
			if tc.name == "silent" && !errors.Is(err, context.DeadlineExceeded) {
				t.Error(err)
			}
			must(t, p.Destroy(t.Context(), h.InstanceID))
			absent(t, h.WorkDir)
		})
	}
}

// lateTimer is a context whose deadline has passed but whose timer has not
// fired yet, as happens on a busy host.
type lateTimer struct {
	context.Context
	deadline time.Time
}

func (c lateTimer) Deadline() (time.Time, bool) { return c.deadline, true }

// A monitor attempt that starts after the deadline fails with a timeout of
// its own. waitReady still reports the deadline, not that dial error.
func TestWaitReadyAfterDeadline(t *testing.T) {
	passed, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	late, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	for name, ctx := range map[string]context.Context{"passed": passed, "late timer": lateTimer{late, time.Now().Add(-time.Second)}} {
		i := &instance{paths: InstancePaths{SocketPath: filepath.Join(t.TempDir(), "qmp.sock")}}
		err := i.waitReady(ctx, BackendQEMUHVF)
		if err == nil || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "QEMU monitor ") ||
			!strings.Contains(err.Error(), "did not answer within") {
			t.Fatal(name, err)
		}
	}
}

// A failed barrier names the step, the QEMU state, a screen saved beside the
// instance directories and a hint, instead of a bare deadline error.
func TestRestoreBarrierDiagnostics(t *testing.T) {
	unreachable := func(ctx context.Context, _ string) (providers.BarrierReport, error) {
		<-ctx.Done()
		return providers.BarrierReport{}, errors.Join(ctx.Err(), &GuestUnreachableError{Attempts: 3, Err: io.EOF})
	}
	silent := func(ctx context.Context, _ string) (providers.BarrierReport, error) {
		<-ctx.Done()
		return providers.BarrierReport{}, ctx.Err()
	}
	blank := func(context.Context, string) (providers.BarrierReport, error) {
		return providers.BarrierReport{ChannelOK: true, NetworkResetOK: true}, nil
	}
	for _, tc := range []struct {
		name     string
		probe    GuestProbe
		pause    bool
		deadline bool
		want     []string
	}{
		{"refused", unreachable, false, true, []string{"guest helper did not answer on 127.0.0.1:", "(guest TCP 7733) within", "after 3 attempts, last error: EOF: context deadline exceeded\n", "nothing listens on TCP 7733"}},
		{"silent", silent, false, true, []string{"guest helper did not answer on", "within 300ms: context deadline exceeded\n", "stuck in firmware"}},
		{"canary", blank, false, false, []string{"answered but the barrier failed: graphics canary did not change\n", "CLIVM_UNIXNU_GPU"}},
		{"stopped", healthy, true, false, []string{"QEMU did not report a running guest: guest not running", "QEMU: stopped", "guest-panicked"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := template(t)
			p := NewProvider(Config{Backend: BackendQEMUHVF, Starter: &mockStarter{}, GuestProbe: tc.probe})
			p.barrierWait = 300 * time.Millisecond
			h, err := p.Create(t.Context(), s)
			must(t, err)
			defer p.Destroy(t.Context(), h.InstanceID)
			must(t, p.Start(t.Context(), h.InstanceID))
			if tc.pause {
				// Stop the guest behind the provider's back, as a crash would.
				must(t, p.instances[h.InstanceID].qmp(t.Context(), (*qemu.QMPClient).Stop))
			}
			r, err := p.VerifyRestoreBarrier(t.Context(), h.InstanceID)
			if err == nil || r.FailureReason != err.Error() || errors.Is(err, context.DeadlineExceeded) != tc.deadline {
				t.Fatal(r, err)
			}
			screen := filepath.Join(s.WorkDir, "diagnostics", filepath.Base(h.WorkDir)+"-barrier.png")
			want := append(tc.want, "screen: "+screen, "hint: ")
			if !tc.pause {
				want = append(want, "QEMU: running")
			}
			for _, w := range want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("missing %q in %v", w, err)
				}
			}
			data, err := os.ReadFile(screen)
			must(t, err)
			if _, err := png.Decode(bytes.NewReader(data)); err != nil {
				t.Fatal(err)
			}
		})
	}
}
