package apple

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
)

// WDAClient uses a loopback WebDriverAgent. Set BundleID to negotiate a
// session on first use. With neither ID set, requests use direct routes.
type WDAClient struct {
	BaseURL, SessionID, BundleID string
	Client                       *http.Client
	// Screenshots are pixels, WebDriverAgent taps use logical points.
	// Scale is pixels per point. Zero derives it from the WebDriverAgent
	// source when a frame is captured or at the first remote input.
	Scale float64

	sessionMu  sync.Mutex
	stateless  bool
	clientOnce sync.Once
	httpClient *http.Client
}

var errNoInput = fmt.Errorf("the iOS Simulator has no UI channel: install baguette (brew install baguette) and create a new session, or set CLIVM_IOS_WDA_URL to a WebDriverAgent: %w", errors.ErrUnsupported)

type wdaResponse struct {
	Value     json.RawMessage
	SessionID string `json:"sessionId"`
	Status    int
}

func (r wdaResponse) sessionID() string {
	if r.SessionID != "" {
		return r.SessionID
	}
	var value struct {
		SessionID string `json:"sessionId"`
	}
	json.Unmarshal(r.Value, &value)
	return value.SessionID
}

// EnsureSession serializes negotiation only. Ordinary requests share the
// connection pool and can run concurrently after the handshake.
func (w *WDAClient) EnsureSession(ctx context.Context, bundleID string) error {
	if w == nil {
		return errNoInput
	}
	w.sessionMu.Lock()
	defer w.sessionMu.Unlock()
	if w.SessionID != "" || w.stateless {
		return nil
	}
	status, err := w.request(ctx, "GET", "/status", nil)
	if err != nil {
		return err
	}
	if id := status.sessionID(); id != "" {
		w.SessionID = id
		return nil
	}
	var value struct{ Ready *bool }
	if json.Unmarshal(status.Value, &value) == nil && value.Ready != nil && !*value.Ready {
		return errors.New("WebDriverAgent not ready")
	}
	caps := map[string]string{}
	if bundleID != "" {
		caps["bundleId"] = bundleID
	}
	session, err := w.request(ctx, "POST", "/session", map[string]any{
		"capabilities": map[string]any{"alwaysMatch": caps},
	})
	if errors.Is(err, errors.ErrUnsupported) {
		w.stateless = true
		return nil
	}
	if err != nil {
		return err
	}
	if w.SessionID = session.sessionID(); w.SessionID == "" {
		return errors.New("missing WDA sessionId")
	}
	return nil
}

func (w *WDAClient) call(ctx context.Context, method, path string, body any) (json.RawMessage, error) {
	if w == nil {
		return nil, errNoInput
	}
	var id string
	if path != "/status" && path != "/session" {
		if w.BundleID != "" {
			if err := w.EnsureSession(ctx, w.BundleID); err != nil {
				return nil, err
			}
		}
		w.sessionMu.Lock()
		id = w.SessionID
		w.sessionMu.Unlock()
		if id != "" {
			path = "/session/" + url.PathEscape(id) + path
		}
	}
	result, err := w.request(ctx, method, path, body)
	if err != nil && id != "" {
		var failure struct{ Error string }
		if result.Status == 6 || json.Unmarshal(result.Value, &failure) == nil && failure.Error == "invalid session id" {
			// Re-negotiate on the next request. Never replay an input action.
			w.sessionMu.Lock()
			if w.SessionID == id {
				w.SessionID = ""
			}
			w.sessionMu.Unlock()
		}
	}
	return result.Value, err
}

