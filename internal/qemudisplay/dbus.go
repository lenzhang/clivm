package qemudisplay

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// This file has the small part of the D-Bus wire protocol that QEMU's display
// needs: a private connection to one peer, without a message bus.

const (
	msgCall   = 1
	msgReturn = 2
	msgError  = 3

	noReply = 1 // message flag

	fieldPath      = 1
	fieldInterface = 2
	fieldMember    = 3
	fieldReply     = 5
	fieldSignature = 8
	fieldUnixFDs   = 9

	maxMessage = 128 << 20 // the D-Bus limit

	// ioTimeout bounds the handshake, a write, and the rest of a message
	// once its first byte is in.
	ioTimeout = 5 * time.Second
)

type peer struct {
	conn *net.UnixConn
	r    *bufio.Reader

	mu     sync.Mutex // guards writes and serial
	serial uint32
}

// authenticate logs in as the user that runs QEMU.
func authenticate(conn *net.UnixConn) (*peer, error) {
	conn.SetDeadline(time.Now().Add(ioTimeout))
	defer conn.SetDeadline(time.Time{})
	p := &peer{conn: conn, r: bufio.NewReaderSize(conn, 256<<10)}
	step := func(send, want string) error {
		if _, err := conn.Write([]byte(send)); err != nil {
			return err
		}
		line, err := p.r.ReadSlice('\n')
		if err != nil {
			return err
		}
		if !strings.HasPrefix(string(line), want) {
			return fmt.Errorf("D-Bus login: got %.80q", line)
		}
		return nil
	}
	user := hex.EncodeToString([]byte(strconv.Itoa(os.Getuid())))
	if err := step("\x00AUTH EXTERNAL "+user+"\r\n", "OK"); err != nil {
		return nil, err
	}
	if err := step("NEGOTIATE_UNIX_FD\r\n", "AGREE_UNIX_FD"); err != nil {
		return nil, err
	}
	_, err := conn.Write([]byte("BEGIN\r\n"))
	return p, err
}

func pad(b []byte, n int) []byte {
	for len(b)%n != 0 {
		b = append(b, 0)
	}
	return b
}

func appendString(b []byte, s string) []byte {
	b = binary.LittleEndian.AppendUint32(pad(b, 4), uint32(len(s)))
	return append(append(b, s...), 0)
}

func appendSignature(b []byte, s string) []byte {
	return append(append(append(b, byte(len(s))), s...), 0)
}

type header struct {
	kind, flags             byte
	path, iface, member, sg string
	reply                   uint32 // serial of the call that this answers
	serial                  uint32 // set by receive
	body                    uint32 // length, set by receive
}

// send writes one message. fd, if not nil, goes along as handle 0.
func (p *peer) send(h header, body []byte, fd *os.File) (uint32, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.serial++
	b := []byte{'l', h.kind, h.flags, 1}
	b = binary.LittleEndian.AppendUint32(b, uint32(len(body)))
	b = binary.LittleEndian.AppendUint32(b, p.serial)
	b = append(b, 0, 0, 0, 0) // length of the fields
	field := func(code byte, sg string) { b = appendSignature(append(pad(b, 8), code), sg) }
	if h.path != "" {
		field(fieldPath, "o")
		b = appendString(b, h.path)
	}
	for _, f := range []struct {
		code  byte
		value string
	}{{fieldInterface, h.iface}, {fieldMember, h.member}} {
		if f.value != "" {
			field(f.code, "s")
			b = appendString(b, f.value)
		}
	}
	if h.reply != 0 {
		field(fieldReply, "u")
		b = binary.LittleEndian.AppendUint32(pad(b, 4), h.reply)
	}
	if h.sg != "" {
		field(fieldSignature, "g")
		b = appendSignature(b, h.sg)
	}
	var rights []byte
	if fd != nil {
		field(fieldUnixFDs, "u")
		b = binary.LittleEndian.AppendUint32(pad(b, 4), 1)
		rights = fdRights(fd)
	}
	binary.LittleEndian.PutUint32(b[12:], uint32(len(b)-16))
	b = append(pad(b, 8), body...)
	p.conn.SetWriteDeadline(time.Now().Add(ioTimeout))
	if rights != nil {
		n, _, err := p.conn.WriteMsgUnix(b, rights, nil)
		if err != nil {
			return 0, err
		}
		b = b[n:]
	}
	_, err := p.conn.Write(b)
	return p.serial, err
}

// receive waits for the next message and returns its header. The caller must
// read the body.
func (p *peer) receive() (header, error) {
	var h header
	p.conn.SetReadDeadline(time.Time{})
	if _, err := p.r.Peek(1); err != nil {
		return h, err
	}
	p.conn.SetReadDeadline(time.Now().Add(ioTimeout))
	var fixed [16]byte
	if _, err := io.ReadFull(p.r, fixed[:]); err != nil {
		return h, err
	}
	if fixed[0] != 'l' || fixed[3] != 1 {
		return h, errors.New("unexpected D-Bus message format")
	}
	h.kind, h.flags = fixed[1], fixed[2]
	h.body = binary.LittleEndian.Uint32(fixed[4:])
	h.serial = binary.LittleEndian.Uint32(fixed[8:])
	size := binary.LittleEndian.Uint32(fixed[12:])
	if size > 64<<10 || h.body > maxMessage {
		return h, errors.New("oversized D-Bus message")
	}
	fields := make([]byte, (size+7)&^7)
	if _, err := io.ReadFull(p.r, fields); err != nil {
		return h, err
	}
	return h, h.parse(fields[:size])
}

// parse reads the header fields. They start at a multiple of 8, so offsets in
// b give the right alignment.
func (h *header) parse(b []byte) error {
	bad := errors.New("malformed D-Bus header")
	at := 0
	align := func(n int) { at = (at + n - 1) &^ (n - 1) }
	for at < len(b) {
		align(8)
		if at+4 > len(b) {
			return bad
		}
		code, n := b[at], int(b[at+1])
		if at+3+n > len(b) {
			return bad
		}
		sg := string(b[at+2 : at+2+n])
		at += 3 + n
		var text string
		var number uint32
		switch sg {
		case "s", "o", "u":
			align(4)
			if at+4 > len(b) {
				return bad
			}
			number = binary.LittleEndian.Uint32(b[at:])
			at += 4
			if sg == "u" {
				break
			}
			if number >= uint32(len(b)-at) {
				return bad
			}
			text = string(b[at : at+int(number)])
			at += int(number) + 1
		case "g":
			if at >= len(b) || at+2+int(b[at]) > len(b) {
				return bad
			}
			text = string(b[at+1 : at+1+int(b[at])])
			at += 2 + int(b[at])
		default:
			return bad
		}
		switch code {
		case fieldPath:
			h.path = text
		case fieldInterface:
			h.iface = text
		case fieldMember:
			h.member = text
		case fieldReply:
			h.reply = number
		case fieldSignature:
			h.sg = text
		}
	}
	return nil
}
