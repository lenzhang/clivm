package harmony

import "golang.org/x/sys/unix"

func openShared(name string) (int, error) {
	return unix.Open("/dev/shm"+name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
}

// removeShared removes the memory of an emulator that was killed, which
// otherwise stays until the host restarts.
func removeShared(name string) error { return unix.Unlink("/dev/shm" + name) }
