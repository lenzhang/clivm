package android

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
)

// The emulator serves its screen and touch panel over gRPC on loopback. It
// sends a picture when the guest draws one, so no adb process, guest command
// or PNG encoder runs per frame. The few messages used here are encoded by
// hand; field numbers are from emulator_controller.proto in the SDK.
const grpcService = "/android.emulation.control.EmulatorController/"

// maxLiveHeight scales down tall screens in the emulator. Text stays sharp
// in a browser window and a frame stays within a few megabytes.
const maxLiveHeight = 1600

const maxLiveMessage = 128 << 20

// SetLiveEndpoint names the emulator's gRPC port before the adapter is used.
func (a *Adapter) SetLiveEndpoint(port int) { a.grpcPort.Store(int64(port)) }

var physicalSize = regexp.MustCompile(`Physical size: (\d+)x(\d+)`)

func (a *Adapter) OpenLive(ctx context.Context) (adapters.LiveSession, error) {
	port := a.grpcPort.Load()
	if port == 0 {
		return nil, adapters.ErrNoLiveScreen
	}
	token, err := grpcToken(discoveryDirs(), port)
	if err != nil {
		return nil, err
	}
	out, err := a.adb(ctx, "shell", "wm", "size")
	if err != nil {
		return nil, err
	}
	m := physicalSize.FindSubmatch(out)
	if m == nil {
		return nil, fmt.Errorf("unexpected wm size output %.80q", out)
	}
	l := &liveEmulator{base: "http://127.0.0.1:" + strconv.FormatInt(port, 10) + grpcService,
		token: token, fresh: make(chan struct{}, 1), done: make(chan struct{})}
	l.width, _ = strconv.Atoi(string(m[1]))
	l.height, _ = strconv.Atoi(string(m[2]))
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	l.client = &http.Client{Transport: &http.Transport{Protocols: protocols, DisableCompression: true}}
	if err := l.start(ctx); err != nil {
		l.client.CloseIdleConnections()
		return nil, err
	}
	return l, nil
}

// discoveryDirs lists where the emulator describes its running instances, in
// files that only its user can read.
func discoveryDirs() []string {
	var dirs []string
	add := func(root string, elem ...string) {
		if root != "" {
			dirs = append(dirs, filepath.Join(append([]string{root}, elem...)...))
		}
	}
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "darwin":
		add(home, "Library", "Caches", "TemporaryItems", "avd", "running")
	case "windows":
		add(os.Getenv("LOCALAPPDATA"), "Temp", "avd", "running")
	default:
		add(os.Getenv("XDG_RUNTIME_DIR"), "avd", "running")
		add("/run/user/"+strconv.Itoa(os.Getuid()), "avd", "running")
	}
	add(os.Getenv("ANDROID_EMULATOR_HOME"), "avd", "running")
	add(home, ".android", "avd", "running")
	return dirs
}

// grpcToken finds the token of the emulator that listens on port. Files of
// crashed emulators may stay behind, so the newest match counts.
func grpcToken(dirs []string, port int64) (string, error) {
	var token string
	var newest time.Time
	for _, dir := range dirs {
		files, _ := filepath.Glob(filepath.Join(dir, "pid_*.ini"))
		for _, name := range files {
			info, err := os.Stat(name)
			if err != nil || info.Size() > 1<<20 || info.ModTime().Before(newest) {
				continue
			}
			b, err := os.ReadFile(name)
			if err != nil {
				continue
			}
			fields := map[string]string{}
			for line := range strings.Lines(string(b)) {
				if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
					fields[k] = v
				}
			}
			if fields["grpc.port"] == strconv.FormatInt(port, 10) && fields["grpc.token"] != "" {
				token, newest = fields["grpc.token"], info.ModTime()
			}
		}
	}
	if token == "" {
		return "", fmt.Errorf("no running emulator describes gRPC port %d", port)
	}
	return token, nil
}

type liveEmulator struct {
	base, token   string
	client        *http.Client
	width, height int // the panel in its natural orientation
	cancel        context.CancelFunc
	fresh         chan struct{}
	done          chan struct{} // closed when the stream ends, after err is set
	err           error

	mu       sync.Mutex
	latest   *image.RGBA // newest picture not yet returned
	spare    *image.RGBA
	rotation uint64
	captured time.Time

	shown   *image.RGBA // owned by NextFrame
	touchMu sync.Mutex
	down    bool
	x, y    int // last contact in panel coordinates
}

func (l *liveEmulator) request(ctx context.Context, method string, msg []byte) (*http.Response, error) {
	body := binary.BigEndian.AppendUint32([]byte{0}, uint32(len(msg)))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.base+method, bytes.NewReader(append(body, msg...)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("TE", "trailers")
	req.Header.Set("Authorization", "Bearer "+l.token)
	res, err := l.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("emulator gRPC %s: %w", method, err)
	}
	if err := l.grpcStatus(method, res.Header); err != nil || res.StatusCode != http.StatusOK {
		res.Body.Close()
		if err == nil {
			err = fmt.Errorf("emulator gRPC %s: %s", method, res.Status)
		}
		return nil, err
	}
	return res, nil
}

