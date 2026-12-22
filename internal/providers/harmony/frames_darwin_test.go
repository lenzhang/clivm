package harmony

import "golang.org/x/sys/unix"

const (
	isDarwin   = true
	sysShmOpen = unix.SYS_SHM_OPEN
)
