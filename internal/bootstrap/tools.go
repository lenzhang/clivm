package bootstrap

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"clivm/internal/providers/android"
	"clivm/internal/providers/harmony"
)

func configureCommand(cmd *exec.Cmd) {
	// Bound the wait for inherited pipes even if a descendant survives cancellation.
	cmd.WaitDelay = time.Second
	configureProcessGroup(cmd)
}

func runCommandOutput(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	configureCommand(cmd)
	return cmd.Output()
}

func verifyToolVersion(ctx context.Context, bin string, args ...string) bool {
	if bin == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err := runCommandOutput(ctx, bin, args...)
	return err == nil
}

// Version commands are local to the client. Pin a validated virtual target
// even for these probes so neither client can select a default device.
func verifyADB(ctx context.Context, bin string) bool {
	const serial = "emulator-5554"
	return android.ValidateEmulatorSerial(serial) == nil && verifyToolVersion(ctx, bin, "-s", serial, "version")
}

func verifyHDC(ctx context.Context, bin string) bool {
	const target = "127.0.0.1:5555"
	return harmony.ValidateTarget(target) == nil &&
		(verifyToolVersion(ctx, bin, "-t", target, "-v") || verifyToolVersion(ctx, bin, "-t", target, "version"))
}

func discoverHDC(ctx context.Context, root, explicit string) string {
	// A custom --dir may already contain toolchains outside the default search path.
	if explicit == "" && root != "" {
		explicit = executable(filepath.Join(root, "toolchains", "hdc"))
	}
	bin, err := harmony.DiscoverHDC(explicit)
	if err != nil || !verifyHDC(ctx, bin) {
		return ""
	}
	return bin
}

// FindApksim returns the launcher of an apksim release, or "".
func FindApksim() string {
	if bin := strings.TrimSpace(os.Getenv("CLIVM_APKSIM_BIN")); bin != "" {
		return bin
	}
	home, _ := os.UserHomeDir()
	bin := executable("apksim")
	if bin == "" {
		// clivmd may have been started without the user's PATH.
		bin = file(filepath.Join(home, ".local", "bin", "apksim"), "/opt/homebrew/bin/apksim")
	}
	return bin
}
