package qemu

import "golang.org/x/sys/unix"

// hostBuild names the processor and the system. Hypervisor.framework saves the
// interrupt controller in a form of its own, which another build may not read.
func hostBuild() string {
	cpu, _ := unix.Sysctl("machdep.cpu.brand_string")
	build, _ := unix.Sysctl("kern.osversion")
	return cpu + " " + build
}
