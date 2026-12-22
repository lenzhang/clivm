package harmony

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"clivm/internal/providers"
)

// A guest continues from the memory in its snapshot. If that fails, or the
// memory belongs to another machine, the guest boots from fresh overlays.
func TestOpenHarmonyMemorySnapshot(t *testing.T) {
	cfg, s := ohosFixture(t, "Image")
	// The script stands in for qemu-img, which has no real images here.
	img, err := filepath.Abs(filepath.Join(filepath.Dir(cfg.HDCPath), "qemu-img"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(img, []byte(`#!/bin/sh
[ "$1" = create ] || exit 1
for out; do :; done
[ -e "$out" ] && [ "$(cat "$out")" != "" ] && exit 1
echo fresh > "$out"
`), 0700); err != nil {
		t.Fatal(err)
	}
	p := NewOpenHarmonyQEMUProvider(cfg)
	ctx := t.Context()
	start := func(id, checkpoint string) *providers.InstanceHandle {
		t.Helper()
		s := s
		s.InstanceID, s.CheckpointPath = id, ""
		h, err := p.Create(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		// Creating overlays over real snapshot disks is tested in storage.
		p.instances[id].memory = checkpoint
		os.Remove(os.Getenv("OHOS_READY"))
		if err := p.Start(ctx, id); err != nil {
			t.Fatal(err)
		}
		return h
	}
	monitor := func() []string {
		t.Helper()
		b, err := os.ReadFile(os.Getenv("OHOS_QMP_LOG"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Fields(string(b))
	}
	args := func(h *providers.InstanceHandle) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(h.WorkDir, "args"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	h := start("one", "")
	if strings.Contains(args(h), "-incoming") {
		t.Fatal(args(h))
	}
	// Only the memory: the fake disks are no qcow2 images.
	snap := t.TempDir()
	i := p.instances["one"]
	i.mu.Lock()
	metadata, err := p.saveMemory(ctx, i, snap)
	i.mu.Unlock()
	if err != nil || metadata["memory"] != "saved" {
		t.Fatal(metadata, err)
	}
	if err := p.Destroy(ctx, "one"); err != nil {
		t.Fatal(err)
	}

	h = start("two", snap)
	if log := monitor(); !strings.Contains(args(h), "-incoming defer") || !slices.Contains(log, "migrate-incoming") || !slices.Contains(log, "cont") {
		t.Fatal(args(h), log)
	}
	if err := p.Destroy(ctx, "two"); err != nil {
		t.Fatal(err)
	}

	// Another machine cannot load it.
	p.cfg.MemoryMiB *= 2
	h = start("three", snap)
	if strings.Contains(args(h), "-incoming") {
		t.Fatal(args(h))
	}
	if err := p.Destroy(ctx, "three"); err != nil {
		t.Fatal(err)
	}
	p.cfg.MemoryMiB /= 2

	// The guest wrote to its disks before it failed to continue.
	qemuBin := filepath.Join(filepath.Dir(cfg.HDCPath), "qemu-system-aarch64")
	script, err := os.ReadFile(qemuBin)
	if err != nil {
		t.Fatal(err)
	}
	failing := strings.Replace(string(script), "echo \"$@\" > args\n", "echo \"$@\" > args\ncase \"$*\" in *-incoming*) echo dirty > userdata.qcow2; exit 1 ;; esac\n", 1)
	if err := os.WriteFile(qemuBin, []byte(failing), 0700); err != nil {
		t.Fatal(err)
	}
	h = start("four", snap)
	defer p.Destroy(ctx, "four")
	disk, err := os.ReadFile(filepath.Join(h.WorkDir, "userdata.qcow2"))
	if err != nil || string(disk) != "fresh\n" || strings.Contains(args(h), "-incoming") {
		t.Fatalf("%q %v %s", disk, err, args(h))
	}
}
