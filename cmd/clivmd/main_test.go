package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestMain keeps the tests away from the user's host configuration, which
// names real templates that buildDefaultRegistry would otherwise boot. Tests
// that need a configuration set CLIVM_HOST_CONFIG themselves.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "clivmd-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("CLIVM_HOST_CONFIG", filepath.Join(dir, "host.json"))
	os.Setenv("CLIVM_RECORDINGS_DIR", filepath.Join(dir, "recordings"))
	for _, key := range []string{"CLIVM_WINDOWS_TEMPLATE_DIR", "CLIVM_QEMU_TEMPLATE_DIR", "CLIVM_QEMU_DISABLE_TPM"} {
		os.Unsetenv(key)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
