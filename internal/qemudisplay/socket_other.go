//go:build !unix

package qemudisplay

import (
	"errors"
	"net"
	"os"
)

func socketPair() (*net.UnixConn, *os.File, error) { return nil, nil, errors.ErrUnsupported }

func fdRights(*os.File) []byte { return nil }
