package vphone

import (
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// ownGroup keeps a Control-C in clivmd's terminal from its machines.
func ownGroup(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

// hostMemory returns the bytes of memory of this Mac, or 0.
func hostMemory() uint64 {
	n, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0
	}
	return n
}

// hostBuild names what a saved state depends on besides the machine.
func hostBuild() string {
	cpu, _ := unix.Sysctl("machdep.cpu.brand_string")
	build, _ := unix.Sysctl("kern.osversion")
	return cpu + " " + build
}

func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// killChildren ends the machines that this vphone-cli has started.
func killChildren(pid int) error {
	out, err := exec.Command("/usr/bin/pgrep", "-P", strconv.Itoa(pid), "vphone-hv").Output()
	if err != nil {
		return err
	}
	for _, field := range strings.Fields(string(out)) {
		child, err := strconv.Atoi(field)
		if err != nil || child <= 1 {
			return errors.New("unexpected process ID")
		}
		if err = syscall.Kill(child, syscall.SIGKILL); err != nil {
			return err
		}
	}
	return nil
}
