package template

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"clivm/internal/protocol"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func put(t *testing.T, path, data string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(path), 0700))
	must(t, os.WriteFile(path, []byte(data), 0600))
}
func get(t *testing.T, path string) string {
	t.Helper()
	b, e := os.ReadFile(path)
	must(t, e)
	return string(b)
}
func sample(t *testing.T) (string, TemplateManifest) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "guest")
	f := FileEntry{Path: "images/disk #1.raw", Format: "raw", Size: 4, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("disk")))}
	m := TemplateManifest{Name: "guest", Target: TargetLinux, Arch: "arm64", Files: []FileEntry{f}}
	put(t, filepath.Join(dir, f.Path), "disk")
	must(t, WriteManifest(dir, m))
	return dir, m
}

func TestVerification(t *testing.T) {
	dir, m := sample(t)
	_, err := VerifyTemplate(dir)
	must(t, err)
	p := filepath.Join(dir, m.Files[0].Path)
	for _, s := range []string{"bad!", "bad"} {
		put(t, p, s)
		if _, err := VerifyTemplate(dir); err == nil {
			t.Fatal("accepted corruption")
		}
	}
	must(t, os.Remove(p))
	if _, err := VerifyTemplate(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	outside := t.TempDir()
	put(t, filepath.Join(outside, "disk #1.raw"), "disk")
	must(t, os.Remove(filepath.Dir(p)))
	must(t, os.Symlink(outside, filepath.Dir(p)))
	if _, err := VerifyTemplate(dir); err == nil {
		t.Fatal("followed symlink")
	}
	if _, err := PullTemplate(t.Context(), filepath.Dir(dir), m.Name, t.TempDir()); err == nil {
		t.Fatal("imported symlink")
	}
	for _, path := range []string{"../bad", "/bad", "a/../b", "a//b", `..\bad`, "C:/bad", "manifest.json", "."} {
		m.Files[0].Path = path
		raw, e := json.Marshal(m)
		must(t, e)
		put(t, filepath.Join(dir, manifestFile), string(raw))
		if _, err := VerifyTemplate(dir); err == nil {
			t.Fatalf("accepted %q", path)
		}
	}
}

func TestRegistry(t *testing.T) {
	dir, m := sample(t)
	root := filepath.Dir(dir)
	server := httptest.NewServer(http.FileServer(http.Dir(root)))
	defer server.Close()
	for _, src := range []string{root, (&url.URL{Scheme: "file", Path: root}).String(), server.URL} {
		dst := t.TempDir()
		_, err := PullTemplate(t.Context(), src, m.Name, dst)
		must(t, err)
		_, err = VerifyTemplate(filepath.Join(dst, m.Name))
		must(t, err)
		items, err := ListTemplates(dst)
		must(t, err)
		if len(items) != 1 || items[0].Name != m.Name {
			t.Fatal(items)
		}
		if _, err = PullTemplate(t.Context(), src, m.Name, dst); !errors.Is(err, os.ErrExist) {
			t.Fatal(err)
		}
		if _, err = PullTemplate(t.Context(), src, "../guest", dst); err == nil {
			t.Fatal("traversal")
		}
		file := filepath.Join(dir, m.Files[0].Path)
		put(t, file, "fake")
		dst = t.TempDir()
		if _, err = PullTemplate(t.Context(), src, m.Name, dst); err == nil {
			t.Fatal("bad hash")
		}
		entries, e := os.ReadDir(dst)
		must(t, e)
		if len(entries) != 0 {
			t.Fatal("partial publication", entries)
		}
		put(t, file, "disk")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := PullTemplate(ctx, root, m.Name, t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestLegacy(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "hvf-guest-arm64")
	put(t, filepath.Join(dir, "disk.qcow2"), "base")
	put(t, filepath.Join(dir, manifestFile), fmt.Sprintf(`{"alpine":"3.22.8","sha256":{"disk.qcow2":"%x"}}`, sha256.Sum256([]byte("base"))))
	list, e := ListTemplates(root)
	must(t, e)
	if len(list) != 1 || list[0].Files[0].Size != 4 || list[0].Target != TargetLinux {
		t.Fatal(list)
	}
	_, e = VerifyTemplate(dir)
	must(t, e)
	_, e = PullTemplate(t.Context(), root, filepath.Base(dir), t.TempDir())
	must(t, e)
}

func TestProvisioning(t *testing.T) {
	for _, tc := range []struct {
		target protocol.TargetOS
		file   string
		checks []string
	}{
		{protocol.TargetWindows, "autounattend.xml", []string{"arm64", "HideOnlineAccountScreens", "ProtectYourPC", "<Name>clivm", "ONLOGON", "ClivmWinHelper.exe --interactive", "7733", "NoLockScreen", "advfirewall firewall add rule name=ClivmWinHelper dir=in action=allow program=C:\\Clivm\\ClivmWinHelper.exe"}},
		{protocol.TargetWindows, "setup.ps1", []string{"pnputil.exe /add-driver", "viogpudo", "-Program $exe", "displayorder '{bootmgr}' /addfirst", "Resize-Partition", "schtasks.exe /Delete", "method`\":`\"version"}},
		{protocol.TargetMacOS, "com.clivm.macos-helper.plist", []string{"RunAtLoad", "clivm-macos-helper", "serve", "--vsock-port", "7733", "Aqua"}},
		{protocol.TargetMacOS, "setup.sh", []string{"com.clivm.macos-helper", "com.clivm.privileged", "privileged.sock", "pmset", "screenLock off", "softwareupdate"}},
		{protocol.TargetMacOS, "clivm.mobileconfig", []string{"com.apple.SetupAssistant.managed", "SkipSetupItems"}},
		{protocol.TargetMacOS, "tcc.json", []string{"kTCCServiceAccessibility", "kTCCServiceScreenCapture"}},
		{protocol.TargetAndroid, "config.ini", []string{"hw.keyboard=yes", "hw.gpu.mode=swiftshader_indirect"}},
		{protocol.TargetAndroid, "boot.sh", []string{"animator_duration_scale", "0.0"}},
	} {
		spec := BuildSpec{Name: "test", Target: tc.target, OutputDir: t.TempDir()}
		m, e := BuildTemplate(t.Context(), spec)
		must(t, e)
		dir := filepath.Join(spec.OutputDir, spec.Name)
		_, e = VerifyTemplate(dir)
		must(t, e)
		if m.Preauthorized || m.WarmSnapshot != nil {
			t.Fatal("unverified guest")
		}
		data := get(t, filepath.Join(dir, "provisioning", tc.file))
		if strings.HasPrefix(data, "<?xml") {
			dec := xml.NewDecoder(strings.NewReader(data))
			for {
				_, err := dec.Token()
				if err == io.EOF {
					break
				}
				must(t, err)
			}
		}
		for _, s := range tc.checks {
			if !strings.Contains(data, s) {
				t.Errorf("%s missing %q", tc.file, s)
			}
		}
	}
}

func TestDirectBoot(t *testing.T) {
	root := t.TempDir()
	put(t, filepath.Join(root, "vmlinuz-virt"), "kernel")
	put(t, filepath.Join(root, "initramfs-clivm.cpio.gz"), "initrd")
	for _, target := range []protocol.TargetOS{TargetLinux, TargetUniXNU} {
		if target == TargetUniXNU {
			t.Setenv("PATH", t.TempDir())
		}
		spec := BuildSpec{Name: "test", Target: target, OutputDir: t.TempDir(), SourceImage: root}
		m, e := BuildTemplate(t.Context(), spec)
		must(t, e)
		_, e = VerifyTemplate(filepath.Join(spec.OutputDir, spec.Name))
		must(t, e)
		if len(m.Files) != 3 || !strings.HasPrefix(m.Files[0].Path, "disk.") {
			t.Fatal(m)
		}
	}
}

func TestWarm(t *testing.T) {
	for _, snap := range []WarmSnapshotMeta{{Kind: WarmVZ, RelativePath: "test.vzvmsave"}, {Kind: WarmAndroid, RelativePath: "snapshots/default_boot"}} {
		dir, m := sample(t)
		plan, e := ResolveBootPlan(dir, true)
		must(t, e)
		if plan.Warm {
			t.Fatal(plan)
		}
		if _, e = RecordWarmSnapshot(dir, snap); e == nil {
			t.Fatal("missing state")
		}
		state := filepath.Join(dir, snap.RelativePath)
		if snap.Kind == WarmAndroid {
			state = filepath.Join(state, "ram.img")
		}
		put(t, state, "data")
		_, e = RecordWarmSnapshot(dir, snap)
		must(t, e)
		_, e = VerifyTemplate(dir)
		must(t, e)
		for _, prefer := range []bool{true, false} {
			plan, e = ResolveBootPlan(dir, prefer)
			must(t, e)
			if plan.Warm != prefer || prefer && plan.Snapshot.CapturedAt.IsZero() {
				t.Fatal(plan)
			}
		}
		put(t, state, "fake")
		plan, e = ResolveBootPlan(dir, true)
		must(t, e)
		if plan.Warm || plan.FallbackReason == "" {
			t.Fatal(plan)
		}
		must(t, os.Remove(state))
		plan, e = ResolveBootPlan(dir, true)
		must(t, e)
		if plan.Warm {
			t.Fatal(plan)
		}
		put(t, filepath.Join(dir, m.Files[0].Path), "fake")
		if _, e = ResolveBootPlan(dir, true); e == nil {
			t.Fatal("corrupt disk")
		}
	}
}

// Exercise real savevm metadata without booting a guest or opening a display.
func TestQEMUSaveVM(t *testing.T) {
	for _, bin := range []string{"qemu-img", "qemu-system-aarch64"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " unavailable")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	put(t, filepath.Join(dir, "kernel"), "kernel")
	put(t, filepath.Join(dir, "initrd"), "initrd")
	s := BuildSpec{Name: "qemu", Target: TargetLinux, OutputDir: dir, SourceImage: filepath.Join(dir, "kernel"), Initrd: filepath.Join(dir, "initrd")}
	_, err := BuildTemplate(ctx, s)
	must(t, err)
	bundle := filepath.Join(dir, s.Name)
	state := WarmSnapshotMeta{Kind: WarmQEMU, RelativePath: "resume"}
	if _, err = RecordWarmSnapshot(bundle, state); err == nil {
		t.Fatal("accepted missing tag")
	}
	cmd := exec.CommandContext(ctx, "qemu-system-aarch64", "-no-user-config", "-nodefaults", "-machine", "virt,accel=tcg", "-cpu", "cortex-a53", "-m", "64M", "-display", "none", "-nic", "none", "-S", "-monitor", "stdio", "-drive", "if=virtio,format=qcow2,file=disk.qcow2")
	cmd.Dir = bundle
	cmd.Stdin = strings.NewReader("savevm resume\nquit\n")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("QEMU: %s: %v", output, err)
	}
	if _, err = RecordWarmSnapshot(bundle, state); err != nil {
		t.Fatalf("savevm: %s: %v", output, err)
	}
	plan, err := ResolveBootPlan(bundle, true)
	must(t, err)
	if !plan.Warm {
		t.Fatal(plan)
	}
}

func TestVZProvisioning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in for VZ runner")
	}
	bin := t.TempDir()
	runner := filepath.Join(bin, "clivm-vz-runner")
	put(t, runner, `#!/bin/sh
set -eu
test "$1" = init-aux
test "$2" = --hw-model
test "$3" = bW9kZWw=
test "$4" = --aux
test "$6" = --machine-id
printf aux > "$5"
printf identity > "$7"
`)
	must(t, os.Chmod(runner, 0700))
	t.Setenv("PATH", bin)
	helper := filepath.Join(bin, "helper")
	put(t, helper, "guest helper")
	s := BuildSpec{Name: "mac", Target: protocol.TargetMacOS, OutputDir: t.TempDir(), HWModel: "bW9kZWw=", GuestHelperBin: helper, HelperVersion: "v1"}
	_, err := BuildTemplate(t.Context(), s)
	must(t, err)
	dir := filepath.Join(s.OutputDir, s.Name)
	m, err := VerifyTemplate(dir)
	must(t, err)
	if get(t, filepath.Join(dir, "HardwareModel.bin")) != "model" || m.Helpers["clivm-macos-helper"] != "v1" {
		t.Fatal(m)
	}
	s.Name = "bad"
	s.HWModel = "invalid!"
	if _, err = BuildTemplate(t.Context(), s); err == nil {
		t.Fatal("accepted malformed hardware model")
	}
	if _, err = os.Stat(filepath.Join(s.OutputDir, s.Name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("bad template published")
	}
}

func mediaHost(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", root)
	t.Setenv("CLIVM_HOST_CONFIG", filepath.Join(root, "host.json"))
	t.Setenv("PATH", root)
	return root
}

func TestInstallationMedia(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target protocol.TargetOS
		media  string
		files  []string
	}{
		{"win", protocol.TargetWindows, "install.iso", []string{"autounattend.xml", "provision.json", "setup.ps1"}},
		{"mac", protocol.TargetMacOS, "restore.ipsw", []string{"clivm.mobileconfig", "com.clivm.macos-helper.plist", "tcc.json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := mediaHost(t)
			path := "local media" + filepath.Ext(tc.media)
			put(t, path, "media")
			s := BuildSpec{Name: tc.name, Target: tc.target, OutputDir: root}
			if tc.target == protocol.TargetWindows {
				s.FromISO = path
			} else {
				s.FromIPSW = path
			}
			_, err := BuildTemplate(t.Context(), s)
			must(t, err)
			dir := filepath.Join(root, tc.name)
			m, err := VerifyTemplate(dir)
			must(t, err)
			if m.SourcePath != tc.media || "."+m.SourceKind != filepath.Ext(tc.media) || m.SourceSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte("media"))) ||
				m.InstallDisk == nil || !m.InstallDisk.Sparse || m.InstallDisk.SizeBytes != 64<<30 || !strings.Contains(m.FirstBoot, tc.media) || m.Preauthorized {
				t.Fatal(m)
			}
			if tc.target == protocol.TargetWindows && !strings.Contains(m.FirstBoot, "qemu-img create -f qcow2 disk.qcow2 64G") || tc.target == protocol.TargetMacOS && m.InstallDisk.AuxiliaryPath != "Aux.img" {
				t.Fatal(m)
			}
			for _, f := range tc.files {
				if get(t, filepath.Join(dir, "provisioning", f)) == "" {
					t.Fatal(f)
				}
			}
			m.SourceSHA256 = strings.Repeat("0", 64)
			if WriteManifest(dir, m) == nil {
				t.Fatal("inconsistent digest accepted")
			}
			put(t, filepath.Join(dir, tc.media), "other")
			if _, err = VerifyTemplate(dir); err == nil {
				t.Fatal("corrupt media accepted")
			}
		})
	}
}