func (l *liveEmulator) grpcStatus(method string, h http.Header) error {
	if code := h.Get("Grpc-Status"); code != "" && code != "0" {
		// The emulator repeats a refused token, and this error gets logged.
		msg := strings.ReplaceAll(h.Get("Grpc-Message"), l.token, "[token]")
		return fmt.Errorf("emulator gRPC %s: status %s: %.200s", method, code, msg)
	}
	return nil
}

// call runs a method that returns nothing.
func (l *liveEmulator) call(ctx context.Context, method string, msg []byte) error {
	res, err := l.request(ctx, method, msg)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if _, err := io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16)); err != nil {
		return err
	}
	return l.grpcStatus(method, res.Trailer)
}

func (l *liveEmulator) start(ctx context.Context) error {
	life, cancel := context.WithCancel(context.Background())
	stop := context.AfterFunc(ctx, cancel)
	// ImageFormat: format = RGBA8888, height caps the size.
	msg := protoVarint(nil, 1, 1)
	if l.height > maxLiveHeight {
		msg = protoVarint(msg, 3, uint64(l.width))
		msg = protoVarint(msg, 4, maxLiveHeight)
	}
	res, err := l.request(life, "streamScreenshot", msg)
	if err == nil && !stop() {
		res.Body.Close()
		err = ctx.Err()
	}
	if err != nil {
		cancel()
		return err
	}
	l.cancel = cancel
	go func() {
		defer close(l.done)
		defer res.Body.Close()
		l.err = l.read(res.Body)
		if err := l.grpcStatus("streamScreenshot", res.Trailer); err != nil {
			l.err = err
		}
	}()
	return nil
}

// read keeps only the newest picture, so a busy host shows fewer pictures
// rather than old ones.
func (l *liveEmulator) read(r io.Reader) error {
	var buf []byte
	for {
		var head [5]byte
		if _, err := io.ReadFull(r, head[:]); err != nil {
			return err
		}
		size := binary.BigEndian.Uint32(head[1:])
		if head[0] != 0 || size > maxLiveMessage {
			return errors.New("invalid emulator screenshot message")
		}
		if uint32(cap(buf)) < size {
			buf = make([]byte, size)
		}
		buf = buf[:size]
		if _, err := io.ReadFull(r, buf); err != nil {
			return err
		}
		pic, err := parseImage(buf)
		if err != nil {
			return err
		}
		if pic.width == 0 || pic.height == 0 {
			continue // the display is off
		}
		l.mu.Lock()
		img := l.spare
		l.spare = nil
		if img == nil || img.Rect.Dx() != pic.width || img.Rect.Dy() != pic.height {
			img = image.NewRGBA(image.Rect(0, 0, pic.width, pic.height))
		}
		copy(img.Pix, pic.pixels)
		if l.latest != nil {
			l.spare = l.latest
		}
		l.latest, l.rotation, l.captured = img, pic.rotation, time.Now()
		l.mu.Unlock()
		select {
		case l.fresh <- struct{}{}:
		default:
		}
	}
}

func (l *liveEmulator) NextFrame(ctx context.Context) (*adapters.LiveFrame, error) {
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-l.done:
			if l.err == nil {
				return nil, io.EOF
			}
			return nil, l.err
		case <-l.fresh:
		}
		l.mu.Lock()
		img, rotation, at := l.latest, l.rotation, l.captured
		l.latest = nil
		l.mu.Unlock()
		if img == nil {
			continue
		}
		dirty := adapters.ChangedArea(l.shown, img)
		l.mu.Lock()
		if l.spare == nil {
			l.spare = l.shown
		}
		l.mu.Unlock()
		l.shown = img
		if dirty.Empty() {
			continue
		}
		w, h := l.width, l.height
		if rotation%2 == 1 {
			w, h = h, w
		}
		return &adapters.LiveFrame{Image: img, Dirty: dirty, Width: w, Height: h, Scale: 1, Captured: at}, nil
	}
}

// panel maps a point on the upright picture to the panel's natural
// orientation, which touches use.
func (l *liveEmulator) panel(x, y int) (int, int) {
	l.mu.Lock()
	rotation := l.rotation
	l.mu.Unlock()
	switch rotation {
	case 1: // landscape
		return l.width - 1 - y, x
	case 2:
		return l.width - 1 - x, l.height - 1 - y
	case 3:
		return y, l.height - 1 - x
	}
	return x, y
}

const liveTapHold = 30 * time.Millisecond

// Names that the browser and the emulator share, and the navigation keys.
var liveKeys = map[string]string{
	"Enter": "Enter", "Backspace": "Backspace", "Delete": "Delete", "Escape": "Escape", "Tab": "Tab",
	"ArrowUp": "ArrowUp", "ArrowDown": "ArrowDown", "ArrowLeft": "ArrowLeft", "ArrowRight": "ArrowRight",
	"Home": "Home", "End": "End", "PageUp": "PageUp", "PageDown": "PageDown",
}

