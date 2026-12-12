package hotdeploy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func write(t *testing.T, name, body string) {
	t.Helper()
	check(t, os.MkdirAll(filepath.Dir(name), 0755))
	check(t, os.WriteFile(name, []byte(body), 0644))
}
func syncBundle(t *testing.T, src, dst string) SyncReport {
	t.Helper()
	report, err := SyncAppBundle(t.Context(), src, dst)
	check(t, err)
	hash, _, err := ComputeArtifactHash(dst)
	check(t, err)
	if hash != report.BuildHash {
		t.Fatal("destination hash differs", report)
	}
	return report
}

func TestSyncBundle(t *testing.T) {
	src, dst := filepath.Join(t.TempDir(), "Demo.app"), filepath.Join(t.TempDir(), "Demo.app")
	for i := 0; i < 19; i++ {
		write(t, filepath.Join(src, "Resources", fmt.Sprint(i)), "data")
	}
	bin := filepath.Join(src, "MacOS", "Demo")
	write(t, bin, "code")
	check(t, os.Chmod(bin, 0755))
	r := syncBundle(t, src, dst)
	if r.TotalFiles != 20 || r.UpdatedFiles != 20 || r.SkippedFiles != 0 || r.BytesTransferred != 80 || r.Unchanged {
		t.Fatal(r)
	}
	resource := filepath.Join(dst, "Resources", "1")
	before, err := os.Stat(resource)
	check(t, err)
	write(t, bin, "edit")
	second := syncBundle(t, src, dst)
	if second.UpdatedFiles != 1 || second.SkippedFiles != 19 || second.BytesTransferred != 4 || second.BuildHash == r.BuildHash {
		t.Fatal(second)
	}
	after, err := os.Stat(resource)
	check(t, err)
	if !os.SameFile(before, after) {
		t.Fatal("unchanged file replaced")
	}
	last := syncBundle(t, src, dst)
	if !last.Unchanged || last.UpdatedFiles != 0 || last.SkippedFiles != 20 || last.BytesTransferred != 0 {
		t.Fatal(last)
	}
	check(t, os.Chmod(bin, 0644))
	check(t, os.Remove(filepath.Join(src, "Resources", "1")))
	r = syncBundle(t, src, dst)
	if r.UpdatedFiles != 1 || r.DeletedFiles != 1 || r.SkippedFiles != 18 {
		t.Fatal(r)
	}
	if _, err = os.Stat(resource); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestTransitionsAndLinks(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	write(t, filepath.Join(src, "Versions", "A", "binary"), "app")
	check(t, os.Symlink("A", filepath.Join(src, "Versions", "Current")))
	check(t, os.Symlink("Versions/Current/binary", filepath.Join(src, "binary")))
	write(t, filepath.Join(dst, "Versions"), "old")
	write(t, filepath.Join(dst, "binary", "old"), "file")
	syncBundle(t, src, dst)
	if !syncBundle(t, src, dst).Unchanged {
		t.Fatal("framework links changed")
	}
}

func TestRejectEscapes(t *testing.T) {
	src, dst, outside := t.TempDir(), t.TempDir(), t.TempDir()
	sentinel := filepath.Join(outside, "data")
	write(t, sentinel, "safe")
	write(t, filepath.Join(src, "link", "data"), "new")
	check(t, os.Symlink(outside, filepath.Join(dst, "link")))
	for _, pair := range [][2]string{{src, dst}, {dst, src}, {src, src}, {src, filepath.Join(src, "nested")}, {filepath.Join(src, "link"), src}, {src, filepath.Join(dst, "link")}} {
		if _, err := SyncAppBundle(t.Context(), pair[0], pair[1]); err == nil {
			t.Fatal("accepted unsafe pair", pair)
		}
	}
	data, e := os.ReadFile(sentinel)
	check(t, e)
	if string(data) != "safe" {
		t.Fatal("external file touched")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := SyncAppBundle(ctx, src, dst); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestArtifactCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "demo.apk")
	write(t, path, "app")
	hash, size, err := ComputeArtifactHash(path)
	check(t, err)
	if size != 3 || hash != fmt.Sprintf("%x", sha256.Sum256([]byte("app"))) {
		t.Fatal(hash, size)
	}
	c := NewArtifactCache()
	if c.ShouldSkipInstall("s", "a", hash).Unchanged {
		t.Fatal("unrecorded")
	}
	c.RecordInstalled("s", "a", hash)
	if !c.ShouldSkipInstall("s", "a", hash).Unchanged || c.ShouldSkipInstall("s2", "a", hash).Unchanged || c.ShouldSkipInstall("s", "b", hash).Unchanged {
		t.Fatal("cache scope")
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Go(func() { c.RecordInstalled("s", "a", hash); c.ShouldSkipInstall("s", "a", hash); c.Invalidate("s", "a") })
	}
	wg.Wait()
	if c.ShouldSkipInstall("s", "a", hash).Unchanged {
		t.Fatal("stale cache")
	}
}
