package qemu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"clivm/internal/providers"
	"clivm/internal/storage"
)

const (
	disk     = "disk.qcow2"
	nvram    = "uefi_nvram.fd"
	tpm      = "swtpm_state"
	manifest = "manifest.json"
)

// Only sealed, offline checkpoints are reusable. QEMU's internal savevm
// cannot independently roll back a writable pflash and an external TPM.
type CheckpointManifest struct {
	Version    int               `json:"version"`
	Disk       string            `json:"disk"`
	UEFINVRAM  string            `json:"uefi_nvram"`
	SWTPMState map[string]string `json:"swtpm_state"`
}

func digest(path string) (string, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() || st.Size() == 0 {
		return "", fmt.Errorf("invalid image %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func describe(dir string) (CheckpointManifest, error) {
	m := CheckpointManifest{Version: 1, SWTPMState: map[string]string{}}
	var err error
	if m.Disk, err = digest(filepath.Join(dir, disk)); err != nil {
		return m, err
	}
	if m.UEFINVRAM, err = digest(filepath.Join(dir, nvram)); err != nil {
		return m, err
	}
	err = walkTPM(dir, func(rel string) error {
		hash, err := digest(filepath.Join(dir, tpm, rel))
		m.SWTPMState[rel] = hash
		return err
	})
	if err == nil && len(m.SWTPMState) == 0 {
		err = errors.New("empty swtpm state")
	}
	return m, err
}

func walkTPM(dir string, visit func(string) error) error {
	root := filepath.Join(dir, tpm)
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() || path == root {
			return errors.New("invalid swtpm state entry")
		}
		if d.Name() == ".lock" {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		return visit(rel)
	})
}

func VerifyCheckpoint(dir string) error {
	b, err := os.ReadFile(filepath.Join(dir, manifest))
	if err != nil {
		return err
	}
	var expected CheckpointManifest
	if err = json.Unmarshal(b, &expected); err != nil {
		return err
	}
	actual, err := describe(dir)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(expected, actual) {
		return errors.New("checkpoint manifest mismatch")
	}
	return nil
}

func copyFile(src, dst string) error {
	st, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("expected regular file: %s", src)
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

// The v1 manifest requires both NVRAM and TPM state.
func (p *WindowsHVFProvider) platformCheckpoint() bool {
	return p.cfg.KernelPath == "" && !p.cfg.DisableTPM
}

func (p *WindowsHVFProvider) copyPlatform(src, dst string) error {
	if p.cfg.KernelPath == "" {
		if err := copyFile(filepath.Join(src, nvram), filepath.Join(dst, nvram)); err != nil {
			return err
		}
	}
	// The record tells which display driver the guest has.
	if err := copyFile(filepath.Join(src, PreparedFile), filepath.Join(dst, PreparedFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if p.cfg.DisableTPM {
		return nil
	}
	if err := os.Mkdir(filepath.Join(dst, tpm), 0700); err != nil {
		return err
	}
	return walkTPM(src, func(rel string) error {
		name := filepath.Join(dst, tpm, rel)
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return err
		}
		return copyFile(filepath.Join(src, tpm, rel), name)
	})
}

// Checkpoint shuts down the guest before publishing an independent disk,
// NVRAM and TPM bundle. Restart explicitly with Start.
func (p *WindowsHVFProvider) Checkpoint(ctx context.Context, id, dst string) error {
	if !p.platformCheckpoint() {
		return errors.ErrUnsupported
	}
	return p.withInstance(id, func(i *instance) error {
		if _, err := os.Lstat(dst); !os.IsNotExist(err) {
			return errors.New("checkpoint destination must be new")
		}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		if err := i.powerOff(ctx); err != nil {
			return err
		}
		tmp, err := os.MkdirTemp(filepath.Dir(dst), ".checkpoint-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		if err = p.copyPlatform(i.dir, tmp); err != nil {
			return err
		}
		input := "driver=qcow2,file.filename=" + escapeOption(filepath.Join(i.dir, disk)) + ",backing.read-only=on,backing.file.locking=off"
		if err = p.image(ctx, "convert", "--image-opts", "-O", "qcow2", input, filepath.Join(tmp, disk)); err != nil {
			return err
		}
		m, err := describe(tmp)
		if err != nil {
			return err
		}
		b, err := json.MarshalIndent(m, "", "  ")
		if err != nil {
			return err
		}
		if err = os.WriteFile(filepath.Join(tmp, manifest), b, 0600); err != nil {
			return err
		}
		return os.Rename(tmp, dst)
	})
}

// powerOff presses the ACPI power button and waits for QEMU and swtpm to
// exit, so the disk, NVRAM and TPM state are complete.
func (i *instance) powerOff(ctx context.Context) error {
	if i.vm == nil {
		return nil
	}
	if err := i.command(ctx, func(c *QMPClient) error { return c.Execute(ctx, "system_powerdown", nil, nil) }); err != nil {
		return err
	}
	select {
	case <-i.vm.done:
	case <-ctx.Done():
		return fmt.Errorf("guest did not shut down: %w", ctx.Err())
	}
	if i.vm.err != nil {
		return i.vm.err
	}
	// --terminate makes swtpm exit on QEMU disconnect. Wait for
	// its final state write instead of interrupting it.
	if i.chip != nil {
		select {
		case <-i.chip.done:
			if i.chip.err != nil {
				return i.chip.err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	i.stop()
	return nil
}

// WriteCheckpointManifest seals the platform files after a disk conversion.
func WriteCheckpointManifest(dir string) error {
	m, err := describe(dir)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, manifest), b, 0600)
}

func (p *WindowsHVFProvider) SaveSnapshot(ctx context.Context, id, dir string, opts providers.SnapshotSaveOptions) (providers.SnapshotArtifact, error) {
	var metadata map[string]string
	err := p.withInstance(id, func(i *instance) error {
		capture := func() error {
			if err := p.copyPlatform(i.dir, dir); err != nil {
				return err
			}
			return storage.CloneSnapshotDisk(ctx, storage.NewDriver(), p.cfg.QEMUImg, filepath.Join(i.dir, disk), filepath.Join(dir, disk))
		}
		if i.vm == nil {
			return capture()
		}
		return i.command(ctx, func(c *QMPClient) (err error) {
			status, err := c.QueryStatus(ctx)
			if err != nil {
				return err
			}
			if status.Running {
				if err = c.Stop(ctx); err != nil {
					return err
				}
				defer func() {
					resume, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					err = errors.Join(err, c.Cont(resume))
				}()
			}
			if !opts.DiskOnly {
				metadata, err = c.TrySaveMemory(ctx, dir, p.cfg.MemoryMiB, func() (string, error) {
					return p.memoryKey(ctx, i, DisplayOption(ctx, p.cfg.QEMU))
				})
				if err != nil {
					return err
				}
			}
			return capture()
		})
	})
	if err == nil && p.platformCheckpoint() {
		err = WriteCheckpointManifest(dir)
	}
	return providers.SnapshotArtifact{Provider: p.Name(), Target: p.cfg.Target, Portable: true, Metadata: metadata}, err
}
