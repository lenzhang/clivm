package snapshot

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "clivm/internal/protocol"
	"clivm/internal/providers"
	"clivm/internal/providers/qemu"
)

// The saved memory of a guest only fits this machine. It stays out of the
// manifest and of everything that leaves or enters the store.
func TestMemoryStaysLocal(t *testing.T) {
	ctx := t.Context()
	s := NewStore(t.TempDir())
	info, err := s.Create(ctx, p.SnapshotInfo{Name: "warm", Provider: "qemu-hvf-win", Target: p.TargetWindows}, "", func(dir string) (providers.SnapshotArtifact, error) {
		must(t, os.Mkdir(filepath.Join(dir, qemu.MemoryDir), 0700))
		must(t, os.WriteFile(filepath.Join(dir, qemu.MemoryDir, "state"), []byte("secret"), 0600))
		must(t, os.WriteFile(filepath.Join(dir, qemu.MemoryDir, "disk.img"), make([]byte, 1<<20), 0600))
		return providers.SnapshotArtifact{Metadata: map[string]string{"memory": "saved"}}, os.WriteFile(filepath.Join(dir, "disk"), []byte("disk"), 0600)
	})
	must(t, err)
	if len(info.Files) != 1 || info.Files[0].Path != "disk" || info.SizeBytes != 4 || info.Metadata["memory"] != "saved" {
		t.Fatal(info)
	}
	state := func(dir string) bool {
		_, err := os.Stat(filepath.Join(dir, qemu.MemoryDir))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return err == nil
	}
	copied, err := s.Clone(ctx, "warm", "copy", "")
	must(t, err)
	// Its size is reported without the phone's disk, and only outside the manifest.
	small := func(n int64) bool { return n > 0 && n < 1<<20 }
	listed, err := s.List("")
	must(t, err)
	inspected, err := s.Inspect("warm")
	must(t, err)
	if len(listed) != 2 || !small(info.MemoryBytes) || !small(copied.MemoryBytes) || !small(listed[0].MemoryBytes) || !small(inspected.MemoryBytes) {
		t.Fatal(info.MemoryBytes, copied.MemoryBytes, listed, inspected.MemoryBytes)
	}
	if b, err := os.ReadFile(filepath.Join(s.root, "copy", manifest)); err != nil || strings.Contains(string(b), "memory_bytes") {
		t.Fatal(string(b), err)
	}
	if !state(filepath.Join(s.root, "copy")) {
		t.Fatal("a clone in the same store lost the memory")
	}
	out := filepath.Join(t.TempDir(), "out")
	r, err := s.Export(ctx, "warm", out, false)
	must(t, err)
	if state(out) || r.Snapshot.Metadata["memory"] != "" || r.Snapshot.MemoryBytes != 0 {
		t.Fatal(r)
	}
	bundle := out + ".tar.gz"
	_, err = s.Export(ctx, "warm", bundle, false)
	must(t, err)
	f, err := os.Open(bundle)
	must(t, err)
	defer f.Close()
	z, err := gzip.NewReader(f)
	must(t, err)
	for tr := tar.NewReader(z); ; {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		must(t, err)
		if strings.Contains(h.Name, qemu.MemoryDir) {
			t.Fatal(h.Name)
		}
	}
	// A directory from elsewhere may bring one along.
	must(t, os.Mkdir(filepath.Join(out, qemu.MemoryDir), 0700))
	must(t, os.WriteFile(filepath.Join(out, qemu.MemoryDir, "state"), []byte("foreign"), 0600))
	_, err = s.Import(ctx, out, "imported")
	must(t, err)
	if state(filepath.Join(s.root, "imported")) {
		t.Fatal("imported a memory state")
	}
}

func TestFitsTemplate(t *testing.T) {
	if _, err := exec.LookPath("qemu-img"); err != nil {
		t.Skip(err)
	}
	template := t.TempDir()
	base := filepath.Join(template, "disk.raw")
	must(t, os.WriteFile(base, make([]byte, 1<<20), 0600))
	s := NewStore(t.TempDir())
	create := func(name string, disks bool) p.SnapshotInfo {
		info, err := s.Create(t.Context(), p.SnapshotInfo{Name: name, Provider: "qemu-hvf-win", Target: p.TargetWindows}, template, func(dir string) (providers.SnapshotArtifact, error) {
			if !disks {
				return providers.SnapshotArtifact{}, os.WriteFile(filepath.Join(dir, "disk"), nil, 0600)
			}
			return providers.SnapshotArtifact{}, exec.Command("qemu-img", "create", "-q", "-f", "qcow2", "-F", "raw", "-b", base, filepath.Join(dir, "disk.qcow2")).Run()
		})
		must(t, err)
		return info
	}
	if FitsTemplate(create("independent", false), template) {
		t.Fatal("nothing ties it to the template")
	}
	info := create("overlay", true)
	if !FitsTemplate(info, template) || FitsTemplate(info, t.TempDir()) || FitsTemplate(info, "") {
		t.Fatal(info)
	}
	must(t, os.Chtimes(base, time.Time{}, time.Now().Add(time.Hour)))
	if FitsTemplate(info, template) {
		t.Fatal("the template has changed")
	}
}

// The disk's part of an Android snapshot is in the AVD, so an archive would
// hold a guest's memory and be of no use elsewhere.
func TestExportAndroid(t *testing.T) {
	s := NewStore(t.TempDir())
	if _, err := s.Create(t.Context(), p.SnapshotInfo{Name: "avd", Target: p.TargetAndroid, Provider: "android-avd"}, "", func(dir string) (providers.SnapshotArtifact, error) {
		return providers.SnapshotArtifact{}, os.WriteFile(filepath.Join(dir, "ram.bin"), []byte("secret"), 0600)
	}); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "avd.tar.gz")
	if _, err := s.Export(t.Context(), "avd", out, false); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