func (l *liveEmulator) Input(ctx context.Context, ev p.RemoteInputEvent) error {
	l.touchMu.Lock()
	defer l.touchMu.Unlock()
	switch ev.Kind {
	case "pointer_down", "pointer_move", "tap":
		if ev.Kind == "pointer_move" && !l.down {
			return nil
		}
		l.x, l.y = l.panel(ev.X, ev.Y)
		if err := l.touch(ctx, true); err != nil || ev.Kind != "tap" {
			return err
		}
		time.Sleep(liveTapHold)
		return l.touch(ctx, false)
	case "pointer_up":
		if !l.down {
			return nil
		}
		// The finger lifts where it last was. Without the final move a
		// quick drag would stop short.
		if x, y := l.panel(ev.X, ev.Y); x != l.x || y != l.y {
			l.x, l.y = x, y
			if err := l.touch(ctx, true); err != nil {
				return err
			}
		}
		return l.touch(ctx, false)
	case "text":
		for _, c := range ev.Text {
			if c < 0x20 || c > 0x7e {
				return errors.ErrUnsupported
			}
		}
		// KeyboardEvent.text
		return l.call(ctx, "sendKey", protoBytes(nil, 5, []byte(ev.Text)))
	case "key":
		if key := liveKeys[ev.Key]; key != "" {
			// eventType = keypress, key
			return l.call(ctx, "sendKey", protoBytes(protoVarint(nil, 2, 2), 4, []byte(key)))
		}
	}
	return errors.ErrUnsupported
}

// touch presses or lifts finger 0 at the last contact, under touchMu.
func (l *liveEmulator) touch(ctx context.Context, down bool) error {
	msg := protoVarint(protoVarint(nil, 1, uint64(max(l.x, 0))), 2, uint64(max(l.y, 0)))
	if down {
		msg = protoVarint(msg, 4, 512)
	}
	if err := l.call(ctx, "sendTouch", protoBytes(nil, 1, msg)); err != nil {
		return err
	}
	l.down = down
	return nil
}

func (l *liveEmulator) Close() error {
	l.touchMu.Lock()
	if l.down {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		l.touch(ctx, false)
		cancel()
	}
	l.touchMu.Unlock()
	l.cancel()
	<-l.done
	l.client.CloseIdleConnections()
	return nil
}

func protoVarint(b []byte, field int, v uint64) []byte {
	return binary.AppendUvarint(binary.AppendUvarint(b, uint64(field)<<3), v)
}

func protoBytes(b []byte, field int, v []byte) []byte {
	b = binary.AppendUvarint(b, uint64(field)<<3|2)
	return append(binary.AppendUvarint(b, uint64(len(v))), v...)
}

// protoFields calls fn for each field with its varint or bytes value.
func protoFields(b []byte, fn func(field int, n uint64, data []byte) error) error {
	bad := errors.New("invalid emulator message")
	for len(b) > 0 {
		tag, n := binary.Uvarint(b)
		if n <= 0 {
			return bad
		}
		b = b[n:]
		var v uint64
		var data []byte
		switch tag & 7 {
		case 0:
			if v, n = binary.Uvarint(b); n <= 0 {
				return bad
			}
			b = b[n:]
		case 1, 5:
			size := 8
			if tag&7 == 5 {
				size = 4
			}
			if len(b) < size {
				return bad
			}
			b = b[size:]
		case 2:
			size, n := binary.Uvarint(b)
			if n <= 0 || size > uint64(len(b)-n) {
				return bad
			}
			data, b = b[n:n+int(size)], b[n+int(size):]
		default:
			return bad
		}
		if err := fn(int(tag>>3), v, data); err != nil {
			return err
		}
	}
	return nil
}

type emulatorImage struct {
	width, height int
	rotation      uint64
	pixels        []byte
}

func parseImage(b []byte) (emulatorImage, error) {
	var out emulatorImage
	var format uint64
	err := protoFields(b, func(field int, _ uint64, data []byte) error {
		switch field {
		case 1: // ImageFormat
			return protoFields(data, func(field int, n uint64, data []byte) error {
				switch field {
				case 1:
					format = n
				case 2: // Rotation
					return protoFields(data, func(field int, n uint64, _ []byte) error {
						if field == 1 {
							out.rotation = n
						}
						return nil
					})
				case 3:
					out.width = int(min(n, 1<<15))
				case 4:
					out.height = int(min(n, 1<<15))
				}
				return nil
			})
		case 4:
			out.pixels = data
		}
		return nil
	})
	if err == nil && out.width > 0 && out.height > 0 && (format != 1 || len(out.pixels) != out.width*out.height*4) {
		err = fmt.Errorf("emulator picture %dx%d has %d bytes in format %d", out.width, out.height, len(out.pixels), format)
	}
	return out, err
}
