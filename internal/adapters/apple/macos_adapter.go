package apple

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
)

// MacOSGuestAdapter implements adapters.DeviceAdapter over the guest
// helper's HTTP service, reached through a VM-bound socket.
type MacOSGuestAdapter struct {
	bridge GuestBridge
	appID  string
	// Display reads the VM display from the host. The guest's own
	// ScreenCaptureKit capture is the fallback.
	Display func(ctx context.Context) (data []byte, width, height int, err error)

	// mu serializes tree reads and actions, which share revisions and refs.
	mu       sync.Mutex
	revision uint64
	refBase  uint64
	refEnd   uint64
	hash     [32]byte
	epoch    uint64
	frame    atomic.Uint64

	// state guards what deploys, launches and captures update, which also
	// run while mu is held.
	state sync.Mutex
	pid   int
	scale float64
}

var _ adapters.DeviceAdapter = (*MacOSGuestAdapter)(nil)

func NewMacOSGuestAdapter(bridge GuestBridge, appID string) *MacOSGuestAdapter {
	return &MacOSGuestAdapter{bridge: bridge, appID: appID}
}

func (*MacOSGuestAdapter) Name() string { return "macos-guest" }

func (m *MacOSGuestAdapter) Capabilities(context.Context) map[string]p.CapabilityDescriptor {
	frame := "ScreenCaptureKit"
	if m.Display != nil {
		frame = "VZ display"
	}
	return map[string]p.CapabilityDescriptor{
		"ui.tree":   {Status: p.CapAvailable, Source: "AXUIElement"},
		"ui.act":    {Status: p.CapAvailable, Source: "CGEvent"},
		"ui.frame":  {Status: p.CapAvailable, Source: frame},
		"state.fs":  {Status: p.CapConditional, Scope: "target_app"},
		"proc.info": {Status: p.CapAvailable, Source: "macos-helper"},
	}
}

