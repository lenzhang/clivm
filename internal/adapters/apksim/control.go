// Package apksim drives an Android app that apksim runs as a process of this
// Mac, without a device. See https://github.com/aglose/apksim.
package apksim

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

const (
	maxReply       = 16 << 20
	commandTimeout = 15 * time.Second
)

// Send runs one command on the control channel at a port of this computer and
// returns its one line of reply.
func Send(ctx context.Context, port int, token, command string) (string, error) {
	// A second line would be a second command.
	if strings.ContainsAny(command, "\r\n\x00") {
		return "", errors.New("apksim takes one line of text at a time")
	}
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	conn, err := new(net.Dialer).DialContext(ctx, "tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return "", err
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	name, _, _ := strings.Cut(command, " ")
	if _, err = io.WriteString(conn, "auth "+token+"\n"+command+"\n"); err != nil {
		return "", fmt.Errorf("apksim %s: %w", name, cmpErr(ctx, err))
	}
	r := bufio.NewReader(io.LimitReader(conn, maxReply))
	for _, step := range []string{"auth", name} {
		line, err := r.ReadString('\n')
		if err != nil {
			return "", fmt.Errorf("apksim %s: %w", step, cmpErr(ctx, err))
		}
		line = strings.TrimSuffix(line, "\n")
		if msg, failed := strings.CutPrefix(line, "error:"); failed {
			return "", fmt.Errorf("apksim %s: %s", step, strings.TrimSpace(msg))
		}
		if strings.HasPrefix(line, "unknown command") {
			return "", fmt.Errorf("apksim %s: %w", step, errors.ErrUnsupported)
		}
		if step == name {
			return line, nil
		}
	}
	return "", io.ErrUnexpectedEOF
}

// cmpErr prefers the reason for which the connection was closed here.
func cmpErr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
