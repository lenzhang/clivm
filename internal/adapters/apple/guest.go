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
	"time"

	p "clivm/internal/protocol"
)

// GuestBridge speaks HTTP over the per-VM socket supplied by the VZ runner.
// Dial is bound to that VM's virtio socket port. No host HID fallback exists.
type GuestBridge struct {
	Dial func(context.Context) (net.Conn, error)
}

func (g GuestBridge) Call(ctx context.Context, method, path string, input, output any) error {
	if g.Dial == nil {
		return errors.New("missing VZ guest vsock dialer")
	}
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return g.Dial(ctx) }}
	client := http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://guest"+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("guest %s: %s", path, resp.Status)
	}
	if output == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(output)
}

type AXNode struct {
	Role     string                          `json:"role"`
	Title    string                          `json:"title"`
	Value    any                             `json:"value"`
	Enabled  bool                            `json:"enabled"`
	Focused  bool                            `json:"focused"`
	Position struct{ X, Y float64 }          `json:"position"`
	Size     struct{ Width, Height float64 } `json:"size"`
	Children []AXNode                        `json:"children"`
}

func (g GuestBridge) Tree(ctx context.Context, pid int) (AXNode, error) {
	var tree AXNode
	if pid <= 0 {
		return tree, errors.New("invalid guest PID")
	}
	err := g.Call(ctx, "GET", "/tree?pid="+strconv.Itoa(pid), nil, &tree)
	return tree, err
}

func (g GuestBridge) CaptureFrame(ctx context.Context, epoch uint64) (*p.FramePacket, error) {
	var frame p.FramePacket
	if err := g.Call(ctx, "GET", "/frame?epoch="+strconv.FormatUint(epoch, 10), nil, &frame); err != nil {
		return nil, err
	}
	if frame.Epoch != epoch || len(frame.Data) == 0 {
		return nil, errors.New("invalid guest frame")
	}
	return &frame, nil
}

func (g GuestBridge) InjectRemoteInput(ctx context.Context, event p.RemoteInputEvent) error {
	return g.Call(ctx, "POST", "/input", event, nil)
}
