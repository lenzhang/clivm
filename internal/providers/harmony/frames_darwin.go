package harmony

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

func openShared(name string) (int, error) {
	p, err := unix.BytePtrFromString(name)
	if err != nil {
		return -1, err
	}
	fd, _, errno := unix.Syscall(unix.SYS_SHM_OPEN, uintptr(unsafe.Pointer(p)), unix.O_RDONLY, 0)
	if errno != 0 {
		return -1, errno
	}
	return int(fd), nil
}

// removeShared removes the memory of an emulator that was killed, which
// otherwise stays until the host restarts.
func removeShared(name string) error {
	p, err := unix.BytePtrFromString(name)
	if err != nil {
		return err
	}
	if _, _, errno := unix.Syscall(unix.SYS_SHM_UNLINK, uintptr(unsafe.Pointer(p)), 0, 0); errno != 0 {
		return errno
	}
	return nil
}
