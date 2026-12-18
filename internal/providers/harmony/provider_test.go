package harmony

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"clivm/internal/protocol"
	"clivm/internal/providers"
)

func TestTargets(t *testing.T) {
	for _, s := range []string{"127.0.0.1:1", "127.0.0.1:65535", "emulator-5554"} {
		if err := ValidateTarget(s); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []string{"", "ABC1234", "192.168.0.8:1234", "localhost:123", "127.0.0.1:65536", "127.0.0.1:0", "emulator-0002", "emulator-", "emulator-4\n", "127.0.0.1:2;ls", "emulator-+42", "-t"} {
		if err := ValidateTarget(s); err == nil {
			t.Errorf("accepted %q", s)
		}
		if _, err := (HDC{Path: "/usr/bin/true", Target: s}).Run(t.Context(), "shell", "date"); err == nil {
			t.Fatal("unsafe target reached command")
		}
	}
}

func TestInstanceClone(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin cp -c")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "base")
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "data"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	p := NewHarmonyProvider(Config{Tools: Tools{Emulator: "/usr/bin/true", HDC: "/usr/bin/true"}, Name: "Phone", Target: "127.0.0.1:7070"})
	h, err := p.Create(t.Context(), providers.InstanceSpec{InstanceID: "one", TemplateDir: src, WorkDir: dir, Recipe: protocol.EnvironmentRecipe{Target: protocol.TargetHarmonyOS}})
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(p.args(p.instances["one"]), " ")
	if !strings.Contains(args, "-noWindow") || !strings.Contains(args, "-instancePath "+h.Metadata["instancePath"]) || !strings.Contains(args, "-hdcport 7070") {
		t.Fatal(args)
	}
	if err = os.WriteFile(filepath.Join(h.Metadata["instancePath"], "data"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	saved := t.TempDir()
	if _, err = p.SaveSnapshot(t.Context(), "one", saved, providers.SnapshotSaveOptions{}); err != nil {
		t.Fatal(err)
	}
	if err = p.Destroy(t.Context(), "one"); err != nil {
		t.Fatal(err)
	}
	fork, err := p.Create(t.Context(), providers.InstanceSpec{InstanceID: "copy", CheckpointPath: saved, WorkDir: dir, Recipe: protocol.EnvironmentRecipe{Target: protocol.TargetHarmonyOS}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Destroy(t.Context(), "copy")
	state := filepath.Join(fork.Metadata["instancePath"], "data")
	if b, err := os.ReadFile(state); err != nil || string(b) != "private" {
		t.Fatal(string(b), err)
	}
	if err = os.WriteFile(state, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(saved, "instance", "data")); err != nil || string(b) != "private" {
		t.Fatal(string(b), err)
	}
	b, err := os.ReadFile(filepath.Join(src, "data"))
	if err != nil || string(b) != "original" {
		t.Fatal(string(b), err)
	}
}

func TestHDCAlwaysSelectsTarget(t *testing.T) {
	h := HDC{Path: "/bin/echo", Target: "127.0.0.1:9020"}
	b, err := h.Run(t.Context(), "shell", "uitest", "dumpLayout")
	if err != nil || string(b) != "-t 127.0.0.1:9020 shell uitest dumpLayout\n" {
		t.Fatalf("command %q, error %v", b, err)
	}
}

func TestHDCFailureOutput(t *testing.T) {
	h := HDC{Path: filepath.Join(t.TempDir(), "fake-hdc"), Target: "127.0.0.1:9020"}
	script := `#!/bin/sh
[ "$*" = "-t 127.0.0.1:9020 install -r old.hap" ] || exit 2
printf '[Fail] %0600d\n' 1
echo 'error: rejected code:9568289' >&2
exit "$FAKE_EXIT"
`
	if err := os.WriteFile(h.Path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"0", "1"} {
		t.Setenv("FAKE_EXIT", status)
		out, err := h.Run(t.Context(), "install", "-r", "old.hap")
		var failure *HDCError
		if !errors.As(err, &failure) || (failure.ExitError == nil) != (status == "0") {
			t.Fatal(err)
		}
		for _, part := range []string{"[Fail]", "error: rejected code:9568289"} {
			if !strings.Contains(string(out), part) || !strings.Contains(err.Error(), part) {
				t.Fatalf("missing %q in %q or %v", part, out, err)
			}
		}
	}
}
