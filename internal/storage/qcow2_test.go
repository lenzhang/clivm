package storage

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestTierConfig(t *testing.T) {
	for _, key := range []string{"CLIVM_TEMPLATE_DIR", "CLIVM_EPHEMERAL_DIR", "CLIVM_ARCHIVE_DIR"} {
		t.Setenv(key, "")
	}
	if got := ResolveTierConfig(); got != (TierConfig{EphemeralRoot: filepath.Join(os.TempDir(), "clivm-ephemeral")}) {
		t.Fatal(got)
	}
	want := TierConfig{t.TempDir(), t.TempDir(), t.TempDir()}
	t.Setenv("CLIVM_TEMPLATE_DIR", want.TemplateRoot)
	t.Setenv("CLIVM_EPHEMERAL_DIR", want.EphemeralRoot)
	t.Setenv("CLIVM_ARCHIVE_DIR", want.ArchiveRoot)
	if got := ResolveTierConfig(); got != want {
		t.Fatal(got)
	}
	if SameFilesystem(want.TemplateRoot, filepath.Join(want.TemplateRoot, "missing")) {
		t.Fatal("unknown device treated as same filesystem")
	}
	if (runtime.GOOS == "darwin" || runtime.GOOS == "linux") && !SameFilesystem(want.TemplateRoot, want.EphemeralRoot) {
		t.Fatal("temporary directories on different devices")
	}
}

func TestDiskFormatAndOverlayErrors(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "base"), filepath.Join(dir, "overlay")
	bin := filepath.Join(dir, "missing")
	for _, tc := range []struct{ body, want string }{{"x", "raw"}, {"QFI\xfb", "qcow2"}, {"QFI!", "raw"}} {
		if err := os.WriteFile(src, []byte(tc.body), 0600); err != nil {
			t.Fatal(err)
		}
		if got, err := DetectDiskFormat(t.Context(), bin, src); err != nil || got != tc.want {
			t.Fatal(got, err)
		}
	}
	if _, err := CreateQCOW2Overlay(t.Context(), bin, src, "raw", src); !errors.Is(err, os.ErrExist) {
		t.Fatal("base not protected", err)
	}
	if _, err := CreateQCOW2Overlay(t.Context(), bin, src, "raw", dst); err == nil {
		t.Fatal("missing binary accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := CreateQCOW2Overlay(ctx, bin, src, "raw", dst); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatal("partial overlay left behind", err)
	}
}

func TestQCOW2Overlay(t *testing.T) {
	bin, err := exec.LookPath("qemu-img")
	if err != nil {
		t.Skip(err)
	}
	for _, format := range []string{"raw", "qcow2"} {
		t.Run(format, func(t *testing.T) {
			dir := t.TempDir()
			src, dst := filepath.Join(dir, "base, image"), filepath.Join(dir, "overlay")
			if out, err := exec.CommandContext(t.Context(), bin, "create", "-f", format, src, "64M").CombinedOutput(); err != nil {
				t.Fatal(err, string(out))
			}
			if err := os.Chmod(src, 0400); err != nil {
				t.Fatal(err)
			}
			r, err := CreateQCOW2Overlay(t.Context(), bin, src, "", dst)
			if err != nil || r.SourcePath != src || r.TargetPath != dst || r.Method != MethodQCOW2 {
				t.Fatal(r, err)
			}
			out, err := exec.CommandContext(t.Context(), bin, "info", "--output=json", dst).Output()
			if err != nil {
				t.Fatal(err)
			}
			var info struct {
				Format        string
				Size          int64  `json:"virtual-size"`
				Backing       string `json:"backing-filename"`
				BackingFormat string `json:"backing-filename-format"`
			}
			if err := json.Unmarshal(out, &info); err != nil || info.Format != "qcow2" || info.Size != 64<<20 || info.Backing != src || info.BackingFormat != format {
				t.Fatal(info, err)
			}
		})
	}
}