// DeployApp sends an .app bundle on the host to the guest as a tar stream.
// The guest installs it in /Applications and starts it. A path the host
// does not have names one in the guest, such as a shared folder, and an
// empty path restarts the installed app.
func (m *MacOSGuestAdapter) DeployApp(ctx context.Context, artifactPath string, mode p.DeployMode) (adapters.DeployReport, error) {
	var rep adapters.DeployReport
	if mode == "" {
		mode = p.DeployUpgrade
	}
	st, err := os.Stat(artifactPath)
	if artifactPath == "" || errors.Is(err, fs.ErrNotExist) {
		err = m.bridge.Call(ctx, "POST", "/deploy", map[string]any{"app_id": m.appID, "artifact_path": artifactPath, "mode": mode}, &rep)
		if err == nil {
			m.state.Lock()
			m.pid = rep.PID
			m.state.Unlock()
		}
		return rep, err
	}
	if err != nil {
		return rep, err
	}
	if !st.IsDir() || !strings.EqualFold(filepath.Ext(artifactPath), ".app") {
		return rep, fmt.Errorf("macOS deploy expects an .app bundle directory, got %s", artifactPath)
	}
	archive, err := os.CreateTemp("", "clivm-app-*.tar")
	if err != nil {
		return rep, err
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	if err := writeAppTar(archive, artifactPath); err != nil {
		return rep, fmt.Errorf("pack %s: %w", artifactPath, err)
	}
	size, err := archive.Seek(0, io.SeekCurrent)
	if err != nil {
		return rep, err
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return rep, err
	}
	headers := map[string]string{"Content-Type": "application/x-tar", "X-Clivm-App-Id": m.appID, "X-Clivm-Mode": string(mode)}
	if err := m.bridge.Upload(ctx, "/deploy", headers, archive, size, &rep); err != nil {
		return rep, err
	}
	m.state.Lock()
	m.pid = rep.PID
	if m.appID == "" {
		m.appID = rep.AppID
	}
	m.state.Unlock()
	return rep, nil
}

// writeAppTar archives dir under its own name, keeping symlinks such as a
// framework's Versions/Current.
func writeAppTar(w io.Writer, dir string) error {
	tw := tar.NewWriter(w)
	base := filepath.Dir(dir)
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		link := ""
		if info.Mode()&fs.ModeSymlink != 0 {
			if link, err = os.Readlink(path); err != nil {
				return err
			}
		}
		header, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(base, path)
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(rel)
		if info.IsDir() {
			header.Name += "/"
		}
		header.Uname, header.Gname = "", ""
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

func (m *MacOSGuestAdapter) LaunchApp(ctx context.Context, appID string) (int, error) {
	var reply struct {
		PID int `json:"pid"`
	}
	if err := m.bridge.Call(ctx, "POST", "/launch", map[string]any{"app_id": appID}, &reply); err != nil {
		return 0, err
	}
	m.state.Lock()
	m.pid = reply.PID
	m.state.Unlock()
	return reply.PID, nil
}

func (m *MacOSGuestAdapter) StopApp(ctx context.Context, appID string) error {
	err := m.bridge.Call(ctx, "POST", "/stop", map[string]any{"app_id": appID}, nil)
	if err == nil {
		m.state.Lock()
		m.pid = 0
		m.state.Unlock()
	}
	return err
}

// mainPID returns the app's running main process, asking the guest each
// time so a relaunch is followed. A helper without /proc leaves the PID
// that the last deploy or launch reported.
func (m *MacOSGuestAdapter) mainPID(ctx context.Context) (int, error) {
	m.state.Lock()
	last := m.pid
	m.state.Unlock()
	if m.appID == "" {
		if last > 0 {
			return last, nil
		}
		return 0, errors.New("no macOS app to inspect: start the session with --app-id")
	}
	group, err := m.ProcessGroup(ctx, m.appID)
	var status *GuestStatusError
	if errors.As(err, &status) && (status.Code == http.StatusNotFound || status.Code == http.StatusMethodNotAllowed) && last > 0 {
		return last, nil
	}
	if err != nil {
		return 0, fmt.Errorf("discover macOS app PID: %w", err)
	}
	pid := 0
	for _, member := range group.Members {
		if member.Role == "main" && member.Running && member.PID > 0 {
			pid = member.PID
			break
		}
	}
	m.state.Lock()
	m.pid = pid
	m.state.Unlock()
	if pid == 0 {
		return 0, fmt.Errorf("%s is not running in the guest; launch it with clivm act launch", m.appID)
	}
	return pid, nil
}

// systemDialogs are processes whose windows block the app: permission
// prompts, password requests and Gatekeeper.
var systemDialogs = map[string]bool{
	"com.apple.UserNotificationCenter": true, "com.apple.SecurityAgent": true,
	"com.apple.coreservices.uiagent": true, "com.apple.CoreServicesUIAgent": true,
	"com.apple.universalaccessAuthWarn": true, "com.apple.accessibility.universalAccessAuthWarn": true,
}

func (m *MacOSGuestAdapter) inspect(ctx context.Context, epoch uint64, q p.UIQuery) (*p.UISnapshot, []flatNode, error) {
	pid, err := m.mainPID(ctx)
	if err != nil {
		return nil, nil, err
	}
	root, err := m.bridge.Tree(ctx, pid)
	if err != nil {
		return nil, nil, err
	}
	data, _ := json.Marshal(root)
	if hash := sha256.Sum256(data); hash != m.hash || epoch != m.epoch {
		m.revision++
		m.refBase = m.refEnd
		m.hash, m.epoch = hash, epoch
	}
	s := &p.UISnapshot{Epoch: epoch, Revision: m.revision, FocusedWindow: firstText(root.FocusedWindow, root.Title)}
	nodes := flattenAX(root, q, s, m.refBase, m.displayScale(ctx))
	m.refEnd = m.refBase + uint64(s.TotalNodes)
	var front struct {
		PID   int    `json:"pid"`
		AppID string `json:"app_id"`
		Name  string `json:"name"`
	}
	if err := m.bridge.Call(ctx, "GET", "/frontmost", nil, &front); err == nil && front.PID != pid && systemDialogs[front.AppID] {
		s.SystemModal = &p.SystemModal{Status: p.OverlayBlockingInteractable, Title: front.Name,
			Message: fmt.Sprintf("%s (%s) is in front of the app; answer it with a coordinate tap or a key", front.Name, front.AppID)}
	}
	return s, nodes, nil
}

func (m *MacOSGuestAdapter) InspectUI(ctx context.Context, epoch uint64, query p.UIQuery) (*p.UISnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, _, err := m.inspect(ctx, epoch, query)
	return s, err
}

func firstText(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

var interactiveRoles = map[string]bool{
	"AXButton": true, "AXCheckBox": true, "AXRadioButton": true, "AXTextField": true, "AXTextArea": true,
	"AXSecureTextField": true, "AXComboBox": true, "AXPopUpButton": true, "AXMenuButton": true, "AXMenuItem": true,
	"AXMenuBarItem": true, "AXLink": true, "AXSlider": true, "AXIncrementor": true, "AXDisclosureTriangle": true,
	"AXCell": true, "AXRow": true, "AXTab": true, "AXSearchField": true, "AXColorWell": true, "AXSwitch": true,
	"AXStepper": true, "AXDateField": true, "AXSegmentedControl": true, "AXDockItem": true,
}

func axUINode(n AXNode, ref string, rev uint64, scale float64) p.UINode {
	if scale <= 0 {
		scale = 1
	}
	px := func(v float64) int { return int(math.Round(v * scale)) }
	val := ""
	if n.Value != nil {
		val = fmt.Sprint(n.Value)
	}
	return p.UINode{
		Ref:             ref,
		WindowID:        "macos-app",
		SubtreeRevision: rev,
		Role:            n.Role,
		Name:            firstText(n.Title, n.Description, n.Placeholder),
		Value:           val,
		TestID:          n.Identifier,
		Bounds:          p.Rect{X: px(n.Position.X), Y: px(n.Position.Y), W: px(n.Size.Width), H: px(n.Size.Height)},
		Enabled:         n.Enabled,
		Focused:         n.Focused,
		Interactive:     n.Enabled && (interactiveRoles[n.Role] || interactiveRoles[n.Subrole]),
	}
}

// flatNode is one node of the full tree with its ancestors' refs, which
// selectors with Within need.
type flatNode struct {
	p.UINode
	ancestors []string
}

// flattenAX lists the tree in full-tree order. Bounds come in points and
// leave in frame pixels, the space of screenshots and coordinate actions.
func flattenAX(root AXNode, q p.UIQuery, s *p.UISnapshot, base uint64, scale float64) []flatNode {
	const tokensPerNode = 32
	find := strings.ToLower(q.FindText)
	matches := func(n p.UINode) bool {
		return find == "" || strings.Contains(strings.ToLower(n.Name), find) ||
			strings.Contains(strings.ToLower(n.Value), find) || strings.Contains(strings.ToLower(n.Role), find)
	}
	var all []flatNode
	var visit func(AXNode, bool, []string)
	visit = func(n AXNode, within bool, ancestors []string) {
		// Assign refs in full-tree order, even outside the requested subtree.
		s.TotalNodes++
		ref := "@e" + strconv.FormatUint(base+uint64(s.TotalNodes), 10)
		within = within || ref == q.WithinRef
		node := axUINode(n, ref, s.Revision, scale)
		all = append(all, flatNode{node, ancestors})
		if within && !s.Truncated {
			if (!q.Interactive || node.Interactive) && matches(node) {
				if q.TokenBudget > 0 && (len(s.Nodes)+1)*tokensPerNode > q.TokenBudget {
					s.Truncated = true
				} else {
					s.Nodes = append(s.Nodes, node)
				}
			}
		}
		next := append(ancestors[:len(ancestors):len(ancestors)], ref)
		for _, ch := range n.Children {
			visit(ch, within, next)
		}
	}
	visit(root, q.WithinRef == "", nil)
	s.ReturnedNodes = len(s.Nodes)
	return all
}

func anySelected(nodes []flatNode, t p.Selector) bool {
	for _, n := range nodes {
		if selected(n, t) {
			return true
		}
	}
	return false
}

func selected(n flatNode, t p.Selector) bool {
	fp := p.NodeFingerprint{Role: n.Role, Label: n.Name, TestID: n.TestID, ParentItem: n.ParentItem}
	return (t.Ref == "" || n.Ref == t.Ref) && (t.TestID == "" || n.TestID == t.TestID) &&
		(t.Role == "" || n.Role == t.Role) && (t.Name == "" || n.Name == t.Name) &&
		(t.Fingerprint == nil || fp == *t.Fingerprint)
}

func (m *MacOSGuestAdapter) PerformAction(ctx context.Context, epoch uint64, r p.ActionRequest) (rep p.ExecutionReport, err error) {
	start := time.Now()
	rep.Status = p.ExecFailed
	rep.InputMethod = p.InputPhysical
	defer func() {
		rep.DurationMS = time.Since(start).Milliseconds()
		if err != nil {
			rep.Error = err.Error()
		}
	}()
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.Epoch != 0 && epoch != r.Epoch {
		rep.Status = p.ExecStaleRef
		return rep, nil
	}
	if r.Kind == p.ActionLaunch {
		_, err = m.LaunchApp(ctx, firstText(r.Text, m.appID))
		if err == nil {
			rep.Status = p.ExecApplied
		}
		return rep, err
	}
	if r.Target != (p.Selector{}) {
		old := m.revision
		s, nodes, e := m.inspect(ctx, epoch, p.UIQuery{})
		if e != nil {
			return rep, e
		}
		// An app's accessibility tree can miss nodes for a moment, right
		// after launch or while a window lays out. A selector without refs
		// that finds nothing looks again for up to a second.
		for wait := 0; r.Target.Ref == "" && r.Target.Within == nil && wait < 4 && !anySelected(nodes, r.Target); wait++ {
			select {
			case <-ctx.Done():
				return rep, ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
			if s, nodes, e = m.inspect(ctx, epoch, p.UIQuery{}); e != nil {
				return rep, e
			}
		}
		candidates := nodes
		if r.Target.Within != nil {
			var scope []flatNode
			for _, n := range nodes {
				if selected(n, *r.Target.Within) {
					scope = append(scope, n)
				}
			}
			if len(scope) != 1 {
				rep.Status = p.ExecAmbiguousTarget
				return rep, nil
			}
			candidates = nil
			for _, n := range nodes {
				for _, a := range n.ancestors {
					if a == scope[0].Ref {
						candidates = append(candidates, n)
						break
					}
				}
			}
		}
		var matches []flatNode
		for _, n := range candidates {
			if selected(n, r.Target) {
				matches = append(matches, n)
			}
		}
		moved := s.Revision != old
		if moved && r.Target.Ref != "" && r.Target.Fingerprint != nil && r.Target.Within == nil {
			// The tree changed after the engine resolved the target, often
			// elsewhere: an overlay scroll bar fading, a label updating.
			// Refs are numbered per revision, so find the same element by
			// what it is. Only a unique match counts.
			t := r.Target
			t.Ref = ""
			matches = nil
			for _, n := range candidates {
				if selected(n, t) {
					matches = append(matches, n)
				}
			}
			if len(matches) != 1 {
				rep.Status = p.ExecStaleRef
				return rep, nil
			}
			moved = false
		}
		if len(matches) == 0 || ((r.Target.Ref != "" || r.Target.Within != nil) && moved) {
			rep.Status = p.ExecStaleRef
			return rep, nil
		}
		if len(matches) > 1 {
			rep.Status = p.ExecAmbiguousTarget
			return rep, nil
		}
		b := matches[0].Bounds
		if !matches[0].Enabled || b.W <= 0 || b.H <= 0 {
			rep.Status = p.ExecBlocked
			return rep, nil
		}
		r.From = &p.Rect{X: b.X + b.W/2, Y: b.Y + b.H/2}
	}
	switch r.Kind {
	case p.ActionTap, p.ActionSwipe, p.ActionScroll:
		if r.From == nil || (r.Kind == p.ActionSwipe || r.Kind == p.ActionScroll) && r.To == nil {
			return rep, errors.New("missing coordinates")
		}
	case p.ActionKey, p.ActionType:
	default:
		return rep, errors.ErrUnsupported
	}
	// Coordinates arrive in frame pixels. The guest takes points.
	if scale := m.displayScale(ctx); scale > 1 {
		points := func(px *p.Rect) *p.Rect {
			if px == nil {
				return nil
			}
			at := func(v int) int { return int(math.Round(float64(v) / scale)) }
			return &p.Rect{X: at(px.X), Y: at(px.Y), W: at(px.W), H: at(px.H)}
		}
		r.From, r.To = points(r.From), points(r.To)
	}
	var applied struct {
		InputMethod p.InputMethod `json:"input_method"`
	}
	if e := m.bridge.Call(ctx, "POST", "/input", map[string]any{"action": r}, &applied); e != nil {
		var status *GuestStatusError
		if errors.As(e, &status) && status.Code == 503 {
			rep.Status = p.ExecBlocked
			rep.Error = e.Error()
			return rep, nil
		}
		rep.Status = p.ExecOutcomeUnknown
		return rep, e
	}
	if applied.InputMethod != "" {
		rep.InputMethod = applied.InputMethod
	}
	rep.Status = p.ExecApplied
	return rep, nil
}

// displayScale is the guest's backing scale: frames are in pixels, the
// guest's input and accessibility tree in points.
func (m *MacOSGuestAdapter) displayScale(ctx context.Context) float64 {
	m.state.Lock()
	scale := m.scale
	m.state.Unlock()
	if scale > 0 {
		return scale
	}
	var info struct {
		Scale float64 `json:"scale"`
	}
	if err := m.bridge.Call(ctx, "GET", "/version", nil, &info); err != nil || info.Scale <= 0 {
		return 1
	}
	m.state.Lock()
	m.scale = info.Scale
	m.state.Unlock()
	return info.Scale
}

func (m *MacOSGuestAdapter) CaptureFrame(ctx context.Context, epoch uint64) (*p.FramePacket, error) {
	if m.Display != nil {
		data, w, h, err := m.Display(ctx)
		if err == nil {
			if w == 0 || h == 0 {
				if cfg, err := png.DecodeConfig(bytes.NewReader(data)); err == nil {
					w, h = cfg.Width, cfg.Height
				}
			}
			return &p.FramePacket{Epoch: epoch, FrameID: m.frame.Add(1), Format: "png", Width: w, Height: h,
				Scale: m.displayScale(ctx), Data: data, Captured: time.Now()}, nil
		}
		if !errors.Is(err, errors.ErrUnsupported) {
			return nil, err
		}
	}
	frame, err := m.bridge.CaptureFrame(ctx, epoch)
	if err == nil {
		frame.FrameID = m.frame.Add(1)
	}
	return frame, err
}

// InjectRemoteInput takes share viewer coordinates in frame pixels.
func (m *MacOSGuestAdapter) InjectRemoteInput(ctx context.Context, ev p.RemoteInputEvent) error {
	if scale := m.displayScale(ctx); scale > 1 {
		ev.X = int(float64(ev.X) / scale)
		ev.Y = int(float64(ev.Y) / scale)
	}
	return m.bridge.InjectRemoteInput(ctx, ev)
}

func (m *MacOSGuestAdapter) ProcessGroup(ctx context.Context, appID string) (*p.ProcessGroupStatus, error) {
	var st p.ProcessGroupStatus
	err := m.bridge.Call(ctx, "GET", "/proc?app_id="+url.QueryEscape(appID), nil, &st)
	return &st, err
}

func (m *MacOSGuestAdapter) StateRoots(ctx context.Context, appID string) ([]adapters.StateRootInfo, error) {
	var roots []adapters.StateRootInfo
	err := m.bridge.Call(ctx, "GET", "/state/roots?app_id="+url.QueryEscape(appID), nil, &roots)
	return roots, err
}

func (m *MacOSGuestAdapter) QuerySQLiteReadOnly(ctx context.Context, rootAlias, relDBPath, sqlQuery string) ([]map[string]any, error) {
	var rows []map[string]any
	err := m.bridge.Call(ctx, "POST", "/state/sql", map[string]string{
		"root":   rootAlias,
		"db":     relDBPath,
		"query":  sqlQuery,
		"app_id": m.appID,
	}, &rows)
	return rows, err
}

// OSEventDrainInterval paces guest event polls; each poll opens a vsock
// connection because the helper closes connections after one request.
func (*MacOSGuestAdapter) OSEventDrainInterval() time.Duration { return 500 * time.Millisecond }

func (m *MacOSGuestAdapter) DrainOSEvents(ctx context.Context, epoch uint64, since uint64) ([]p.ObservedEvent, uint64, error) {
	var reply struct {
		Events []p.ObservedEvent `json:"events"`
		Cursor uint64            `json:"cursor"`
	}
	err := m.bridge.Call(ctx, "GET", fmt.Sprintf("/events?epoch=%d&since=%d", epoch, since), nil, &reply)
	return reply.Events, reply.Cursor, err
}
