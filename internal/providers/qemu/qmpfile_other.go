//go:build !unix

package qemu

import (
	"errors"
	"net"
	"os"
)

func sendFile(net.Conn, []byte, *os.File) error { return errors.ErrUnsupported }
