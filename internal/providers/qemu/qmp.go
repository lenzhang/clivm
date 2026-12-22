package qemu

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// QMPClient serializes requests. Any stream error invalidates the connection,
// so a late reply can never satisfy another command.
type QMPClient struct {
	conn net.Conn
	dec  *json.Decoder
	gate chan struct{}
	seq  uint64
}

type Status struct {
	Running bool   `json:"running"`
	Status  string `json:"status"`
}

// QMPGreetingTimeout bounds the wait for QEMU's greeting. QEMU serves one
// client per QMP socket and queues the next one silently, so without a bound
// a second client waits for the caller's whole deadline.
var QMPGreetingTimeout = 5 * time.Second

func DialQMP(ctx context.Context, socket string) (*QMPClient, error) {
	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, err
	}
	c := &QMPClient{conn: conn, dec: json.NewDecoder(conn), gate: make(chan struct{}, 1)}
	if err = c.greet(ctx, socket); err != nil {
		conn.Close()
		return nil, err
	}
	if err = c.Execute(ctx, "qmp_capabilities", nil, nil); err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

func (c *QMPClient) greet(ctx context.Context, socket string) error {
	deadline := time.Now().Add(QMPGreetingTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	wait := time.Until(deadline)
	if err := c.conn.SetReadDeadline(deadline); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { c.conn.SetReadDeadline(time.Now()) })
	var hello struct {
		QMP *struct{ Version json.RawMessage }
	}
	err := c.dec.Decode(&hello)
	stop()
	var timeout net.Error
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.As(err, &timeout) && timeout.Timeout():
		return fmt.Errorf("QMP %s sent no greeting within %s: another client holds the socket, and QEMU serves one QMP client at a time", socket, wait.Round(100*time.Millisecond))
	case err != nil:
		return fmt.Errorf("QMP greeting: %w", err)
	case hello.QMP == nil || hello.QMP.Version == nil:
		return errors.New("QMP greeting: invalid greeting")
	}
	return c.conn.SetReadDeadline(time.Time{})
}

func (c *QMPClient) Close() error { return c.conn.Close() }

func (c *QMPClient) Execute(ctx context.Context, command string, args map[string]any, out any) error {
	return c.execute(ctx, command, args, out, nil)
}

// AddDisplayClient hands f to a QEMU that runs with -display dbus,p2p=yes.
func (c *QMPClient) AddDisplayClient(ctx context.Context, f *os.File) error {
	const name = "clivm-display"
	if err := c.execute(ctx, "getfd", map[string]any{"fdname": name}, nil, f); err != nil {
		return err
	}
	return c.Execute(ctx, "add_client", map[string]any{"protocol": "@dbus-display", "fdname": name}, nil)
}

// execute passes file along with the command if it is not nil.
func (c *QMPClient) execute(ctx context.Context, command string, args map[string]any, out any, file *os.File) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case c.gate <- struct{}{}:
	}
	defer func() { <-c.gate }()
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(30 * time.Second)
	}
	if err := c.conn.SetDeadline(deadline); err != nil {
		return err
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { c.conn.SetDeadline(time.Now()); close(done) })
	defer func() {
		if !stop() {
			<-done
		}
	}()
	fail := func(err error) error {
		c.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("QMP %s: %w", command, err)
	}
	c.seq++
	req := map[string]any{"execute": command, "id": c.seq}
	if args != nil {
		req["arguments"] = args
	}
	msg, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if msg = append(msg, '\n'); file != nil {
		err = sendFile(c.conn, msg, file)
	} else {
		_, err = c.conn.Write(msg)
	}
	if err != nil {
		return fail(err)
	}
	for {
		var reply struct {
			ID     uint64
			Event  string
			Return json.RawMessage
			Error  *struct{ Class, Desc string }
		}
		if err := c.dec.Decode(&reply); err != nil {
			return fail(err)
		}
		if reply.Event != "" {
			continue
		}
		if reply.ID != c.seq {
			return fail(errors.New("reply ID mismatch"))
		}
		if reply.Error != nil {
			return fmt.Errorf("QMP %s: %s: %s", command, reply.Error.Class, reply.Error.Desc)
		}
		if reply.Return == nil {
			return fail(errors.New("missing return value"))
		}
		if out != nil {
			return json.Unmarshal(reply.Return, out)
		}
		return nil
	}
}

