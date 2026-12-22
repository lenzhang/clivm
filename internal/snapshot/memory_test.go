package snapshot

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	_, err = s.Clone(ctx, "warm", "copy", "")
	must(t, err)
	if !state(filepath.Join(s.root, "copy")) {
		t.Fatal("a clone in the same store lost the memory")
	}
	out := filepath.Join(t.TempDir(), "out")
	r, err := s.Export(ctx, "warm", out, false)
	must(t, err)
	if state(out) || r.Snapshot.Metadata["memory"] != "" {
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
