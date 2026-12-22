package share

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// Viewers send small JSON messages only.
const maxViewerMessage = 16 << 10

const (
	wsText   = 1
	wsBinary = 2
	wsClose  = 8
	wsPing   = 9
	wsPong   = 10
)

func wsAccept(key string) string {
	sum := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func hasToken(header, token string) bool {
	for _, part := range strings.Split(header, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}

// wsKey checks an upgrade request. A browser always sends Origin, so a page
// of another site cannot open the socket even if it learns a link.
func wsKey(r *http.Request) (string, error) {
	key := r.Header.Get("Sec-WebSocket-Key")
	if r.Method != http.MethodGet || !hasToken(r.Header.Get("Connection"), "upgrade") ||
		!strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		r.Header.Get("Sec-WebSocket-Version") != "13" || key == "" {
		return "", errors.New("websocket upgrade required")
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		if u, err := url.Parse(origin); err != nil || !strings.EqualFold(u.Host, r.Host) {
			return "", errors.New("cross-origin websocket")
		}
	}
	return key, nil
}

func wsReply(w io.Writer, key string) error {
	_, err := io.WriteString(w, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+wsAccept(key)+"\r\n\r\n")
	return err
}

// socket is the server side of a WebSocket. Its bytes run over a hijacked
// connection, or over an HTTP/2 stream when a relay holds the browser's end.
type socket struct {
	r *bufio.Reader
	w io.Writer
	// flush pushes buffered bytes out, deadline bounds the next write.
	flush    func() error
	deadline func(time.Time) error
	close    func()

	mu sync.Mutex
}

// Bounds how long one message may block on a stalled viewer.
const writeTimeout = 5 * time.Second

func (s *socket) write(op byte, parts ...[]byte) error {
	size := 0
	for _, p := range parts {
		size += len(p)
	}
	head := []byte{0x80 | op}
	switch {
	case size < 126:
		head = append(head, byte(size))
	case size <= 0xffff:
		head = binary.BigEndian.AppendUint16(append(head, 126), uint16(size))
	default:
		head = binary.BigEndian.AppendUint64(append(head, 127), uint64(size))
	}
	msg := make([]byte, 0, len(head)+size)
	msg = append(msg, head...)
	for _, p := range parts {
		msg = append(msg, p...)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deadline(time.Now().Add(writeTimeout))
	// An HTTP/2 stream is reset when the deadline passes, even while idle.
	defer s.deadline(time.Time{})
	if _, err := s.w.Write(msg); err != nil {
		return err
	}
	return s.flush()
}

// read returns the next text message and answers pings.
func (s *socket) read() ([]byte, error) {
	var msg []byte
	started := false
	for {
		var h [2]byte
		if _, err := io.ReadFull(s.r, h[:]); err != nil {
			return nil, err
		}
		fin, op, size := h[0]&0x80 != 0, h[0]&15, uint64(h[1]&0x7f)
		if h[0]&0x70 != 0 || h[1]&0x80 == 0 || op >= 8 && (!fin || size > 125) {
			return nil, errors.New("invalid websocket frame")
		}
		switch size {
		case 126:
			var b [2]byte
			if _, err := io.ReadFull(s.r, b[:]); err != nil {
				return nil, err
			}
			size = uint64(binary.BigEndian.Uint16(b[:]))
		case 127:
			return nil, errors.New("oversized websocket message")
		}
		if size > uint64(maxViewerMessage-len(msg)) {
			return nil, errors.New("oversized websocket message")
		}
		var mask [4]byte
		if _, err := io.ReadFull(s.r, mask[:]); err != nil {
			return nil, err
		}
		body := make([]byte, size)
		if _, err := io.ReadFull(s.r, body); err != nil {
			return nil, err
		}
		for i := range body {
			body[i] ^= mask[i%4]
		}
		switch op {
		case wsClose:
			return nil, io.EOF
		case wsPing:
			if err := s.write(wsPong, body); err != nil {
				return nil, err
			}
			continue
		case wsPong:
			continue
		case wsText, 0:
			if started != (op == 0) {
				return nil, errors.New("invalid websocket continuation")
			}
			started = true
			if msg = append(msg, body...); fin {
				return msg, nil
			}
		default:
			return nil, errors.New("unexpected websocket message")
		}
	}
}
