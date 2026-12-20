package apple

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	p "clivm/internal/protocol"
)

// GuestBridge speaks HTTP over the per-VM socket supplied by the VZ runner.
// Dial is bound to that VM's virtio socket port. No host HID fallback exists.
type GuestBridge struct {
	Dial func(context.Context) (net.Conn, error)
}

// GuestStatusError is a non-2xx reply from the guest helper, with the
// reason it gave.
type GuestStatusError struct {
	Path, Status, Message string
	Code                  int
}

func (e *GuestStatusError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("guest %s: %s", e.Path, e.Status)
	}
	return fmt.Sprintf("guest %s: %s: %s", e.Path, e.Status, e.Message)
}

func (g GuestBridge) client(timeout time.Duration) (*http.Client, error) {
	if g.Dial == nil {
		return nil, errors.New("missing VZ guest vsock dialer")
	}
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return g.Dial(ctx) }}
	return &http.Client{Transport: transport, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}

// Call sends a JSON request. Launching an app in the guest can take tens of
// seconds, so the timeout is generous; ctx bounds it further.
func (g GuestBridge) Call(ctx context.Context, method, path string, input, output any) error {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	return g.do(ctx, 60*time.Second, method, path, map[string]string{"Content-Type": "application/json"}, body, -1, output)
}

// Upload streams size bytes of body, for example an app archive.
func (g GuestBridge) Upload(ctx context.Context, path string, headers map[string]string, body io.Reader, size int64, output any) error {
	return g.do(ctx, 0, "POST", path, headers, body, size, output)
}