func TestWindowsInstallDisk(t *testing.T) {
	root := mediaHost(t)
	put(t, "qemu-img", `#!/bin/sh
set -eu
[ "$1 $2 $3 $5" = "create -f qcow2 64G" ]
printf disk > "$4"
`)
	must(t, os.Chmod("qemu-img", 0700))
	s := BuildSpec{Name: "win", Target: protocol.TargetWindows, OutputDir: root, FromISO: "test.ISO"}
	put(t, s.FromISO, "media")
	_, err := BuildTemplate(t.Context(), s)
	must(t, err)
	dir := filepath.Join(root, s.Name)
	m, err := VerifyTemplate(dir)
	must(t, err)
	if get(t, filepath.Join(dir, "disk.qcow2")) != "disk" || strings.Contains(m.FirstBoot, "qemu-img create") {
		t.Fatal(m)
	}
	put(t, "qemu-img", "#!/bin/sh\nexit 1\n")
	s.Name = "failed"
	if _, err = BuildTemplate(t.Context(), s); err == nil {
		t.Fatal("ignored disk failure")
	}
	if _, err = os.Stat(filepath.Join(root, s.Name)); !os.IsNotExist(err) {
		t.Fatal("published failed build")
	}
}

func TestBadInstallationMedia(t *testing.T) {
	root := mediaHost(t)
	put(t, "empty.iso", "")
	put(t, "empty.ipsw", "")
	put(t, "real.iso", "media")
	put(t, "real.ipsw", "media")
	for _, s := range []BuildSpec{
		{Target: protocol.TargetWindows, FromISO: "empty.iso"},
		{Target: protocol.TargetMacOS, FromIPSW: "empty.ipsw"},
		{Target: protocol.TargetMacOS, FromIPSW: "missing.ipsw"},
		{Target: protocol.TargetWindows, FromISO: "missing.iso"},
		{Target: protocol.TargetWindows, FromISO: root},
		{Target: protocol.TargetWindows, FromISO: "real.ipsw"},
		{Target: protocol.TargetWindows, FromIPSW: "real.ipsw"},
		{Target: protocol.TargetMacOS, FromISO: "real.iso"},
		{Target: protocol.TargetAndroid, FromISO: "real.iso"},
		{Target: protocol.TargetWindows, FromISO: "real.iso", FromIPSW: "real.ipsw"},
		{Target: protocol.TargetMacOS, FromIPSW: "real.ipsw", SourceImage: "real.iso"},
	} {
		s.Name, s.OutputDir = "bad", root
		if _, err := BuildTemplate(t.Context(), s); err == nil {
			t.Errorf("accepted %+v", s)
		}
	}
}
