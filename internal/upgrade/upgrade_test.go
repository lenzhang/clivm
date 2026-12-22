package upgrade

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"clivm/internal/client"
)

const archiveName = "clivm_darwin_arm64.tar.gz"

var binaries = []string{"clivm", "clivmd", "clivm-relay"}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func tarball(t *testing.T, names ...string) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for _, name := range names {
		if name == "link" {
			must(t, tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: "clivm"}))
			continue
		}
		body := "new " + strings.TrimPrefix(name, "./")
		must(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0755, Size: int64(len(body))}))
		_, err := io.WriteString(tw, body)
		must(t, err)
	}
	must(t, tw.Close())
	must(t, gz.Close())
	return b.Bytes()
}

func mockRelease(t *testing.T, archive string, data []byte, badHash bool) Options {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLIVM_SOCKET", filepath.Join(home, "missing.sock"))
	t.Setenv("CLIVM_DAEMON_REGISTRY_DIR", filepath.Join(home, "registry"))
	t.Setenv("CLIVM_REPO", "test/repo")
	t.Setenv("CLIVM_FORCE", "")
	sum := sha256.Sum256(data)
	if badHash {
		sum[0] ^= 1
	}
	const base = "/test/repo/releases/download/v0.4.0/"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Errorf("unexpected %s", r.Method)
		}
		switch r.URL.Path {
		case "/repos/test/repo/releases/latest":
			io.WriteString(w, `{"tag_name":"v0.4.0"}`)
		case base + "checksums.txt":
			fmt.Fprintf(w, "%064d  other.tar.gz\n%x  %s\n", 0, sum, archive)
		case base + archive:
			w.Write(data)
		default:
			t.Errorf("unexpected URL %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	o := DefaultOptions()
	o.APIBase, o.DownloadBase, o.HTTPClient = server.URL, server.URL, server.Client()
	o.CurrentVersion = "v0.3.0"
	o.GOOS, o.GOARCH = "darwin", "arm64"
	o.DestDir = filepath.Join(home, "bin")
	return o
}

func TestCheckOnly(t *testing.T) {
	o := mockRelease(t, archiveName, nil, false)
	o.CheckOnly = true
	for _, v := range []string{"v0.3.0", "v0.4.0", "v0.5.0"} {
		o.CurrentVersion = v
		r, err := Run(t.Context(), o)
		must(t, err)
		if r.TargetVersion != "v0.4.0" || r.UpgradeAvailable != (v == "v0.3.0") || r.Installed {
			t.Fatalf("%+v", r)
		}
		if _, err := os.Stat(o.DestDir); !os.IsNotExist(err) {
			t.Fatalf("check created destination: %v", err)
		}
	}
}

func TestReleaseRedirect(t *testing.T) {
	o := mockRelease(t, archiveName, nil, false)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/test/repo/releases/latest":
			http.Error(w, "limit", 403)
		case "/test/repo/releases/latest":
			http.Redirect(w, r, "/test/repo/releases/tag/v1.0.0", 302)
		default:
			t.Errorf("followed redirect to %s", r.URL)
		}
	}))
	defer srv.Close()
	o.CheckOnly = true
	o.APIBase, o.DownloadBase = srv.URL, srv.URL
	r, err := Run(t.Context(), o)
	must(t, err)
	if r.TargetVersion != "v1.0.0" || !r.UpgradeAvailable {
		t.Fatalf("%+v", r)
	}
}

func assertFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	must(t, err)
	if string(got) != want {
		t.Errorf("%s: got %q, want %q", path, got, want)
	}
}

func TestInstallAndRefresh(t *testing.T) {
	names := []string{"clivm", "clivmd", "clivm-relay", "clivm-macos-helper", "clivm-vz-runner", "clivm-macos-encoder", "clivm-vz.entitlements"}
	var entries []string
	for _, name := range names {
		entries = append(entries, "./"+name)
	}
	data := tarball(t, append(entries, "LICENSE", "SOURCE.txt", "SKILL.md", "skill-reference-setup.md")...)
	o := mockRelease(t, archiveName, data, false)
	must(t, os.Mkdir(o.DestDir, 0755))
	for _, name := range binaries {
		path := filepath.Join(o.DestDir, name)
		must(t, os.WriteFile(path, []byte("old"), 0755))
		// In-place writes would also overwrite this hard link.
		must(t, os.Link(path, filepath.Join(os.Getenv("HOME"), name)))
	}
	dirs := []string{".codex/skills/clivm", ".gemini/config/skills/clivm"}
	for _, dir := range dirs {
		path := filepath.Join(os.Getenv("HOME"), dir)
		must(t, os.MkdirAll(path, 0755))
		must(t, os.WriteFile(filepath.Join(path, "SKILL.md"), []byte("old"), 0644))
	}
	r, err := Run(t.Context(), o)
	must(t, err)
	if !r.Installed || len(r.Warnings) != 0 || !slices.Equal(r.RefreshedSkills, []string{"codex", "agy"}) {
		t.Fatalf("%+v", r)
	}
	for _, name := range binaries {
		assertFile(t, filepath.Join(os.Getenv("HOME"), name), "old")
	}
	for _, name := range names {
		path := filepath.Join(o.DestDir, name)
		assertFile(t, path, "new "+name)
		st, err := os.Stat(path)
		must(t, err)
		if (st.Mode()&0111 == 0) != (name == "clivm-vz.entitlements") {
			t.Errorf("mode %s: %v", name, st.Mode())
		}
	}
	got, err := os.ReadDir(o.DestDir)
	must(t, err)
	if len(got) != len(names) {
		t.Fatalf("unexpected files %v", got)
	}
	for _, dir := range dirs {
		path := filepath.Join(os.Getenv("HOME"), dir)
		assertFile(t, filepath.Join(path, "SKILL.md"), "new SKILL.md")
		assertFile(t, filepath.Join(path, "references/setup.md"), "new skill-reference-setup.md")
	}
	for _, dir := range []string{".claude", ".cursor", ".zcode"} {
		if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), dir)); !os.IsNotExist(err) {
			t.Errorf("unexpected %s", dir)
		}
	}
}

