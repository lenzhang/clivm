//go:build unix

package bootstrap

import (
	"os/exec"
	"syscall"
)

// Kill the whole group on cancellation, including children of wrappers
// such as xcrun that may still hold the output pipes open.
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
}
