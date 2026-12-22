//go:build darwin

package harmony

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPrepareDevice(t *testing.T) {
	settleTime = time.Millisecond
	defer func() { settleTime = 20 * time.Second }()
	root := t.TempDir()
	write := func(path, text string, mode os.FileMode) string {
		path = filepath.Join(root, path)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0700), os.WriteFile(path, []byte(text), mode)); err != nil {
			t.Fatal(err)
		}
		return path
	}
	runs := filepath.Join(root, "runs")
	emulator := write("Emulator", `#!/bin/bash
echo "$*" >>'`+runs+`'
device="$4/$2"
grep -q isHotBoot=true "$device/config.ini" || exit 7
trap 'mkfile -n 100m "$device/ram.bin"; exit 0' INT
while :; do sleep 0.05; done
`, 0700)
	hdc := write("hdc", `#!/bin/sh
case "$*" in *date*) perl -MTime::HiRes=time -e 'printf "%d", time*1000';; *) echo true;; esac
`, 0700)
	write("deployed/Phone/config.ini", "name=Phone\nisHotBoot=false\nhw.ramSize=4096\n", 0600)
	write("deployed/Phone/ram.bin", "stale", 0600)
	var verified int
	fail := 0
	cfg := Config{Tools: Tools{Emulator: emulator, HDC: hdc}, Name: "Phone", MaxClockSkewMS: 600000,
		VerifyGuest: func(context.Context, HDC) (bool, bool, error) {
			if verified++; verified == fail {
				return false, false, errors.New("file transfer hangs")
			}
			return true, true, nil
		}}
	dst := filepath.Join(root, "prepared", "Phone")
	prepare := func() error {
		return PrepareDevice(t.Context(), cfg, filepath.Join(root, "deployed"), dst, func(string) {})
	}
	for range 2 { // the second replaces the first
		if err := prepare(); err != nil {
			t.Fatal(err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dst, deviceConfig)); err != nil || string(b) != "name=Phone\nisHotBoot=true\nhw.ramSize=4096\n" || !HasSavedMemory(dst) {
		t.Fatal(string(b), err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "deployed", "Phone", deviceConfig)); err != nil || !strings.Contains(string(b), "isHotBoot=false") {
		t.Fatal("changed the user's device", err)
	}
	b, _ := os.ReadFile(runs)
	if lines := strings.Split(strings.TrimSpace(string(b)), "\n"); len(lines) != 4 || !strings.Contains(lines[0], "-bootMode coldboot") || strings.Contains(lines[1], "coldboot") {
		t.Fatalf("%q", lines)
	}

	// A bad state must not replace a good one.
	if err := os.WriteFile(filepath.Join(dst, "good"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	fail = verified + 2
	if err := prepare(); err == nil || !strings.Contains(err.Error(), "file transfer hangs") {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dst, "good")); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(root, "prepared", ".prepare-*")); left != nil {
		t.Fatal("left", left)
	}
}
