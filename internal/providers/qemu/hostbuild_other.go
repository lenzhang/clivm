//go:build !darwin

package qemu

import (
	"os"
	"strings"
)

// hostBuild names the processor and the kernel, which decide what a guest that
// uses the host's processor sees.
func hostBuild() string {
	var model string
	if b, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for line := range strings.Lines(string(b)) {
			if strings.HasPrefix(line, "model name") || strings.HasPrefix(line, "CPU part") {
				model = strings.TrimSpace(line)
				break
			}
		}
	}
	release, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	return model + " " + strings.TrimSpace(string(release))
}