func (w *WDAClient) request(ctx context.Context, method, path string, body any) (wdaResponse, error) {
	var result wdaResponse
	u, err := url.Parse(w.BaseURL)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.User != nil {
		return result, fmt.Errorf("WebDriverAgent URL %q: expected http://127.0.0.1:<port>", w.BaseURL)
	}
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return result, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(w.BaseURL, "/")+path, reader)
	if err != nil {
		return result, err
	}
	req.Header.Set("Content-Type", "application/json")
	w.clientOnce.Do(func() {
		client := http.Client{Timeout: 10 * time.Second}
		if w.Client != nil {
			client = *w.Client
		}
		if client.Transport == nil {
			client.Transport = &http.Transport{IdleConnTimeout: 90 * time.Second, MaxIdleConnsPerHost: 4}
		}
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		w.httpClient = &client
	})
	resp, err := w.httpClient.Do(req)
	if err != nil {
		return result, err
	}
	defer resp.Body.Close()
	// Read through EOF so HTTP/1.1 connections are reusable.
	data, err := io.ReadAll(io.LimitReader(resp.Body, (16<<20)+1))
	if err != nil {
		return result, err
	}
	if len(data) > 16<<20 {
		return result, errors.New("oversized WDA response")
	}
	err = json.Unmarshal(data, &result)
	if path == "/session" && (resp.StatusCode == 404 || resp.StatusCode == 405 ||
		resp.StatusCode == 400 && string(result.Value) == `"unknownRoute"`) {
		return result, errors.ErrUnsupported
	}
	// Name the route and status: another service on the port answers with
	// a body such as "404 page not found", which is not WebDriverAgent JSON.
	if err != nil {
		return result, fmt.Errorf("WDA %s %s: %s, not a WebDriverAgent reply: %q", method, path, resp.Status, data[:min(len(data), 120)])
	}
	if resp.StatusCode/100 != 2 || result.Status != 0 {
		return result, fmt.Errorf("WDA %s %s: %s: %s", method, path, resp.Status, result.Value)
	}
	return result, nil
}

