package upgrade

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestShellInstaller(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("POSIX installer")
	}
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("requires curl")
	}
	script, err := filepath.Abs("../../site/install.sh")
	must(t, err)
	root := t.TempDir()
	t.Chdir(root)
	dest := filepath.Join(root, "bin")
	must(t, os.Mkdir(dest, 0755))
	t.Setenv("HOME", root)
	t.Setenv("TMPDIR", root)
	t.Setenv("CLIVM_REPO", "test/repo")
	t.Setenv("CLIVM_BIN_DIR", dest)
	t.Setenv("CLIVM_VERSION", "v0.3.0")
	t.Setenv("CLIVM_FORCE", "0")
	t.Setenv("REAL_CURL", curl)
	t.Setenv("PATH", root+":/usr/bin:/bin")
	// Forward only the requested release to loopback. Never clone a fallback.
	for name, body := range map[string]string{
		"curl": `set -eu
base="https://github.com/test/repo/releases/$EXPECTED"
case "$6" in
    "$base"/*) exec "$REAL_CURL" -q --noproxy '*' "$1" "$2" "$3" "$4" "$5" "$SERVER/${6##*/}" ;;
    *) exit 1 ;;
esac`,
		"pgrep": `[ "$*" = "-x clivmd" ]`,
		"git":   "exit 1",
	} {
		must(t, os.WriteFile(filepath.Join(root, name), []byte("#!/bin/sh\n"+body+"\n"), 0755))
	}
	data := tarball(t, binaries...)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/checksums.txt" {
			for _, osName := range []string{"darwin", "linux"} {
				for _, arch := range []string{"amd64", "arm64"} {
					fmt.Fprintf(w, "%x  clivm_%s_%s.tar.gz\n", sha256.Sum256(data), osName, arch)
				}
			}
			return
		}
		w.Write(data)
	}))
	defer srv.Close()
	t.Setenv("SERVER", srv.URL)
	path := filepath.Join(dest, "clivm")
	const wrapper = "#!/bin/bash\nexit 1\n"
	must(t, os.WriteFile(path, []byte(wrapper), 0755))
	out, err := exec.Command("sh", script).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "Refusing to overwrite") {
		t.Fatalf("failed guard: %s %v", out, err)
	}
	assertFile(t, path, wrapper)

	for _, tc := range []struct {
		want string
		args []string
	}{
		{"download/v0.4.0", []string{"--force", "--version", "v0.4.0"}},
		{"download/v0.3.0", nil},
		{"latest/download", []string{"--release"}},
	} {
		t.Setenv("EXPECTED", tc.want)
		if tc.want == "latest/download" {
			t.Setenv("CLIVM_VERSION", "")
		}
		out, err := exec.Command("sh", append([]string{script}, tc.args...)...).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "restart") || !strings.Contains(string(out), "clivm skill install --all") {
			t.Fatalf("install %s: %s %v", tc.want, out, err)
		}
		for _, name := range binaries {
			assertFile(t, filepath.Join(dest, name), "new "+name)
		}
	}
}