func (c *QMPClient) Stop(ctx context.Context) error { return c.Execute(ctx, "stop", nil, nil) }
func (c *QMPClient) Cont(ctx context.Context) error { return c.Execute(ctx, "cont", nil, nil) }
func (c *QMPClient) SystemReset(ctx context.Context) error {
	return c.Execute(ctx, "system_reset", nil, nil)
}

func (c *QMPClient) QueryStatus(ctx context.Context) (Status, error) {
	var s Status
	err := c.Execute(ctx, "query-status", nil, &s)
	return s, err
}

var snapshotName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,63}$`)

func (c *QMPClient) snapshot(ctx context.Context, cmd, name string) error {
	if !snapshotName.MatchString(name) {
		return errors.New("invalid snapshot name")
	}
	var output string
	if err := c.Execute(ctx, "human-monitor-command", map[string]any{"command-line": cmd + " " + name}, &output); err != nil {
		return err
	}
	if msg := strings.TrimSpace(output); msg != "" {
		return fmt.Errorf("%s: %s", cmd, msg)
	}
	return nil
}

func (c *QMPClient) SaveVM(ctx context.Context, name string) error {
	return c.snapshot(ctx, "savevm", name)
}

func (c *QMPClient) LoadVM(ctx context.Context, name string) error {
	return c.snapshot(ctx, "loadvm", name)
}

// ScreendumpPNG uses an absolute filename because QEMU may have a different cwd.
func (c *QMPClient) ScreendumpPNG(ctx context.Context, tmpDir string) ([]byte, int, int, error) {
	f, err := os.CreateTemp(tmpDir, "frame-*.ppm")
	if err != nil {
		return nil, 0, 0, err
	}
	defer os.Remove(f.Name())
	if err := f.Close(); err != nil {
		return nil, 0, 0, err
	}
	path, err := filepath.Abs(f.Name())
	if err != nil {
		return nil, 0, 0, err
	}
	if err := c.Execute(ctx, "screendump", map[string]any{"filename": path}, nil); err != nil {
		return nil, 0, 0, err
	}
	in, err := os.Open(path)
	if err != nil {
		return nil, 0, 0, err
	}
	defer in.Close()
	return ppmToPNG(in)
}

// Consume exactly one separator after maxval. The first RGB byte may itself
// be whitespace or '#'.
func ppmToken(r *bufio.Reader) (string, error) {
	var token []byte
	for len(token) <= 16 {
		b, err := r.ReadByte()
		if err != nil {
			return "", err
		}
		switch b {
		case ' ', '\t', '\r', '\n':
			if len(token) > 0 {
				if b == '\r' {
					if next, _ := r.Peek(1); len(next) != 0 && next[0] == '\n' {
						r.Discard(1)
					}
				}
				return string(token), nil
			}
		case '#':
			if _, err := r.ReadSlice('\n'); err != nil {
				return "", err
			}
		default:
			token = append(token, b)
		}
	}
	return "", errors.New("oversized PPM header token")
}

func ppmToPNG(in io.Reader) ([]byte, int, int, error) {
	r := bufio.NewReader(in)
	var header [4]string
	for n := range header {
		token, err := ppmToken(r)
		if err != nil {
			return nil, 0, 0, fmt.Errorf("PPM header: %w", err)
		}
		header[n] = token
	}
	w, ew := strconv.Atoi(header[1])
	h, eh := strconv.Atoi(header[2])
	if header[0] != "P6" || header[3] != "255" || ew != nil || eh != nil ||
		w <= 0 || h <= 0 || w > 16384 || h > 16384 || w*h > 36_000_000 {
		return nil, 0, 0, errors.New("invalid or unsupported P6 screendump")
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	row := make([]byte, 3*w)
	for y := range h {
		if _, err := io.ReadFull(r, row); err != nil {
			return nil, 0, 0, fmt.Errorf("PPM pixels: %w", err)
		}
		line := img.Pix[y*img.Stride:]
		for x := range w {
			copy(line[4*x:4*x+3], row[3*x:3*x+3])
			line[4*x+3] = 255
		}
	}
	// Screendumps feed recordings: favor encoding speed over file size.
	var out bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&out, img); err != nil {
		return nil, 0, 0, err
	}
	return out.Bytes(), w, h, nil
}
