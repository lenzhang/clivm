package evidence

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"clivm/internal/protocol"
)

func TestStore(t *testing.T) {
	root := t.TempDir()
	s, err := New(root, 64)
	if err != nil {
		t.Fatal(err)
	}
	id := protocol.IdentityTuple{SessionID: "s1", Epoch: 5, ActionID: "a1"}
	m, err := s.Put(id, []byte("Bearer abc.xyz token=secret&password='test me'"))
	if err != nil || m.Identity != id || m.Truncated {
		t.Fatal(m, err)
	}
	file := filepath.Join(root, m.Ref)
	b, err := os.ReadFile(file)
	if err != nil || string(b) != "Bearer *** token=***&password='***'" {
		t.Fatal(string(b), err)
	}
	if got := string(Redact([]byte(`{"token":"s\"tr","PASSWORD":"test"}`))); got != `{"token":"***","PASSWORD":"***"}` {
		t.Fatal(got)
	}
	for path, mode := range map[string]os.FileMode{file: 0600, filepath.Dir(file): 0700} {
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != mode {
			t.Fatal(st, err)
		}
	}
	s, err = New(root, 64)
	if err != nil {
		t.Fatal(err)
	}
	next, err := s.Put(id, []byte(strings.Repeat("x", 100)))
	if err != nil || !next.Truncated || next.StoredBytes+m.StoredBytes != 64 {
		t.Fatal(next, err)
	}
	if overflow, err := s.Put(id, b); err != nil || !overflow.Truncated || overflow.Ref != "" {
		t.Fatal(overflow, err)
	}
	id.SessionID = "s2"
	other, err := s.Put(id, b)
	if err != nil || other.Truncated {
		t.Fatal(other, err)
	}
	if err := s.Cleanup("s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, other.Ref)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "s2"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{".", "..", "../s2", "link", "/"} {
		id.SessionID = bad
		if _, err := s.Put(id, b); err == nil {
			t.Fatal(bad)
		}
	}
	if s.Cleanup("..") == nil {
		t.Fatal("unsafe cleanup")
	}
}

func TestConcurrentQuota(t *testing.T) {
	root := t.TempDir()
	s, err := New(root, 33)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			if _, err := s.Put(protocol.IdentityTuple{SessionID: "a"}, []byte("hello")); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	files, err := os.ReadDir(filepath.Join(root, "a"))
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, f := range files {
		st, err := f.Info()
		if err != nil {
			t.Fatal(err)
		}
		total += st.Size()
	}
	if total != 33 {
		t.Fatal(total)
	}
}

func TestStack(t *testing.T) {
	raw := "header\nThread 0:\n0 wrong 0x123\nThread 1 Crashed:\n0   App   0x100001234 0x100000000 + 4660\n1 lib 0x1234 foo\n\nThread 2:\n0 other"
	f := parseFrames(raw)
	if len(f) != 2 || f[0].address != "0x100001234" || f[0].load != "0x100000000" || f[0].module != "App" {
		t.Fatal(f)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, c := range []context.Context{ctx, t.Context()} {
		ch := Symbolicate(c, raw, filepath.Join(t.TempDir(), "missing.dSYM"))
		if (<-ch).Stack != Pending {
			t.Fatal("missing pending")
		}
		select {
		case r := <-ch:
			if r.Stack != Unsymbolicated || len(r.TopFrames) != 2 || r.TopFrames[1] != "1 lib 0x1234 foo" {
				t.Fatal(r)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("blocked")
		}
	}
	if f := parseFrames("java.lang.Exception\n at foo.Bar.main(App.kt:2)"); len(f) != 1 || !strings.HasPrefix(f[0].text, "at ") {
		t.Fatal(f)
	}
}

func TestArchivePack(t *testing.T) {
	root := t.TempDir()
	archive := filepath.Join(t.TempDir(), "archive")
	t.Setenv("CLIVM_ARCHIVE_DIR", archive)
	s, err := New(root, 0)
	if err != nil {
		t.Fatal(err)
	}
	id := protocol.IdentityTuple{SessionID: "session"}
	m, err := s.Put(id, []byte("evidence"))
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(root, id.SessionID)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.ArchivePack(ctx, src); err != context.Canceled {
		t.Fatal(err)
	}
	if err := s.ArchivePack(t.Context(), src); err != nil {
		t.Fatal(err)
	}
	if err := s.ArchivePack(t.Context(), src); !os.IsExist(err) {
		t.Fatalf("overwrote archive: %v", err)
	}
	for _, dir := range []string{root, archive} {
		data, err := os.ReadFile(filepath.Join(dir, m.Ref))
		if err != nil || string(data) != "evidence" {
			t.Fatal(string(data), err)
		}
	}
	if err := s.Cleanup(id.SessionID); err != nil {
		t.Fatal(err)
	}
	if err := s.ArchivePack(t.Context(), filepath.Join(root, "missing")); err == nil {
		t.Fatal("archived missing pack")
	}
	entries, err := os.ReadDir(archive)
	if err != nil || len(entries) != 1 || entries[0].Name() != id.SessionID {
		t.Fatal(entries, err)
	}
	s.ArchiveDir = ""
	if err := s.ArchivePack(t.Context(), src); err != nil {
		t.Fatal(err)
	}
}
