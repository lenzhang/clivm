//go:build unix

package client

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	p "clivm/internal/protocol"
)

func TestAutoStart(t *testing.T) {
	dir := t.TempDir()
	// Use a relative socket so even a long temporary directory fits sockaddr_un.
	t.Setenv(p.EnvSocketPath, "test.sock")
	t.Setenv("CLIVM_AUTOSTART", "")
	t.Setenv("CLIVM_NO_AUTOSTART", "")
	if out, err := exec.Command("go", "build", "-o", filepath.Join(dir, "clivmd"), "./testdata/daemon.go").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	t.Chdir(dir)
	t.Setenv("HOME", dir)
	if !mayStart(filepath.Join(dir, ".clivm", "clivmd.sock")) || mayStart("test.sock") {
		t.Fatal("unexpected autostart defaults")
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := New().Health(t.Context()); err == nil {
		t.Fatal("started on custom socket")
	}
	t.Setenv("CLIVM_AUTOSTART", "1")
	t.Setenv("CLIVM_NO_AUTOSTART", "1")
	if _, err := New().Health(t.Context()); err == nil {
		t.Fatal("ignored opt-out")
	}
	t.Setenv("CLIVM_NO_AUTOSTART", "")
	got, err := New().Up(t.Context(), p.UpRequest{})
	if err != nil || got.Provider != "mock" {
		t.Fatal(got, err)
	}
	if data, err := os.ReadFile("clivmd.log"); err != nil || string(data) != "started\n" {
		t.Fatal(string(data), err)
	}
}