func TestRejectedReleasesPreserveInstall(t *testing.T) {
	for _, tc := range []struct{ name, extra, want string }{
		{"digest", "", "SHA-256 mismatch"},
		{"traversal", "../escape", "invalid"},
		{"nested", "sub/file", "invalid"},
		{"backslash", `sub\file`, "invalid"},
		{"duplicate", "./clivm", "duplicate"},
		{"symlink", "link", "non-regular"},
		{"missing", "", "missing required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			names := slices.Clone(binaries)
			if tc.extra != "" {
				names = append(names, tc.extra)
			}
			if tc.name == "missing" {
				names = names[:2]
			}
			o := mockRelease(t, archiveName, tarball(t, names...), tc.name == "digest")
			must(t, os.Mkdir(o.DestDir, 0755))
			for _, name := range binaries {
				must(t, os.WriteFile(filepath.Join(o.DestDir, name), []byte("old"), 0755))
			}
			r, err := Run(t.Context(), o)
			if err == nil || !strings.Contains(err.Error(), tc.want) || r.Installed {
				t.Fatalf("%+v %v", r, err)
			}
			for _, name := range binaries {
				assertFile(t, filepath.Join(o.DestDir, name), "old")
			}
			files, err := os.ReadDir(o.DestDir)
			must(t, err)
			if len(files) != 3 {
				t.Fatalf("extra files: %v", files)
			}
		})
	}
}

func TestWrapperAndReinstall(t *testing.T) {
	o := mockRelease(t, archiveName, tarball(t, binaries...), false)
	o.TargetVersion = "v0.4.0"
	must(t, os.Mkdir(o.DestDir, 0755))
	path := filepath.Join(o.DestDir, "clivm")
	const script = "#!/bin/bash\nexec /example"
	must(t, os.WriteFile(path, []byte(script), 0755))
	if _, err := Run(t.Context(), o); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("wrapper: %v", err)
	}
	assertFile(t, path, script)
	o.CurrentVersion = o.TargetVersion
	r, err := Run(t.Context(), o)
	must(t, err)
	if r.Installed {
		t.Fatal("reinstalled without force")
	}
	o.Force = true
	r, err = Run(t.Context(), o)
	must(t, err)
	if !r.Installed {
		t.Fatal("force did not reinstall")
	}
	assertFile(t, path, "new clivm")
}

func TestWindowsZip(t *testing.T) {
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for _, name := range binaries {
		f, err := z.Create(name + ".exe")
		must(t, err)
		_, err = io.WriteString(f, "new")
		must(t, err)
	}
	must(t, z.Close())
	o := mockRelease(t, "clivm_windows_arm64.zip", b.Bytes(), false)
	o.GOOS = "windows"
	_, err := Run(t.Context(), o)
	must(t, err)
	for _, name := range binaries {
		assertFile(t, filepath.Join(o.DestDir, name+".exe"), "new")
	}
}

func TestStopOnlyIdleDaemons(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, tc := range []struct {
		name, reply string
		pid         int
		stop, busy  bool
	}{
		{"idle", "[]", 12345, true, false},
		{"busy", "[{},{}]", 12345, false, true},
		{"self", "[]", os.Getpid(), false, false},
		{"unknown", "[]", 0, false, false},
		{"stale", "[]", 12345, false, false},
		{"error", "invalid", 12345, false, false},
		{"null", "null", 12345, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("unix", "test.sock")
			must(t, err)
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/sessions" {
					t.Errorf("unexpected request %s", r.URL)
				}
				io.WriteString(w, tc.reply)
			}))
			srv.Listener.Close()
			srv.Listener = ln
			srv.Start()
			defer srv.Close()
			var r Report
			var signaled int
			record := client.DaemonRecord{Socket: "test.sock", PID: tc.pid}
			if tc.name == "stale" {
				record.StartedAt = time.Unix(1, 0)
			}
			err = r.stopIdle(t.Context(), record, func(pid int) error { signaled = pid; return nil })
			if (err == nil) != (tc.stop || tc.busy) {
				t.Fatalf("unexpected daemon status: %v", err)
			}
			if (signaled != 0) != tc.stop || (len(r.RestartedDaemons) > 0) != tc.stop || (len(r.BusyDaemons) > 0) != tc.busy {
				t.Fatalf("signal=%d report=%+v err=%v", signaled, r, err)
			}
			if tc.busy && r.BusyDaemons[0] != (BusyDaemon{"test.sock", 2}) {
				t.Fatalf("%+v", r)
			}
		})
	}
}

func TestPreflightAllDestinations(t *testing.T) {
	o := mockRelease(t, archiveName, tarball(t, binaries...), false)
	must(t, os.MkdirAll(filepath.Join(o.DestDir, "clivm-relay"), 0755))
	path := filepath.Join(o.DestDir, "clivm")
	must(t, os.WriteFile(path, []byte("old"), 0755))
	if _, err := Run(t.Context(), o); err == nil {
		t.Fatal("accepted a directory in place of a binary")
	}
	assertFile(t, path, "old")
	if _, err := os.Stat(filepath.Join(o.DestDir, "clivmd")); !os.IsNotExist(err) {
		t.Fatalf("unexpected clivmd: %v", err)
	}
}