// WaitForWDA skips the initial boot barrier, which can precede installation of
// the app hosting the bridge. A launched app may still be starting its listener.
func (s *Simulator) WaitForWDA(ctx context.Context) error {
	pid := s.pid.Load()
	if s.WDA == nil || pid == 0 {
		return nil
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var last error
	for {
		value, err := s.WDA.call(ctx, "GET", "/status", nil)
		if err == nil {
			var status struct{ Ready bool }
			if err = json.Unmarshal(value, &status); err == nil && status.Ready {
				return nil
			} else if err == nil {
				err = fmt.Errorf("/status replied %s without ready=true", value)
			}
		}
		// A request cut short by the deadline says nothing about the bridge.
		if ctx.Err() == nil {
			last = err
		}
		select {
		case <-ctx.Done():
			detail := "no request finished"
			if last != nil {
				detail = "last error: " + last.Error()
			}
			return fmt.Errorf("WebDriverAgent at %s not ready after %s: %w, %s\nhint: check that CLIVM_IOS_WDA_URL points at the WebDriverAgent or in-app bridge for this simulator and that it listens once the app (pid %d) starts",
				s.WDA.BaseURL, time.Since(start).Round(100*time.Millisecond), ctx.Err(), detail, pid)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

type wdaNode struct {
	p.UINode
	parent *wdaNode
}

func (n *wdaNode) matches(t p.Selector) bool {
	if t.Ref != "" && t.Ref != n.Ref || t.Name != "" && t.Name != n.Name ||
		t.Role != "" && t.Role != n.Role || !strings.HasSuffix(n.TestID, t.TestID) {
		return false
	}
	if f := t.Fingerprint; f != nil && (f.Label != "" && f.Label != n.Name ||
		f.Role != "" && f.Role != n.Role || f.TestID != "" && f.TestID != n.TestID ||
		f.ParentItem != "" && f.ParentItem != n.ParentItem) {
		return false
	}
	if t.Within == nil {
		return true
	}
	for parent := n.parent; parent != nil; parent = parent.parent {
		if parent.matches(*t.Within) {
			return true
		}
	}
	return false
}

func (s *Simulator) source(ctx context.Context) ([]*wdaNode, uint64, error) {
	if s.Baguette != nil {
		return s.Baguette.source(ctx, s.AppID)
	}
	value, err := s.WDA.call(ctx, "GET", "/source?format=xml", nil)
	if err != nil {
		return nil, 0, err
	}
	var source string
	if err = json.Unmarshal(value, &source); err != nil {
		return nil, 0, err
	}
	hash := fnv.New64a()
	hash.Write([]byte(source))
	rev := hash.Sum64()
	var nodes []*wdaNode
	// Anonymous wrappers occupy XML depth without consuming a public ref.
	stack := []*wdaNode{nil}
	d := xml.NewDecoder(strings.NewReader(source))
	for {
		token, err := d.Token()
		if err == io.EOF {
			return nodes, rev, nil
		}
		if err != nil {
			return nil, 0, err
		}
		if _, ok := token.(xml.EndElement); ok {
			stack = stack[:len(stack)-1]
			continue
		}
		tag, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		attrs := make(map[string]string)
		for _, a := range tag.Attr {
			attrs[a.Name.Local] = a.Value
		}
		if attrs["visible"] == "false" {
			if err = d.Skip(); err != nil {
				return nil, 0, err
			}
			continue
		}
		role := strings.ToLower(strings.TrimPrefix(tag.Name.Local, "XCUIElementType"))
		switch role {
		case "textfield", "securetextfield", "textview", "searchfield":
			role = "textbox"
		}
		parent := stack[len(stack)-1]
		n := &wdaNode{parent: parent}
		n.Role, n.Name, n.TestID, n.Value = role, attrs["label"], attrs["name"], attrs["value"]
		n.Enabled, n.Focused, n.WindowID = attrs["enabled"] == "true", attrs["focused"] == "true", s.AppID
		if n.Name == "" {
			n.Name = n.TestID
		}
		switch role {
		case "button", "textbox", "switch", "cell", "link", "scrollview":
			n.Interactive = true
		}
		if n.Name == "" && n.Value == "" && !n.Interactive {
			stack = append(stack, parent)
			continue
		}
		if parent != nil {
			n.ParentItem = parent.TestID
			if n.ParentItem == "" {
				n.ParentItem = parent.Name
			}
			if n.ParentItem == "" {
				n.ParentItem = parent.Ref
			}
		}
		n.Bounds.X, _ = strconv.Atoi(attrs["x"])
		n.Bounds.Y, _ = strconv.Atoi(attrs["y"])
		n.Bounds.W, _ = strconv.Atoi(attrs["width"])
		n.Bounds.H, _ = strconv.Atoi(attrs["height"])
		n.Ref = "@e" + strconv.Itoa(len(nodes)+1)
		hash.Reset()
		fmt.Fprint(hash, n.UINode)
		n.SubtreeRevision = hash.Sum64()
		nodes = append(nodes, n)
		stack = append(stack, n)
	}
}

func (s *Simulator) InspectUI(ctx context.Context, epoch uint64, q p.UIQuery) (*p.UISnapshot, error) {
	nodes, rev, err := s.source(ctx)
	if err != nil {
		return nil, err
	}
	return snapshotOf(nodes, rev, s.AppID, epoch, q), nil
}

// snapshotOf selects the elements that q asks for.
func snapshotOf(nodes []*wdaNode, rev uint64, app string, epoch uint64, q p.UIQuery) *p.UISnapshot {
	tree := &p.UISnapshot{Epoch: epoch, Revision: rev, FocusedWindow: app, TotalNodes: len(nodes)}
	find := strings.ToLower(q.FindText)
	for _, n := range nodes {
		if q.Interactive && !n.Interactive || rev == q.SinceRev {
			continue
		}
		if q.WithinRef != "" {
			ancestor := n
			for ancestor != nil && ancestor.Ref != q.WithinRef {
				ancestor = ancestor.parent
			}
			if ancestor == nil {
				continue
			}
		}
		if find != "" && !strings.Contains(strings.ToLower(strings.Join([]string{n.Name, n.TestID, n.Value, n.Role}, "\n")), find) {
			continue
		}
		if q.TokenBudget > 0 && (len(tree.Nodes)+1)*32 > q.TokenBudget {
			tree.Truncated = true
			break
		}
		tree.Nodes = append(tree.Nodes, n.UINode)
	}
	tree.ReturnedNodes = len(tree.Nodes)
	return tree
}

func (w *WDAClient) tap(ctx context.Context, x, y float64) error {
	_, err := w.call(ctx, "POST", "/wda/tap/0", map[string]float64{"x": x, "y": y})
	return err
}

func (w *WDAClient) drag(ctx context.Context, x1, y1, x2, y2 float64) error {
	_, err := w.call(ctx, "POST", "/wda/dragfromtoforduration", map[string]float64{
		"fromX": x1, "fromY": y1, "toX": x2, "toY": y2, "duration": 0.35,
	})
	return err
}

func (w *WDAClient) typeText(ctx context.Context, text string) error {
	_, err := w.call(ctx, "POST", "/wda/keys", map[string][]string{"value": strings.Split(text, "")})
	return err
}

func (w *WDAClient) key(ctx context.Context, key string) error {
	switch strings.ToLower(key) {
	case "":
		return errors.New("missing key")
	case "enter", "return", "\r":
		key = "\n"
	case "back":
		key = "Back"
	case "escape", "esc":
		key = "Escape"
	}
	_, err := w.call(ctx, "POST", "/wda/keys", map[string][]string{"value": {key}})
	return err
}

// simInput touches the guest. Coordinates are points.
type simInput interface {
	tap(ctx context.Context, x, y float64) error
	drag(ctx context.Context, x1, y1, x2, y2 float64) error
	typeText(ctx context.Context, text string) error
	key(ctx context.Context, name string) error
}

func (s *Simulator) input() (simInput, p.InputMethod) {
	if s.Baguette != nil {
		return s.Baguette, p.InputPhysical
	}
	return s.WDA, p.InputAccessibility
}

func (s *Simulator) PerformAction(ctx context.Context, epoch uint64, r p.ActionRequest) (p.ExecutionReport, error) {
	input, method := s.input()
	read := s.source
	if s.Baguette != nil {
		read = func(ctx context.Context) ([]*wdaNode, uint64, error) { return s.Baguette.recent(ctx, s.AppID) }
	}
	launch := func(ctx context.Context, app string) error {
		_, err := s.LaunchApp(ctx, cmp.Or(app, s.AppID))
		return err
	}
	return perform(ctx, epoch, r, input, method, read, launch)
}

// perform finds the target among the elements that read returns and touches
// it. launch gets an empty name for the app of the session.
func perform(ctx context.Context, epoch uint64, r p.ActionRequest, input simInput, method p.InputMethod,
	read func(context.Context) ([]*wdaNode, uint64, error), launch func(context.Context, string) error) (p.ExecutionReport, error) {
	report := p.ExecutionReport{Status: p.ExecFailed, InputMethod: method}
	if r.Epoch != 0 && r.Epoch != epoch {
		report.Status = p.ExecStaleRef
		return report, nil
	}
	if r.Target != (p.Selector{}) && r.Kind != p.ActionLaunch && r.Kind != p.ActionKey {
		nodes, _, err := read(ctx)
		if err != nil {
			return report, err
		}
		var matches, suffixes []*wdaNode
		for _, n := range nodes {
			if !n.matches(r.Target) {
				continue
			}
			if r.Target.TestID != "" && n.TestID != r.Target.TestID {
				suffixes = append(suffixes, n)
			} else {
				matches = append(matches, n)
			}
		}
		if len(matches) == 0 {
			matches = suffixes
		}
		if len(matches) > 1 {
			report.Status = p.ExecAmbiguousTarget
			return report, nil
		}
		if len(matches) == 0 {
			report.Status = p.ExecStaleRef
			return report, nil
		}
		match := matches[0]
		b := match.Bounds
		if !match.Enabled || b.W <= 0 || b.H <= 0 {
			report.Status = p.ExecBlocked
			return report, nil
		}
		if r.From == nil || r.Kind == p.ActionTap {
			r.From = &p.Rect{X: b.X + b.W/2, Y: b.Y + b.H/2}
		}
	}
	var err error
	switch r.Kind {
	case p.ActionLaunch:
		err = launch(ctx, cmp.Or(r.Text, r.Target.Name))
	case p.ActionSwipe, p.ActionScroll:
		if r.From == nil || r.To == nil {
			return report, errors.New("missing drag endpoints")
		}
		err = input.drag(ctx, float64(r.From.X), float64(r.From.Y), float64(r.To.X), float64(r.To.Y))
	case p.ActionTap, p.ActionType:
		if r.From != nil {
			if err = input.tap(ctx, float64(r.From.X), float64(r.From.Y)); err != nil {
				return report, err
			}
		} else if r.Kind == p.ActionTap {
			return report, errors.New("missing tap target")
		}
		if r.Kind == p.ActionType {
			err = input.typeText(ctx, r.Text)
		}
	case p.ActionKey:
		err = input.key(ctx, r.Key)
	default:
		return report, errors.ErrUnsupported
	}
	if err == nil {
		report.Status = p.ExecApplied
	}
	return report, err
}

// knownScale returns screenshot pixels per WebDriverAgent point, or 0 before
// screenScale has derived it.
func (s *Simulator) knownScale() float64 {
	if s.WDA != nil && s.WDA.Scale > 0 {
		return s.WDA.Scale
	}
	return math.Float64frombits(s.scale.Load())
}

// screenScale derives pixels per point once from the screenshot size and
// the size of the root element of the WebDriverAgent source, which both WDA
// and the in-app bridge report in points. Orientation does not matter.
func (s *Simulator) screenScale(ctx context.Context) (float64, error) {
	if scale := s.knownScale(); scale > 0 {
		return scale, nil
	}
	if s.Baguette != nil {
		size, err := s.Baguette.size(ctx)
		if err != nil {
			return 0, fmt.Errorf("screen scale: %w", err)
		}
		s.scale.Store(math.Float64bits(size.scale()))
		return size.scale(), nil
	}
	if s.WDA == nil {
		return 0, errNoInput
	}
	if s.frameSize.Load() == 0 {
		if _, err := s.CaptureFrame(ctx, 0); err != nil {
			return 0, fmt.Errorf("screen scale: %w", err)
		}
		if scale := s.knownScale(); scale > 0 {
			return scale, nil
		}
	}
	size := s.frameSize.Load()
	value, err := s.WDA.call(ctx, "GET", "/source?format=xml", nil)
	if err != nil {
		return 0, fmt.Errorf("screen scale: %w", err)
	}
	return s.storeScale(value, float64(size>>32), float64(uint32(size)))
}

const (
	// The in-app bridge returns its source in milliseconds. A slower
	// WebDriverAgent finishes the probe in the background.
	scaleProbeWait    = 300 * time.Millisecond
	scaleProbeTimeout = 10 * time.Second
)

// frameScale returns the pixels per point of a frame, or 1 while unknown.
// Share viewers convert their first gesture with it, so derive it from the
// first frame rather than at the first remote input. Only the frame that
// starts a probe waits for it, and at most scaleProbeWait. A failed probe,
// for example while the app hosting the bridge is not running, is retried
// with backoff, or at once after the app is launched.
func (s *Simulator) frameScale(ctx context.Context, width, height int) float64 {
	if scale := s.knownScale(); scale > 0 || s.WDA == nil && s.Baguette == nil {
		return max(scale, 1)
	}
	s.scaleMu.Lock()
	start := !s.scaleProbing && !time.Now().Before(s.scaleRetry)
	if start {
		s.scaleProbing = true
	}
	s.scaleMu.Unlock()
	if !start {
		return 1
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		probe, cancel := context.WithTimeout(context.WithoutCancel(ctx), scaleProbeTimeout)
		defer cancel()
		var reply wdaResponse
		var err error
		// Without a session: negotiating one with a bundle ID can launch the
		// app, which a screenshot must not do.
		if s.Baguette != nil {
			_, err = s.screenScale(probe)
		} else if reply, err = s.WDA.request(probe, "GET", "/source?format=xml", nil); err == nil {
			_, err = s.storeScale(reply.Value, float64(width), float64(height))
		}
		s.scaleMu.Lock()
		defer s.scaleMu.Unlock()
		s.scaleProbing = false
		if err != nil {
			s.scaleBackoff = min(max(2*s.scaleBackoff, time.Second), time.Minute)
			s.scaleRetry = time.Now().Add(s.scaleBackoff)
		}
	}()
	wait := time.NewTimer(scaleProbeWait)
	defer wait.Stop()
	select {
	case <-done:
	case <-wait.C:
	case <-ctx.Done():
	}
	return max(s.knownScale(), 1)
}

// storeScale caches the scale for a pw x ph pixel screenshot and the root
// element of a WebDriverAgent source.
func (s *Simulator) storeScale(value json.RawMessage, pw, ph float64) (float64, error) {
	var source string
	if err := json.Unmarshal(value, &source); err != nil {
		return 0, fmt.Errorf("screen scale: %w", err)
	}
	var w, h float64
	for d := xml.NewDecoder(strings.NewReader(source)); ; {
		token, err := d.Token()
		if err != nil {
			return 0, fmt.Errorf("screen scale: no root element in WebDriverAgent source: %w", err)
		}
		if root, ok := token.(xml.StartElement); ok {
			for _, a := range root.Attr {
				switch a.Name.Local {
				case "width":
					w, _ = strconv.ParseFloat(a.Value, 64)
				case "height":
					h, _ = strconv.ParseFloat(a.Value, 64)
				}
			}
			break
		}
	}
	scale := max(pw, ph) / max(w, h)
	// A root that does not cover the screen, such as a split-view window,
	// would give a wrong scale. Refuse rather than tap the wrong place.
	if min(w, h) <= 0 || scale < 1 || scale > 4 || math.Abs(max(pw, ph)/min(pw, ph)-max(w, h)/min(w, h)) > 0.02*max(w, h)/min(w, h) {
		return 0, fmt.Errorf("screen scale: %gx%g point root does not match the %gx%g pixel screenshot", w, h, pw, ph)
	}
	s.scale.Store(math.Float64bits(scale))
	return scale, nil
}

func (s *Simulator) InjectRemoteInput(ctx context.Context, ev p.RemoteInputEvent) error {
	// Viewers send screenshot pixels. WebDriverAgent expects points.
	scale := 1.0
	switch ev.Kind {
	case "pointer_up", "tap", "wheel":
		var err error
		if scale, err = s.screenScale(ctx); err != nil {
			return err
		}
	}
	r, err := remoteAction(&s.gesture, ev, scale)
	if err != nil || r == nil {
		return err
	}
	_, err = s.PerformAction(ctx, 0, *r)
	return err
}

// remoteAction turns the events of a share viewer into actions, for a device
// that takes no single touches. It returns nil for an event that only becomes
// one with a later event.
func remoteAction(gesture *adapters.Gesture, ev p.RemoteInputEvent, scale float64) (*p.ActionRequest, error) {
	point := func(x, y int) *p.Rect {
		return &p.Rect{X: int(float64(x) / scale), Y: int(float64(y) / scale)}
	}
	var r p.ActionRequest
	switch ev.Kind {
	case "pointer_up", "tap":
		r.Kind, r.From = p.ActionTap, point(ev.X, ev.Y)
		if x, y, drag := gesture.Pointer(ev); drag {
			r.Kind, r.From, r.To = p.ActionSwipe, point(x, y), point(ev.X, ev.Y)
		}
	case "pointer_down":
		gesture.Pointer(ev)
		return nil, nil
	case "pointer_move":
		return nil, nil
	case "text":
		r.Kind, r.Text = p.ActionType, ev.Text
	case "key":
		r.Kind, r.Key = p.ActionKey, ev.Key
	case "wheel":
		r.Kind, r.From, r.To = p.ActionSwipe, point(ev.X, ev.Y), point(ev.X-ev.DeltaX, ev.Y-ev.DeltaY)
	default:
		return nil, errors.ErrUnsupported
	}
	return &r, nil
}
