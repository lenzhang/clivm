// Package unixnu runs standard ARM64 UniXNU guests on QEMU or crosvm.
package unixnu

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"clivm/internal/providers"
	"clivm/internal/storage"
)

type Backend string

const (
	BackendQEMUHVF      Backend = "qemu-hvf"
	BackendQEMUKVM      Backend = "qemu-kvm"
	BackendCrosvmGunyah Backend = "crosvm-gunyah"
	BackendCrosvmKVM    Backend = "crosvm-kvm"
)

func (b Backend) qemu() bool { return b == BackendQEMUHVF || b == BackendQEMUKVM }

func DefaultBackend() Backend {
	if runtime.GOARCH == "arm64" {
		switch runtime.GOOS {
		case "darwin":
			return BackendQEMUHVF
		case "linux", "android":
			if _, err := os.Stat("/dev/kvm"); err == nil {
				return BackendQEMUKVM
			}
			if _, err := os.Stat("/dev/gunyah"); err == nil {
				return BackendCrosvmGunyah
			}
		}
	}
	return ""
}

type TemplateBundle struct {
	FirmwarePath  string
	BootImagePath string
	SystemOSPath  string
	DataStorePath string
}

// GuestProbe reconnects to the given loopback address, measures signed clock
// skew, resets stale network sessions and checks two changing canary frames.
// It must honor ctx, including while waiting for the guest helper to boot.
// When the helper never answers, it should return a GuestUnreachableError.
type GuestProbe func(ctx context.Context, address string) (providers.BarrierReport, error)

// GuestUnreachableError reports a guest helper that did not accept a request
// before the probe's context ended. Err is the last transport error.
type GuestUnreachableError struct {
	Attempts int
	Err      error
}

func (e *GuestUnreachableError) Error() string {
	return fmt.Sprintf("guest helper did not answer after %d attempts: %v", e.Attempts, e.Err)
}

func (e *GuestUnreachableError) Unwrap() error { return e.Err }

type Config struct {
	Backend                          Backend
	Binary                           string // optional path to qemu-system-aarch64 or DroidVM crosvm
	OverlayMode                      string // auto (default), qcow2 or clone
	QEMUImg                          string
	TemplateDir                      string
	Template                         TemplateBundle // explicit paths override directory discovery
	CPUs, MemoryMiB                  int
	EnableKSM                        bool
	GPU                              string // virtio-gpu (default), ramfb or, with crosvm only, droidvm-gpu
	CPUAffinity                      bool   // pin each Gunyah vCPU to the same numbered pCPU
	GuestHelperPort, GuestBridgePort int
	// CrosvmNet selects a host-managed --net device (e.g. tap-name=tap0).
	// The host network manager must forward the ports in the returned handle.
	CrosvmNet  string
	GuestProbe GuestProbe
	Storage    storage.Driver
	Starter    ProcessStarter
	// Resolution, as WIDTHxHEIGHT, sets the QEMU virtio-gpu preferred mode
	// or the crosvm ramfb (simplefb) size, 1920x1080 by default.
	Resolution string
	// ExtraArgs are appended to the QEMU command line. Options that open a
	// window or replace the managed VNC and QMP endpoints are rejected.
	ExtraArgs []string
	// DiagnosticsDir keeps the screendump of a guest that fails the restore
	// barrier. It defaults to "diagnostics" beside the instance directories.
	DiagnosticsDir string
}

func (c Config) useQCOW2(data, dir string) (bool, error) {
	switch c.OverlayMode {
	case "", "auto":
		return c.Backend.qemu() && !storage.SameFilesystem(data, dir), nil
	case "qcow2":
		return c.Backend.qemu(), nil
	case "clone":
		return false, nil
	default:
		return false, fmt.Errorf("unknown overlay mode %q", c.OverlayMode)
	}
}

func (c Config) defaults() Config {
	if c.QEMUImg == "" {
		c.QEMUImg = "qemu-img"
	}
	if c.CPUs == 0 {
		c.CPUs = 6
	}
	if c.MemoryMiB == 0 {
		c.MemoryMiB = 6144
	}
	if c.GPU == "" {
		c.GPU = "virtio-gpu"
	}
	if c.GuestHelperPort == 0 {
		c.GuestHelperPort = 7733
	}
	if c.GuestBridgePort == 0 {
		c.GuestBridgePort = 7734
	}
	return c
}

// ResolveTemplate accepts a per-instance directory in preference to TemplateDir.
func (c Config) ResolveTemplate(dir string) (TemplateBundle, error) {
	if dir == "" {
		dir = c.TemplateDir
	}
	b := c.Template
	firmware := []string{"edk2-aarch64.fd", "edk2-gunyah-novgpu.fd"}
	if c.Backend == BackendCrosvmGunyah {
		firmware[0], firmware[1] = firmware[1], firmware[0]
	}
	var files []os.FileInfo
	for _, entry := range []struct {
		path  *string
		names []string
	}{
		{&b.FirmwarePath, firmware},
		{&b.BootImagePath, []string{"boot.img"}},
		{&b.SystemOSPath, []string{"systemos.img", "os.raw"}},
		{&b.DataStorePath, []string{"data-store.img"}},
	} {
		if *entry.path == "" {
			if dir == "" {
				return b, fmt.Errorf("missing template path for %s", entry.names[0])
			}
			for _, name := range entry.names {
				*entry.path = filepath.Join(dir, name)
				if _, err := os.Stat(*entry.path); !errors.Is(err, os.ErrNotExist) {
					break
				}
			}
		}
		path, err := filepath.Abs(*entry.path)
		if err != nil {
			return b, err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return b, err
		}
		if !info.Mode().IsRegular() {
			return b, fmt.Errorf("expected regular template file: %s", path)
		}
		// An explicit path or hard link must never route SystemOS through
		// the writable boot or data clone path.
		for _, other := range files {
			if os.SameFile(other, info) {
				return b, fmt.Errorf("template files must be distinct: %s", path)
			}
		}
		files = append(files, info)
		*entry.path = path
	}
	return b, nil
}
