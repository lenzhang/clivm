package qemu

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"clivm/internal/protocol"
	"clivm/internal/providers"
)

// ConfigFromEnv reads the CLIVM_QEMU_* settings that clivmd and
// clivm template prepare share. It sets no guest probe. An invalid
// CLIVM_QEMU_EXTRA_ARGS is returned as an error with the rest of the config.
func ConfigFromEnv() (Config, error) {
	env := func(name string) string { return strings.TrimSpace(os.Getenv(name)) }
	cfg := Config{
		Firmware:     env("CLIVM_QEMU_FIRMWARE"),
		KernelPath:   env("CLIVM_QEMU_KERNEL"),
		InitrdPath:   env("CLIVM_QEMU_INITRD"),
		KernelAppend: os.Getenv("CLIVM_QEMU_APPEND"),
	}
	if cfg.Firmware == "" {
		cfg.Firmware = env("CLIVM_WIN_FIRMWARE")
	}
	cfg.CPUs, _ = strconv.Atoi(env("CLIVM_QEMU_CPUS"))
	cfg.MemoryMiB, _ = strconv.Atoi(env("CLIVM_QEMU_MEM_MIB"))
	cfg.DisableTPM, _ = strconv.ParseBool(env("CLIVM_QEMU_DISABLE_TPM"))
	if cfg.KernelPath != "" {
		cfg.Target = protocol.TargetOS("linux")
		cfg.DisplayDevice = "virtio-gpu-pci"
	}
	// Windows templates with virtio-win drivers can use virtio-gpu-pci at a
	// chosen resolution. Older templates boot from NVMe without viostor.
	if display := env("CLIVM_QEMU_DISPLAY"); display != "" {
		cfg.DisplayDevice = display
	}
	cfg.Resolution = env("CLIVM_QEMU_RESOLUTION")
	cfg.DiskBus = strings.ToLower(env("CLIVM_QEMU_DISK_BUS"))
	if cfg.Resolution != "" && cfg.DisplayDevice == "" {
		cfg.DisplayDevice = "virtio-gpu-pci"
	}
	if extra := os.Getenv("CLIVM_QEMU_EXTRA_ARGS"); strings.TrimSpace(extra) != "" {
		args, err := providers.SplitArgs(extra)
		cfg.ExtraArgs = args
		if err != nil {
			return cfg, fmt.Errorf("CLIVM_QEMU_EXTRA_ARGS: %w", err)
		}
	}
	return cfg, nil
}
