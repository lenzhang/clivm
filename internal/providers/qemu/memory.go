package qemu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"clivm/internal/storage"
)

// MemoryDir is the directory in a snapshot that holds the memory and device
// state of the running guest. A start with it takes about a second instead of
// a boot. It is an extra for the machine that saved it: QEMU loads it only
// into the same machine, so the snapshot's manifest and exports leave it out,
// and without it the guest boots from the snapshot's disk.
const MemoryDir = "memory"

const (
	memoryState  = "state"
	memoryRecord = "memory.json"
)

type memoryInfo struct {
	Key string `json:"key"`
}

// MemoryKey identifies the machine that a memory state fits: QEMU's version,
// its arguments and the host. instance has the paths and addresses in args
// that differ between two starts of the same machine. files are read-only
// images that the running guest relies on.
func MemoryKey(ctx context.Context, bin string, args, instance, files []string) (string, error) {
	version, err := exec.CommandContext(ctx, bin, "--version").Output()
	if err != nil {
		return "", fmt.Errorf("QEMU version: %w", err)
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s", version, hostBuild())
	for _, arg := range args {
		for _, s := range instance {
			if s != "" {
				arg = strings.ReplaceAll(arg, s, "")
			}
		}
		fmt.Fprintf(h, "\x00%s", arg)
	}
	for _, file := range files {
		st, err := os.Stat(file)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "\x00%s %d %d", file, st.Size(), st.ModTime().UnixNano())
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// fileMigration has QEMU give each page a fixed place in the file, which
// several threads write and read at once.
func (c *QMPClient) fileMigration(ctx context.Context) error {
	on := func(name string) map[string]any { return map[string]any{"capability": name, "state": true} }
	if err := c.Execute(ctx, "migrate-set-capabilities", map[string]any{"capabilities": []any{on("mapped-ram"), on("multifd")}}, nil); err != nil {
		return err
	}
	// The default bandwidth is meant for a network: 128 MiB per second.
	return c.Execute(ctx, "migrate-set-parameters", map[string]any{"multifd-channels": 8, "max-bandwidth": int64(1) << 40}, nil)
}

// awaitMigration polls without ctx: an expired one closes the connection,
// which the caller still needs to resume the guest.
func (c *QMPClient) awaitMigration(ctx context.Context) error {
	for {
		var m struct {
			Status string `json:"status"`
			Error  string `json:"error-desc"`
		}
		step, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		err := c.Execute(step, "query-migrate", nil, &m)
		cancel()
		if err != nil {
			return err
		}
		switch m.Status {
		case "completed":
			return nil
		case "failed", "cancelled":
			return fmt.Errorf("QEMU memory state %s: %s", m.Status, m.Error)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// SaveMemory writes the state of a stopped guest to dir/MemoryDir. Afterwards
// QEMU has written all disk data too, and cont resumes the guest.
func (c *QMPClient) SaveMemory(ctx context.Context, dir, key string) (err error) {
	dir = filepath.Join(dir, MemoryDir)
	if err = os.Mkdir(dir, 0700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(dir)
		}
	}()
	state := filepath.Join(dir, memoryState)
	// QEMU creates files that others can read.
	f, err := os.OpenFile(state, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	f.Close()
	if err = c.fileMigration(ctx); err != nil {
		return err
	}
	if err = c.Execute(ctx, "migrate", map[string]any{"uri": "file:" + state}, nil); err != nil {
		return err
	}
	if err = c.awaitMigration(ctx); err != nil {
		if ctx.Err() != nil {
			stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if c.Execute(stop, "migrate_cancel", nil, nil) == nil {
				_ = c.awaitMigration(stop)
			}
		}
		return err
	}
	b, err := json.Marshal(memoryInfo{Key: key})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, memoryRecord), b, 0600)
}

// memoryTimeout bounds how long a snapshot holds the guest to save its memory.
const memoryTimeout = 2 * time.Minute

// TrySaveMemory is SaveMemory for a snapshot that is complete without it. If
// QEMU cannot save the memory, or the disk has too little space for all of
// it, the guest boots when it is restored. The result describes the state in
// the snapshot's metadata.
func (c *QMPClient) TrySaveMemory(ctx context.Context, dir string, memoryMiB int, key func() (string, error)) (map[string]string, error) {
	k, err := key()
	if err != nil {
		log.Printf("Saving a snapshot without the guest's memory: %v", err)
		return nil, ctx.Err()
	}
	if free, ok := storage.FreeBytes(dir); ok && free>>20 < uint64(memoryMiB)+spareMiB {
		log.Printf("Saving a snapshot without the guest's memory: %d MiB free, %d MiB needed", free>>20, memoryMiB+spareMiB)
		return nil, nil
	}
	step, cancel := context.WithTimeout(ctx, memoryTimeout)
	defer cancel()
	if err := c.SaveMemory(step, dir, k); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		log.Printf("Saving a snapshot without the guest's memory: %v", err)
		return nil, nil
	}
	return map[string]string{"memory": "saved"}, nil
}

// spareMiB stays free on the disk after a memory state is saved.
const spareMiB = 4096

// IncomingArgs makes QEMU wait for LoadMemory instead of booting.
var IncomingArgs = []string{"-incoming", "defer"}

// LoadMemory continues the guest whose state SaveMemory wrote to dir. QEMU
// must have been started with IncomingArgs and the disks saved with it.
func (c *QMPClient) LoadMemory(ctx context.Context, dir string) error {
	if err := c.fileMigration(ctx); err != nil {
		return err
	}
	if err := c.Execute(ctx, "migrate-incoming", map[string]any{"uri": "file:" + filepath.Join(dir, MemoryDir, memoryState)}, nil); err != nil {
		return err
	}
	if err := c.awaitMigration(ctx); err != nil {
		return err
	}
	return c.Cont(ctx)
}

// HasMemory reports whether the snapshot in dir has a state that fits key.
func HasMemory(dir, key string) bool {
	if dir == "" {
		return false
	}
	f, err := os.Open(filepath.Join(dir, MemoryDir, memoryRecord))
	if err != nil {
		return false
	}
	defer f.Close()
	var m memoryInfo
	b, err := io.ReadAll(io.LimitReader(f, 4096))
	return err == nil && json.Unmarshal(b, &m) == nil && m.Key == key && key != ""
}
