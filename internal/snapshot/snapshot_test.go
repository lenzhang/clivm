package snapshot

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "clivm/internal/protocol"
	"clivm/internal/providers"
	"clivm/internal/storage"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestStore(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	t.Setenv("CLIVM_SNAPSHOT_DIR", root)
	s := NewStore(ResolveRoot())
	var released []string
	s.Release = map[string]func(string) error{"apple-simctl": func(id string) error { released = append(released, id); return nil }}
	for _, name := range []string{"", "import", ".", "..", "../oops", "/a", "-b", "a b", strings.Repeat("x", 65)} {
		if ValidateName(name) == nil {
			t.Errorf("accepted %q", name)
		}
	}
	info := p.SnapshotInfo{Name: "v1", Target: p.TargetIOS, Provider: "apple-simctl", Description: "installed"}
	failure := errors.New("save failed")
	_, err := s.Create(ctx, info, "", func(dir string) (providers.SnapshotArtifact, error) {
		if !strings.HasPrefix(filepath.Base(dir), ".tmp-") {
			t.Fatal(dir)
		}
		return providers.SnapshotArtifact{}, failure
	})
	if !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
	save := func(dir string) (providers.SnapshotArtifact, error) {
		must(t, os.Mkdir(filepath.Join(dir, "ios_data"), 0700))
		must(t, os.WriteFile(filepath.Join(dir, "ios_data", "state"), []byte("state"), 0600))
		must(t, os.WriteFile(filepath.Join(dir, "ios_snapshot.json"), []byte(`{"snapshot_udid":"private","app_id":"demo"}`), 0600))
		must(t, os.WriteFile(filepath.Join(dir, "state.vzvmsave"), []byte("ram"), 0600))
		return providers.SnapshotArtifact{Metadata: map[string]string{"snapshot_udid": "private"}}, nil
	}
	a, err := s.Create(ctx, info, "", save)
	must(t, err)
	if a.Version != 1 || len(a.Files) != 3 || a.SizeBytes <= 8 {
		t.Fatal(a)
	}
	st, err := os.Stat(filepath.Join(root, a.Name, manifest))
	must(t, err)
	if st.Mode().Perm() != 0600 {
		t.Fatal(st.Mode())
	}
	if _, err = s.Create(ctx, info, "", save); !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	b, err := s.Clone(ctx, a.Name, "copy", "")
	must(t, err)
	if b.ParentSnapshot != a.Name || b.Description != "installed" || b.Name != "copy" {
		t.Fatal(b)
	}
	list, err := s.List(p.TargetIOS)
	must(t, err)
	if len(list) != 2 || list[0].Name != "copy" {
		t.Fatal(list)
	}
	if list, err = s.List(p.TargetAndroid); err != nil || len(list) > 0 {
		t.Fatal(list, err)
	}
	must(t, s.Delete(a.Name))
	if len(released) != 0 {
		t.Fatal("deleted simulator shared by clone")
	}
	for _, name := range []string{"bundle", "b.tgz", "b.tar.gz"} {
		out := filepath.Join(t.TempDir(), name)
		resp, err := s.Export(ctx, "copy", out, false)
		must(t, err)
		if !resp.Snapshot.Portable || resp.Snapshot.Metadata["snapshot_udid"] != "" || len(resp.Snapshot.Files) != 2 || resp.Bytes <= 0 {
			t.Fatal(resp)
		}
		if _, err = s.Export(ctx, "copy", out, false); !errors.Is(err, ErrExists) {
			t.Fatal(err)
		}
		imported, err := s.Import(ctx, out, name)
		must(t, err)
		if imported.Name != name || imported.ParentSnapshot != "v1" {
			t.Fatal(imported)
		}
		_, dir, err := s.Resolve(name)
		must(t, err)
		data, err := os.ReadFile(filepath.Join(dir, "ios_snapshot.json"))
		must(t, err)
		if strings.Contains(string(data), "private") {
			t.Fatal(string(data))
		}
		if !archive(out) {
			path := filepath.Join(out, "ios_data", "state")
			must(t, os.WriteFile(path, []byte("other"), 0600))
			if _, err = s.Import(ctx, out, "bad"); !errors.Is(err, ErrInvalid) {
				t.Fatal(err)
			}
			must(t, os.Remove(path))
			must(t, os.Symlink(filepath.Join(dir, manifest), path))
			if _, err = s.Import(ctx, out, "link"); !errors.Is(err, ErrInvalid) {
				t.Fatal(err)
			}
		}
	}
	must(t, Verify(filepath.Join(root, "copy")))
	must(t, os.WriteFile(filepath.Join(root, "copy", "ios_data", "state"), []byte("other"), 0600))
	if _, _, err = s.Resolve("copy"); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, err = s.Export(ctx, "copy", filepath.Join(t.TempDir(), "bad"), false); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	must(t, s.Delete("copy"))
	if len(released) != 1 || released[0] != "private" {
		t.Fatal(released)
	}
}

