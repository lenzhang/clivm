package upgrade

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestSourceInstaller(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("POSIX installer")
	}
	root := t.TempDir()
	t.Chdir("../..")
	if _, err := os.Stat("cmd/clivm/main.go"); err != nil {
		t.Fatal(err)
	}
	// Build offline from the host's caches. HOME below hides the default
	// module cache.
	for _, name := range []string{"GOCACHE", "GOMODCACHE"} {
		dir, err := exec.Command("go", "env", name).Output()
		must(t, err)
		t.Setenv(name, strings.TrimSpace(string(dir)))
	}
	t.Setenv("GOPROXY", "off")
	t.Setenv("HOME", root)
	t.Setenv("TMPDIR", root)
	t.Setenv("CLIVM_SOCKET", filepath.Join(root, "missing.sock"))
	t.Setenv("CLIVM_BIN_DIR", root)
	t.Setenv("CLIVM_VERSION", "")
	t.Setenv("CLIVM_FORCE", "0")
	ver, err := exec.Command("git", "describe", "--tags", "--always").Output()
	if err != nil {
		t.Skip("no git checkout")
	}
	commit, err := exec.Command("git", "rev-parse", "--verify", "HEAD").Output()
	must(t, err)
	if out, err := exec.Command("sh", "site/install.sh").CombinedOutput(); err != nil {
		t.Fatalf("source install: %s %v", out, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, filepath.Join(root, "clivm"), "version", "--json").Output()
	must(t, err)
	var info map[string]string
	must(t, json.Unmarshal(out, &info))
	if info["cli_version"] != strings.TrimSpace(string(ver)) || info["commit"] != strings.TrimSpace(string(commit)) {
		t.Fatalf("unexpected CLI metadata: %s", out)
	}
	out, err = exec.CommandContext(ctx, filepath.Join(root, "clivmd"), "--version").Output()
	must(t, err)
	if !strings.Contains(string(out), "clivmd version "+info["cli_version"]) || !strings.Contains(string(out), info["commit"]) {
		t.Fatalf("unexpected daemon metadata: %s", out)
	}
}
