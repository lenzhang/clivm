package hybrid

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const maxMessage = 16 << 20
const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// Never resolve a target supplied by a debug endpoint through external DNS.
func loopbackAddress(u *url.URL) (string, error) {
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		host = "127.0.0.1"
	}
	if u.User != nil || !net.ParseIP(host).IsLoopback() || u.Port() == "" {
		return "", errors.New("expected loopback debug endpoint with explicit port")
	}
	return net.JoinHostPort(host, u.Port()), nil
}

func withSocket(ctx context.Context, raw string, fn func(*bufio.ReadWriter) error) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "ws" {
		return errors.New("expected ws debugger URL")
	}
	addr, err := loopbackAddress(u)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := new(net.Dialer).DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	rw := bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))
	nonce := make([]byte, 16)
	if _, err = rand.Read(nonce); err != nil {
		return err
	}
	key := base64.StdEncoding.EncodeToString(nonce)
	req := &http.Request{Method: "GET", URL: u, Host: u.Host, Header: make(http.Header)}
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", key)
	if err = req.Write(rw); err != nil {
		return err
	}
	if err = rw.Flush(); err != nil {
		return err
	}
	resp, err := http.ReadResponse(rw.Reader, req)
	if err != nil {
		return err
	}
	digest := sha1.Sum([]byte(key + wsGUID))
	upgraded := false
	for _, token := range strings.Split(resp.Header.Get("Connection"), ",") {
		if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
			upgraded = true
		}
	}
	if resp.StatusCode != 101 || !upgraded || !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") ||
		resp.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(digest[:]) {
		return fmt.Errorf("invalid websocket upgrade (%s)", resp.Status)
	}
	err = fn(rw)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		_ = writeFrame(rw.Writer, 8, nil)
	}
	return err
}

func writeFrame(w *bufio.Writer, opcode byte, p []byte) error {
	header := []byte{0x80 | opcode}
	switch {
	case len(p) < 126:
		header = append(header, 0x80|byte(len(p)))
	case len(p) <= 65535:
		header = binary.BigEndian.AppendUint16(append(header, 0xfe), uint16(len(p)))
	default:
		header = binary.BigEndian.AppendUint64(append(header, 0xff), uint64(len(p)))
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	frame := append(header, mask[:]...)
	for i, b := range p {
		frame = append(frame, b^mask[i%4])
	}
	if _, err := w.Write(frame); err != nil {
		return err
	}
	return w.Flush()
}

// readMessage accepts fragmented server text messages and interleaved pings.
func readMessage(rw *bufio.ReadWriter) ([]byte, error) {
	var msg []byte
	first := true
	for {
		var h [2]byte
		if _, err := io.ReadFull(rw, h[:]); err != nil {
			return nil, err
		}
		fin, op := h[0]&128 != 0, h[0]&15
		size := uint64(h[1] & 127)
		if h[0]&0x70 != 0 || h[1]&128 != 0 || (op >= 8 && (!fin || size > 125)) {
			return nil, errors.New("invalid websocket server frame")
		}
		switch size {
		case 126:
			var n uint16
			if err := binary.Read(rw, binary.BigEndian, &n); err != nil {
				return nil, err
			}
			size = uint64(n)
		case 127:
			if err := binary.Read(rw, binary.BigEndian, &size); err != nil {
				return nil, err
			}
		}
		if size > uint64(maxMessage-len(msg)) {
			return nil, errors.New("CDP message too large")
		}
		p := make([]byte, size)
		if _, err := io.ReadFull(rw, p); err != nil {
			return nil, err
		}
		switch op {
		case 8:
			return nil, io.EOF
		case 9:
			if err := writeFrame(rw.Writer, 10, p); err != nil {
				return nil, err
			}
			continue
		case 10:
			continue
		case 0, 1:
			if first != (op == 1) {
				return nil, errors.New("invalid websocket continuation")
			}
			first = false
			msg = append(msg, p...)
			if fin {
				return msg, nil
			}
		default:
			return nil, errors.New("unexpected websocket opcode")
		}
	}
}
