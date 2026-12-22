package harmony

import (
	"bufio"
	"context"
	"crypto/rand"
	_ "embed"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"clivm/internal/protocol"
)

// touchLibrary is native/harmony-touch/touch.c, compiled by its build.sh.
//
//go:embed clivm-touch.so
var touchLibrary []byte

// tapHold is how long a tap touches the screen.
const tapHold = 30 * time.Millisecond

// touchPanel is a finger on the guest's screen that stays down between two
// events. The guest's own commands cannot do that: uinput lifts it after every
// movement. uitest loads touchLibrary, which gets the events through a port
// that hdc forwards.
type touchPanel struct {
	conn   net.Conn
	remove func()
	once   sync.Once
	// done is closed when the guest ends the connection.
	done chan struct{}

	// Used by one goroutine at a time.
	held bool
	x, y int
}

type runFunc func(context.Context, ...string) ([]byte, error)

func openTouch(ctx context.Context, run runFunc) (p *touchPanel, err error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	id := strings.ToLower(rand.Text()[:12])
	lib, socket, token := "clivm-touch-"+id+".so", "clivm-touch-"+id, rand.Text()
	local, err := os.CreateTemp("", "clivm-touch-*.so")
	if err != nil {
		return nil, err
	}
	defer os.Remove(local.Name())
	_, err = local.Write(touchLibrary)
	if err = errors.Join(err, local.Close()); err != nil {
		return nil, err
	}
	later := func(args ...string) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		run(ctx, args...)
	}
	defer later("shell", "rm", "-f", "/data/local/tmp/"+lib) // uitest keeps the file that it has loaded
	if _, err = run(ctx, "file", "send", local.Name(), "/data/local/tmp/"+lib); err != nil {
		return nil, err
	}
	if _, err = run(ctx, "shell", "uitest", "start-daemon", "singleness", "--extension-name", lib, socket, token); err != nil {
		return nil, err
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	from, to := "tcp:"+strconv.Itoa(port), "localabstract:"+socket
	if _, err = run(ctx, "fport", from, to); err != nil {
		return nil, err
	}
	remove := func() { later("fport", "rm", from, to) }
	conn, err := dialTouch(ctx, port, token)
	if err != nil {
		remove()
		return nil, err
	}
	p = &touchPanel{conn: conn, remove: remove, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		for b := make([]byte, 64); ; {
			if _, err := conn.Read(b); err != nil {
				return
			}
		}
	}()
	return p, nil
}

// dialTouch waits until uitest has loaded the library. Until then hdc accepts
// the connection and closes it.
func dialTouch(ctx context.Context, port int, token string) (net.Conn, error) {
	try := func() (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			return nil, err
		}
		conn.SetDeadline(time.Now().Add(time.Second))
		if _, err = fmt.Fprintln(conn, token); err == nil {
			var reply string
			if reply, err = bufio.NewReader(conn).ReadString('\n'); err == nil && reply != "ready\n" {
				err = fmt.Errorf("unexpected answer %q", reply)
			}
		}
		if err != nil {
			conn.Close()
			return nil, err
		}
		return conn, conn.SetDeadline(time.Time{})
	}
	start := time.Now()
	for {
		conn, err := try()
		if err == nil {
			return conn, nil
		}
		if time.Since(start) > 3*time.Second {
			return nil, fmt.Errorf("uitest did not load the touch library: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (p *touchPanel) send(kind byte, x, y int) error {
	p.x, p.y = x, y
	p.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, err := fmt.Fprintf(p.conn, "%c %d %d\n", kind, x, y)
	return err
}

// Input presses, moves and lifts the finger as the viewer does it.
func (p *touchPanel) Input(ctx context.Context, ev protocol.RemoteInputEvent) error {
	x, y := max(0, ev.X), max(0, ev.Y)
	switch ev.Kind {
	case "pointer_down":
		p.held = true
		return p.send('d', x, y)
	case "pointer_move":
		if !p.held || x == p.x && y == p.y {
			return nil
		}
		return p.send('m', x, y)
	case "pointer_up":
		if !p.held {
			return nil
		}
		p.held = false
		return p.send('u', x, y)
	case "tap":
		if err := p.send('d', x, y); err != nil {
			return err
		}
		select {
		case <-time.After(tapHold):
		case <-ctx.Done():
		}
		return p.send('u', x, y)
	}
	return errors.ErrUnsupported
}

// Close ends the library's process, which lifts a finger that is still down.
func (p *touchPanel) Close() {
	p.once.Do(func() {
		p.conn.Close()
		<-p.done
		p.remove()
	})
}
