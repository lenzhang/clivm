//go:build unix

package qemu

import (
	"errors"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

// sendFile writes msg to a Unix socket together with an open file.
func sendFile(conn net.Conn, msg []byte, f *os.File) error {
	u, ok := conn.(*net.UnixConn)
	if !ok {
		return errors.ErrUnsupported
	}
	n, _, err := u.WriteMsgUnix(msg, unix.UnixRights(int(f.Fd())), nil)
	if err == nil && n < len(msg) {
		_, err = u.Write(msg[n:])
	}
	return err
}