func TestRejectUnsafeArchives(t *testing.T) {
	for _, h := range []tar.Header{
		{Name: "../escape"}, {Name: "/absolute"}, {Name: "a\\b"}, {Name: "link", Typeflag: tar.TypeSymlink, Linkname: ".."},
		{Name: "link", Typeflag: tar.TypeLink, Linkname: "../escape"}, {Name: "big", Size: maxBundle + 1},
	} {
		root := t.TempDir()
		path := filepath.Join(root, "unsafe.tar.gz")
		f, err := os.Create(path)
		must(t, err)
		gz := gzip.NewWriter(f)
		tw := tar.NewWriter(gz)
		must(t, tw.WriteHeader(&h))
		_ = tw.Close()
		must(t, gz.Close())
		must(t, f.Close())
		s := NewStore(filepath.Join(root, "store"))
		if _, err = s.Import(t.Context(), path, "bad"); !errors.Is(err, ErrInvalid) {
			t.Fatal(h, err)
		}
		entries, err := os.ReadDir(s.root)
		must(t, err)
		if len(entries) > 0 {
			t.Fatal(entries)
		}
		if _, err = os.Stat(filepath.Join(s.root, "escape")); !os.IsNotExist(err) {
			t.Fatal("path escape")
		}
	}
}

func TestQCOW2Chains(t *testing.T) {
	if _, err := exec.LookPath("qemu-img"); err != nil {
		t.Skip(err)
	}
	ctx := t.Context()
	template := t.TempDir()
	base := filepath.Join(template, "disk.raw")
	must(t, os.WriteFile(base, make([]byte, 1<<20), 0400))
	s := NewStore(filepath.Join(t.TempDir(), "store,with-comma"))
	create := func(name, backing string) p.SnapshotInfo {
		info, err := s.Create(ctx, p.SnapshotInfo{Name: name, Provider: "qemu-hvf-win", Target: p.TargetWindows}, template, func(dir string) (providers.SnapshotArtifact, error) {
			_, err := storage.CreateQCOW2Overlay(ctx, "", backing, "", filepath.Join(dir, "disk.qcow2"))
			return providers.SnapshotArtifact{}, err
		})
		must(t, err)
		return info
	}
	parent := create("parent", base)
	if parent.Files[0].BackingRel != "disk.raw" {
		t.Fatal(parent)
	}
	create("child", filepath.Join(s.root, "parent", "disk.qcow2"))
	if err := s.Delete("parent"); !errors.Is(err, ErrInUse) {
		t.Fatal(err)
	}
	for _, name := range []string{"parent", "child"} {
		out := filepath.Join(t.TempDir(), "flat")
		result, err := s.Export(ctx, name, out, name == "parent")
		must(t, err)
		if result.Snapshot.Files[0].BackingRel != "" {
			t.Fatal(result)
		}
		backing, err := storage.QCOW2Backing(filepath.Join(out, "disk.qcow2"))
		must(t, err)
		if backing != "" {
			t.Fatal(backing)
		}
		must(t, Verify(out))
		must(t, Verify(filepath.Join(s.root, name)))
	}
	must(t, s.Delete("child"))
	must(t, s.Delete("parent"))
}

