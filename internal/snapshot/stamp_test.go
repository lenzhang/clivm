package snapshot

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	p "clivm/internal/protocol"
	"clivm/internal/providers"
)

func TestHashesFollowChanges(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("no change time on this system")
	}
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "staging", "disk")
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}
	var h hashes
	first, _, err := h.digest(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if len(h.byID) != 1 {
		t.Fatal("the digest was not remembered")
	}
	// A remembered digest is used while the file is unchanged.
	for id, known := range h.byID {
		known.sum = "remembered"
		h.byID[id] = known
	}
	if sum, n, err := h.digest(ctx, path); err != nil || sum != "remembered" || n != 3 {
		t.Fatal(sum, n, err)
	}
	// A write of the same size, with the modification time set back, still
	// changes the change time.
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if err = os.WriteFile(path, []byte("two"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(path, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	second, n, err := h.digest(ctx, path)
	if err != nil || second == "remembered" || second == first || n != 3 {
		t.Fatal(second, n, err)
	}
	want, _, _ := digest(ctx, path)
	if second != want {
		t.Fatal(second, want)
	}
	// A file in a staging directory renamed into place keeps its digest.
	moved := filepath.Join(t.TempDir(), "snapshot")
	if err = os.Rename(filepath.Dir(path), moved); err != nil {
		t.Fatal(err)
	}
	moved = filepath.Join(moved, "disk")
	for id, known := range h.byID {
		known.sum = "kept"
		h.byID[id] = known
	}
	if sum, _, _ := h.digest(ctx, moved); sum != "kept" {
		t.Fatal(sum)
	}
}

func TestResolveNoticesChangedFiles(t *testing.T) {
	s := NewStore(t.TempDir())
	ctx := context.Background()
	info := p.SnapshotInfo{Name: "checked", Target: p.TargetMacOS, Provider: "apple-vz"}
	if _, err := s.Create(ctx, info, "", func(dir string) (providers.SnapshotArtifact, error) {
		return providers.SnapshotArtifact{}, os.WriteFile(filepath.Join(dir, "disk"), []byte("saved"), 0600)
	}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, _, err := s.ResolveContext(ctx, "checked"); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(10 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(s.root, "checked", "disk"), []byte("SAVED"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ResolveContext(ctx, "checked"); err == nil {
		t.Fatal("a changed file passed the check")
	}
}
