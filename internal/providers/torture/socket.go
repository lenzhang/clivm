package torture

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// The WebSocket lives on a private full-duplex pipe. No listening port or
// external service is needed. Only RFC 6455 upgrade and ping/pong are used.
func serveSocket(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	req, err := http.ReadRequest(r)
	if err != nil {
		return
	}
	sum := sha1.Sum([]byte(req.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(sum[:]))
	var ping [6]byte
	for {
		if _, err := io.ReadFull(r, ping[:]); err != nil || ping[0] != 0x89 || ping[1] != 0x80 {
			return
		}
		if _, err := conn.Write([]byte{0x8a, 0}); err != nil {
			return
		}
	}
}

func (a *Instance) background() {
	defer close(a.done)
	c, s := net.Pipe()
	defer c.Close()
	go serveSocket(s)
	var nonce [16]byte
	rand.Read(nonce[:])
	fmt.Fprintf(c, "GET /live HTTP/1.1\r\nHost: torture\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\n\r\n", base64.StdEncoding.EncodeToString(nonce[:]))
	r := bufio.NewReader(c)
	resp, err := http.ReadResponse(r, nil)
	if err != nil || resp.StatusCode != 101 {
		return
	}
	defer resp.Body.Close()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-a.stop:
			return
		case <-tick.C:
			a.mu.Lock()
			if a.ready() && !a.faults.Hang {
				a.rev++
				if !a.faults.Offline {
					msg := []byte{0x89, 0x80, 0, 0, 0, 0}
					rand.Read(msg[2:])
					_, err = c.Write(msg)
					var pong [2]byte
					if err == nil {
						_, err = io.ReadFull(r, pong[:])
					}
					if err == nil && pong == [2]byte{0x8a, 0} {
						a.record("network", "WebSocket pong", "", map[string]string{"protocol": "websocket", "state": "active"})
					}
					a.poll()
				}
			}
			a.mu.Unlock()
		}
	}
}