func TestStoreStaysResponsiveDuringSave(t *testing.T) {
	s := NewStore(t.TempDir())
	ctx := context.Background()
	small := func(name string) error {
		_, err := s.Create(ctx, p.SnapshotInfo{Name: name, Target: p.TargetAndroid, Provider: "test"}, "", func(dir string) (providers.SnapshotArtifact, error) {
			return providers.SnapshotArtifact{}, os.WriteFile(filepath.Join(dir, "data"), []byte(name), 0600)
		})
		return err
	}
	must(t, small("other"))

	entered, release := make(chan struct{}), make(chan struct{})
	saved := make(chan error, 1)
	go func() {
		_, err := s.Create(ctx, p.SnapshotInfo{Name: "slow", Target: p.TargetAndroid, Provider: "test"}, "", func(dir string) (providers.SnapshotArtifact, error) {
			close(entered)
			<-release
			return providers.SnapshotArtifact{}, os.WriteFile(filepath.Join(dir, "data"), []byte("slow"), 0600)
		})
		saved <- err
	}()
	<-entered
	done := make(chan error, 1)
	go func() {
		if _, err := s.List(""); err != nil {
			done <- err
			return
		}
		if _, err := s.Inspect("other"); err != nil {
			done <- err
			return
		}
		// The reserved name rejects a second save without waiting for the first.
		_, err := s.Create(ctx, p.SnapshotInfo{Name: "slow", Target: p.TargetAndroid, Provider: "test"}, "", func(string) (providers.SnapshotArtifact, error) {
			t.Error("second save ran")
			return providers.SnapshotArtifact{}, nil
		})
		if !errors.Is(err, ErrExists) {
			done <- err
			return
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("store operations waited for the slow save")
	}
	list, err := s.List("")
	must(t, err)
	if len(list) != 1 || list[0].Name != "other" {
		t.Fatal(list)
	}
	close(release)
	must(t, <-saved)
	if _, err = s.Inspect("slow"); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteWaitsOutReadersAndRemovesHiddenDir(t *testing.T) {
	root := t.TempDir()
	s := NewStore(root)
	ctx := context.Background()
	must(t, func() error {
		_, err := s.Create(ctx, p.SnapshotInfo{Name: "pinned", Target: p.TargetAndroid, Provider: "test"}, "", func(dir string) (providers.SnapshotArtifact, error) {
			return providers.SnapshotArtifact{}, os.WriteFile(filepath.Join(dir, "data"), []byte("x"), 0600)
		})
		return err
	}())
	s.mu.Lock()
	s.pinLocked("pinned")
	s.mu.Unlock()
	if err := s.Delete("pinned"); !errors.Is(err, ErrInUse) {
		t.Fatal(err)
	}
	s.unpin("pinned")
	must(t, s.Delete("pinned"))
	entries, err := os.ReadDir(root)
	must(t, err)
	if len(entries) != 0 {
		t.Fatal(entries)
	}
}

func TestCreateRace(t *testing.T) {
	s := NewStore(t.TempDir())
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := s.Create(context.Background(), p.SnapshotInfo{Name: "same", Target: p.TargetAndroid, Provider: "test"}, "", func(dir string) (providers.SnapshotArtifact, error) {
				return providers.SnapshotArtifact{}, os.WriteFile(filepath.Join(dir, "data"), nil, 0600)
			})
			results <- err
		}()
	}
	a, b := <-results, <-results
	if a == nil {
		a, b = b, a
	}
	if !errors.Is(a, ErrExists) || b != nil {
		t.Fatal(a, b)
	}
}

// A virtual iPhone's snapshot is a machine of its own, which goes with the
// last snapshot that names it.
func TestVirtualPhone(t *testing.T) {
	ctx := t.Context()
	s := NewStore(t.TempDir())
	var released []string
	s.Release = map[string]func(string) error{
		"apple-simctl": func(id string) error { t.Error("asked for simulator", id); return nil },
		"vphone":       func(id string) error { released = append(released, id); return nil },
	}
	save := func(dir string) (providers.SnapshotArtifact, error) {
		must(t, os.WriteFile(filepath.Join(dir, "vphone_snapshot.json"), []byte(`{"machine":"clivm-snap-a"}`), 0600))
		return providers.SnapshotArtifact{Provider: "vphone", Target: p.TargetIOS, Metadata: map[string]string{"vphone_machine": "clivm-snap-a"}}, nil
	}
	_, err := s.Create(ctx, p.SnapshotInfo{Name: "one"}, "", save)
	must(t, err)
	_, err = s.Clone(ctx, "one", "two", "")
	must(t, err)
	if _, err = s.Export(ctx, "one", filepath.Join(t.TempDir(), "x.tgz"), false); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "IPA") {
		t.Error(err)
	}
	must(t, s.Delete("one"))
	if len(released) != 0 {
		t.Error("deleted a machine that a snapshot still names")
	}
	must(t, s.Delete("two"))
	if len(released) != 1 || released[0] != "clivm-snap-a" {
		t.Error(released)
	}
}