func (g GuestBridge) do(ctx context.Context, timeout time.Duration, method, path string, headers map[string]string, body io.Reader, size int64, output any) error {
	client, err := g.client(timeout)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://guest"+path, body)
	if err != nil {
		return err
	}
	if size >= 0 {
		req.ContentLength = size
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		var reply struct {
			Error string `json:"error"`
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if json.Unmarshal(data, &reply) != nil {
			reply.Error = strings.TrimSpace(string(data))
		}
		return &GuestStatusError{Path: path, Status: resp.Status, Code: resp.StatusCode, Message: reply.Error}
	}
	if output == nil {
		return nil
	}
	if raw, ok := output.(*rawReply); ok {
		raw.Header = resp.Header
		raw.Body, err = io.ReadAll(io.LimitReader(resp.Body, 256<<20))
		return err
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(output)
}

// rawReply receives a reply as it came, for replies that need not be JSON.
type rawReply struct {
	Header http.Header
	Body   []byte
}

// frame reads an image reply, whose metadata is in X-Clivm headers, or the
// JSON frame of a helper older than protocol 4.
func (r rawReply) frame() (*p.FramePacket, error) {
	format, ok := strings.CutPrefix(r.Header.Get("Content-Type"), "image/")
	if !ok {
		var frame p.FramePacket
		if err := json.Unmarshal(r.Body, &frame); err != nil {
			return nil, fmt.Errorf("guest frame: %w", err)
		}
		return &frame, nil
	}
	frame := &p.FramePacket{Format: format, Data: r.Body}
	frame.Epoch, _ = strconv.ParseUint(r.Header.Get("X-Clivm-Epoch"), 10, 64)
	frame.Width, _ = strconv.Atoi(r.Header.Get("X-Clivm-Width"))
	frame.Height, _ = strconv.Atoi(r.Header.Get("X-Clivm-Height"))
	frame.Scale, _ = strconv.ParseFloat(r.Header.Get("X-Clivm-Scale"), 64)
	frame.Captured, _ = time.Parse(time.RFC3339Nano, r.Header.Get("X-Clivm-Captured"))
	return frame, nil
}

type AXNode struct {
	Role          string                          `json:"role"`
	Subrole       string                          `json:"subrole"`
	Title         string                          `json:"title"`
	Description   string                          `json:"description"`
	Identifier    string                          `json:"identifier"`
	Placeholder   string                          `json:"placeholder"`
	FocusedWindow string                          `json:"focused_window"`
	Value         any                             `json:"value"`
	Enabled       bool                            `json:"enabled"`
	Focused       bool                            `json:"focused"`
	Position      struct{ X, Y float64 }          `json:"position"`
	Size          struct{ Width, Height float64 } `json:"size"`
	Children      []AXNode                        `json:"children"`
}

func (g GuestBridge) Tree(ctx context.Context, pid int) (AXNode, error) {
	var tree AXNode
	if pid <= 0 {
		return tree, errors.New("invalid guest PID")
	}
	err := g.Call(ctx, "GET", "/tree?pid="+strconv.Itoa(pid), nil, &tree)
	return tree, err
}

// CaptureFrame asks for the image itself, without base64 and JSON. Helpers
// before protocol 4 ignore raw=1 and answer with JSON.
func (g GuestBridge) CaptureFrame(ctx context.Context, epoch uint64) (*p.FramePacket, error) {
	return g.captureFrame(ctx, epoch, false)
}

// CaptureLatestFrame takes the newest frame the helper has. After input,
// CaptureFrame waits briefly for a frame that shows it. A recorder polls
// again a frame later and need not.
func (g GuestBridge) CaptureLatestFrame(ctx context.Context, epoch uint64) (*p.FramePacket, error) {
	return g.captureFrame(ctx, epoch, true)
}

func (g GuestBridge) captureFrame(ctx context.Context, epoch uint64, latest bool) (*p.FramePacket, error) {
	path := "/frame?raw=1&epoch=" + strconv.FormatUint(epoch, 10)
	if latest {
		path += "&fresh=0"
	}
	var reply rawReply
	if err := g.do(ctx, 60*time.Second, "GET", path, nil, nil, -1, &reply); err != nil {
		return nil, err
	}
	frame, err := reply.frame()
	if err != nil {
		return nil, err
	}
	if frame.Epoch != epoch || len(frame.Data) == 0 {
		return nil, errors.New("invalid guest frame")
	}
	return frame, nil
}

// MeasureClock returns how far the guest clock is ahead of the host's, in
// milliseconds. It reads GET /clock three times and keeps the reading with
// the shortest round trip, which bounds the error to half of it.
func (g GuestBridge) MeasureClock(ctx context.Context) (int64, error) {
	best, skew := time.Duration(-1), int64(0)
	for range 3 {
		var reply struct {
			UnixMS int64 `json:"unix_ms"`
		}
		t0 := time.Now()
		if err := g.Call(ctx, "GET", "/clock", nil, &reply); err != nil {
			return 0, err
		}
		t1 := time.Now()
		if reply.UnixMS == 0 {
			return 0, errors.New("the guest helper reported no clock")
		}
		if rtt := t1.Sub(t0); best < 0 || rtt < best {
			best = rtt
			skew = reply.UnixMS - (t0.UnixMilli()+t1.UnixMilli())/2
		}
	}
	return skew, nil
}

// BarrierBody is the barrier request for the guest helper. Helpers before
// protocol 3 set their clock from host_unix_ms. That figure is one-way, and
// a request held up in a guest busy booting counts its wait as clock error,
// so later helpers leave the clock to SyncClock when told "clock": "host".
func BarrierBody() map[string]any {
	return map[string]any{"host_unix_ms": time.Now().UnixMilli(), "canary": "guest", "clock": "host"}
}

// ClockTolerance is how far off the guest clock may stay without a step.
const ClockTolerance = 100

// SyncClock steps the guest clock to the host's and returns how far off it
// still is, in milliseconds. It measures the offset over round trips, as
// MeasureClock does, has the helper shift the clock by exactly that, and
// measures again. Helpers before protocol 3 cannot be stepped; for them it
// only measures.
func (g GuestBridge) SyncClock(ctx context.Context, protocol int) (int64, error) {
	for attempt := 0; ; attempt++ {
		skew, err := g.MeasureClock(ctx)
		if err != nil || protocol < 3 || (skew >= -ClockTolerance && skew <= ClockTolerance) || attempt == 2 {
			return skew, err
		}
		if err := g.Call(ctx, "POST", "/clock", map[string]int64{"offset_ms": -skew}, nil); err != nil {
			return skew, fmt.Errorf("the guest helper could not set its clock: %w", err)
		}
	}
}

// InjectRemoteInput sends a share viewer's input. The helper takes it as
// {"remote": event}, beside {"action": ...} for agent actions.
func (g GuestBridge) InjectRemoteInput(ctx context.Context, event p.RemoteInputEvent) error {
	return g.Call(ctx, "POST", "/input", map[string]p.RemoteInputEvent{"remote": event}, nil)
}
