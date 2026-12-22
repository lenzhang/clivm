//go:build darwin || linux

package harmony

import "golang.org/x/sys/unix"

func mapShared(name string) ([]byte, error) {
	fd, err := openShared(name)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err != nil {
		return nil, err
	}
	if st.Size < framesHeader || st.Size > framesHeader+maxFrameSide*maxFrameSide*4 {
		return nil, unix.EINVAL
	}
	return unix.Mmap(fd, 0, int(st.Size), unix.PROT_READ, unix.MAP_SHARED)
}

func unmapShared(mem []byte) error {
	if mem == nil {
		return nil
	}
	return unix.Munmap(mem)
}
