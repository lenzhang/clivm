package windows

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/protocol"
)

type WindowsAdapter struct {
	client          *Client
	recipe          protocol.EnvironmentRecipe
	frame           atomic.Uint64
	mu              sync.Mutex
	revision, epoch uint64
	hash            [32]byte
	// Never reissue an old handle after a window, tree or epoch change.
	refBase, refEnd uint64
	// Live is set before use when the hypervisor shows the guest's display.
	// Without it a share asks the helper for each picture.
	Live func(context.Context) (adapters.LiveSession, error)
}

var _ adapters.DeviceAdapter = (*WindowsAdapter)(nil)

func NewWindowsAdapter(c *Client, r protocol.EnvironmentRecipe) *WindowsAdapter {
	return &WindowsAdapter{client: c, recipe: r}
}

func (*WindowsAdapter) Name() string { return "windows-uia" }
func (*WindowsAdapter) Capabilities(context.Context) map[string]protocol.CapabilityDescriptor {
	return map[string]protocol.CapabilityDescriptor{
		"ui":     {Status: protocol.CapConditional, Source: "UIAutomation", Requires: []string{"interactive desktop"}},
		"input":  {Status: protocol.CapConditional, Source: "SendInput", Requires: []string{"interactive desktop"}},
		"frame":  {Status: protocol.CapConditional, Source: "DXGI"},
		"state":  {Status: protocol.CapConditional, Requires: []string{"state_roots"}},
		"crash":  {Status: protocol.CapConditional, Source: "WER LocalDumps"},
		"sqlite": {Status: protocol.CapUnsupported},
		"deploy": {Status: protocol.CapUnsupported},
	}
}

// ProbeGuest can be assigned directly to qemu.Config.Probe for hostfwd.
// For an existing vsock transport use the bound adapter's Probe method.
func ProbeGuest(ctx context.Context, address string) (int64, bool, error) {
	return (&WindowsAdapter{client: &Client{Address: address}}).Probe(ctx, address)
}

// ReachGuest returns nil if a helper answers at address, even with an error.
// It can be assigned to qemu.Config.Reach.
func ReachGuest(ctx context.Context, address string) error {
	err := (&Client{Address: address}).Call(ctx, "version", nil, nil)
	var refused *RPCError
	if errors.As(err, &refused) {
		return nil
	}
	return err
}

// SyncGuestClock sends the host time to the helper at address, whose service
// sets the guest clock by the difference: back by up to 5 seconds, forward by
// up to ten years. It corrects the up to one second that Windows loses when
// it reads the hardware clock at boot, and the time since a memory snapshot.
// It returns the offset applied and can be assigned to qemu.Config.SyncClock.
func SyncGuestClock(ctx context.Context, address string) (int64, error) {
	var reply struct {
		OffsetMS int64 `json:"offset_ms"`
	}
	err := (&Client{Address: address}).Call(ctx, "clock", map[string]int64{"unix_ms": time.Now().UnixMilli()}, &reply)
	return reply.OffsetMS, err
}

func (a *WindowsAdapter) Probe(ctx context.Context, address string) (int64, bool, error) {
	if address != a.client.Address {
		return 0, false, errors.New("guest endpoint mismatch")
	}
	var reply struct {
		UnixMS   int64 `json:"unix_ms"`
		Graphics bool  `json:"graphics_ok"`
	}
	err := a.client.Call(ctx, "probe", nil, &reply)
	return reply.UnixMS, reply.Graphics, err
}

func (*WindowsAdapter) DeployApp(context.Context, string, protocol.DeployMode) (adapters.DeployReport, error) {
	return adapters.DeployReport{}, errors.ErrUnsupported
}

func (a *WindowsAdapter) app(ctx context.Context, method, id string, out any) error {
	if id == "" || id != a.recipe.AppID {
		return errors.New("unexpected application")
	}
	return a.client.Call(ctx, method, map[string]string{"app_id": id}, out)
}

func (a *WindowsAdapter) LaunchApp(ctx context.Context, id string) (int, error) {
	var reply struct{ PID int }
	err := a.app(ctx, "launch", id, &reply)
	if err == nil && reply.PID <= 0 {
		err = errors.New("missing guest PID")
	}
	return reply.PID, err
}

func (a *WindowsAdapter) StopApp(ctx context.Context, id string) error {
	return a.app(ctx, "stop", id, nil)
}

func (a *WindowsAdapter) ProcessGroup(ctx context.Context, id string) (*protocol.ProcessGroupStatus, error) {
	var p protocol.ProcessGroupStatus
	err := a.app(ctx, "process", id, &p)
	return &p, err
}

func (a *WindowsAdapter) inspect(ctx context.Context, epoch uint64, q protocol.UIQuery) (*protocol.UISnapshot, error) {
	var s protocol.UISnapshot
	err := a.client.Call(ctx, "uia", map[string]string{"app_id": a.recipe.AppID}, &s)
	if inaccessible(err) {
		s = protocol.UISnapshot{SystemModal: &protocol.SystemModal{Status: protocol.OverlayBlockingInaccessible, Title: "Session 0 or secure desktop", Message: err.Error()}}
	} else if err != nil {
		return nil, err
	}
	b, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	hash := sha256.Sum256(b)
	if hash != a.hash || epoch != a.epoch {
		a.revision++
		a.refBase = a.refEnd
		a.hash = hash
		a.epoch = epoch
	}
	s.Revision = a.revision
	s.Epoch = epoch
	s.TotalNodes = 0
	s.ReturnedNodes = 0
	var visit func([]protocol.UINode, bool) []protocol.UINode
	visit = func(nodes []protocol.UINode, within bool) []protocol.UINode {
		var result []protocol.UINode
		for _, n := range nodes {
			s.TotalNodes++
			n.Ref = fmt.Sprintf("@e%d", a.refBase+uint64(s.TotalNodes))
			n.SubtreeRevision = s.Revision
			if n.WindowID == "" {
				n.WindowID = s.FocusedWindow
			}
			match := within || n.Ref == q.WithinRef
			if q.TokenBudget > 0 && s.ReturnedNodes >= max(1, q.TokenBudget/40) {
				s.Truncated = true
				visit(n.Children, false)
				continue
			}
			if !match || q.Interactive && !n.Interactive || !strings.Contains(strings.ToLower(n.Name), strings.ToLower(q.FindText)) {
				result = append(result, visit(n.Children, match)...)
				continue
			}
			s.ReturnedNodes++
			n.Children = visit(n.Children, match)
			result = append(result, n)
		}
		return result
	}
	s.Nodes = visit(s.Nodes, q.WithinRef == "")
	a.refEnd = a.refBase + uint64(s.TotalNodes)
	return &s, nil
}

func (a *WindowsAdapter) InspectUI(ctx context.Context, epoch uint64, q protocol.UIQuery) (*protocol.UISnapshot, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inspect(ctx, epoch, q)
}

func find(nodes []protocol.UINode, t protocol.Selector) []protocol.UINode {
	var result []protocol.UINode
	for _, n := range nodes {
		fp := protocol.NodeFingerprint{Role: n.Role, Label: n.Name, TestID: n.TestID, ParentItem: n.ParentItem}
		if (t.Ref == "" || n.Ref == t.Ref) &&
			(t.TestID == "" || n.TestID == t.TestID) &&
			(t.Role == "" || n.Role == t.Role) &&
			(t.Name == "" || n.Name == t.Name) &&
			(t.Fingerprint == nil || fp == *t.Fingerprint) {
			result = append(result, n)
		}
		result = append(result, find(n.Children, t)...)
	}
	return result
}

func (a *WindowsAdapter) PerformAction(ctx context.Context, epoch uint64, r protocol.ActionRequest) (rep protocol.ExecutionReport, err error) {
	start := time.Now()
	rep.Status = protocol.ExecFailed
	rep.InputMethod = protocol.InputPhysical
	defer func() {
		rep.DurationMS = time.Since(start).Milliseconds()
		if err != nil {
			rep.Error = err.Error()
		}
	}()
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.Epoch != 0 && epoch != r.Epoch {
		rep.Status = protocol.ExecStaleRef
		return rep, nil
	}
	if r.Kind == protocol.ActionLaunch {
		_, err = a.LaunchApp(ctx, a.recipe.AppID)
		if err == nil {
			rep.Status = protocol.ExecApplied
		}
		return rep, err
	}
	old := a.revision
	s, e := a.inspect(ctx, epoch, protocol.UIQuery{})
	if e != nil {
		return rep, e
	}
	if s.SystemModal != nil && s.SystemModal.Status == protocol.OverlayBlockingInaccessible {
		rep.Status = protocol.ExecBlocked
		rep.Error = s.SystemModal.Message
		return rep, nil
	}
	if r.Target != (protocol.Selector{}) {
		nodes := s.Nodes
		if r.Target.Within != nil {
			scope := find(nodes, *r.Target.Within)
			if len(scope) != 1 {
				rep.Status = protocol.ExecAmbiguousTarget
				return rep, nil
			}
			nodes = scope[0].Children
		}
		matches := find(nodes, r.Target)
		moved := s.Revision != old
		if moved && r.Target.Ref != "" && r.Target.Fingerprint != nil && r.Target.Within == nil {
			// The tree changed after the engine resolved the target, often
			// elsewhere: a caret, a clock. Refs are numbered per revision,
			// so find the same element by what it is. Only a unique match
			// counts.
			t := r.Target
			t.Ref = ""
			if matches = find(nodes, t); len(matches) != 1 {
				rep.Status = protocol.ExecStaleRef
				return rep, nil
			}
			moved = false
		}
		if len(matches) == 0 || ((r.Target.Ref != "" || r.Target.Within != nil) && moved) {
			rep.Status = protocol.ExecStaleRef
			return rep, nil
		}
		if len(matches) > 1 {
			rep.Status = protocol.ExecAmbiguousTarget
			return rep, nil
		}
		n := matches[0]
		b := n.Bounds
		if !n.Enabled || b.W <= 0 || b.H <= 0 {
			rep.Status = protocol.ExecBlocked
			return rep, nil
		}
		r.From = &protocol.Rect{X: b.X + b.W/2, Y: b.Y + b.H/2}
	}
	switch r.Kind {
	case protocol.ActionTap, protocol.ActionSwipe, protocol.ActionScroll:
		if r.From == nil || (r.Kind == protocol.ActionSwipe || r.Kind == protocol.ActionScroll) && r.To == nil {
			return rep, errors.New("missing coordinates")
		}
	case protocol.ActionKey, protocol.ActionType:
	default:
		return rep, errors.ErrUnsupported
	}
	e = a.client.Call(ctx, "input", map[string]any{"action": r, "window": s.FocusedWindow}, nil)
	if inaccessible(e) {
		rep.Status = protocol.ExecBlocked
		rep.Error = e.Error()
		return rep, nil
	}
	if e != nil {
		rep.Status = protocol.ExecOutcomeUnknown
		return rep, e
	}
	rep.Status = protocol.ExecApplied
	return rep, nil
}

func (a *WindowsAdapter) InjectRemoteInput(ctx context.Context, e protocol.RemoteInputEvent) error {
	return a.client.Call(ctx, "input", map[string]any{"remote": e}, nil)
}

// OpenLive carries the screen and the mouse. Text, keys and the wheel still go
// through the helper.
func (a *WindowsAdapter) OpenLive(ctx context.Context) (adapters.LiveSession, error) {
	if a.Live == nil {
		return nil, adapters.ErrNoLiveScreen
	}
	return a.Live(ctx)
}

func (a *WindowsAdapter) CaptureFrame(ctx context.Context, epoch uint64) (*protocol.FramePacket, error) {
	var data []byte
	if err := a.client.Call(ctx, "dxgi", nil, &data); err != nil {
		return nil, err
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	return &protocol.FramePacket{Epoch: epoch, FrameID: a.frame.Add(1), Format: "png", Width: cfg.Width, Height: cfg.Height, Data: data, Scale: 1, Captured: time.Now()}, nil
}

func validPath(s string, root bool) bool {
	s = strings.ReplaceAll(s, "\\", "/")
	parts := strings.Split(s, "/")
	if root {
		if len(parts) < 2 || (!strings.EqualFold(parts[0], "%LOCALAPPDATA%") && !strings.EqualFold(parts[0], "%APPDATA%")) {
			return false
		}
		parts = parts[1:]
	}
	for _, p := range parts {
		if p == "" || strings.TrimRight(p, " .") != p || strings.ContainsAny(p, "<>:\"|?*%\x00") {
			return false
		}
	}
	return true
}

func (a *WindowsAdapter) StateRoots(ctx context.Context, id string) ([]adapters.StateRootInfo, error) {
	if id == "" || id != a.recipe.AppID {
		return nil, errors.New("unexpected application")
	}
	var roots []adapters.StateRootInfo
	for alias, path := range a.recipe.StateRoots {
		root := adapters.StateRootInfo{Alias: alias, Status: protocol.CapDenied, Reason: "expected explicit AppData subdirectory"}
		if validPath(path, true) {
			var real string
			if err := a.client.Call(ctx, "root", map[string]string{"path": path}, &real); err != nil {
				return nil, err
			}
			root = adapters.StateRootInfo{Alias: alias, RealPath: real, Access: "ro", Status: protocol.CapAvailable}
		}
		roots = append(roots, root)
	}
	sort.Slice(roots, func(i, j int) bool { return roots[i].Alias < roots[j].Alias })
	return roots, nil
}

func (a *WindowsAdapter) ReadState(ctx context.Context, alias, rel string) ([]byte, error) {
	root := a.recipe.StateRoots[alias]
	if !validPath(root, true) || !validPath(rel, false) {
		return nil, errors.New("invalid state path")
	}
	var data []byte
	err := a.client.Call(ctx, "read", map[string]string{"path": root, "relative": rel}, &data)
	return data, err
}

func (*WindowsAdapter) QuerySQLiteReadOnly(context.Context, string, string, string) ([]map[string]any, error) {
	return nil, errors.ErrUnsupported
}

// OSEventDrainInterval paces guest wer calls while the engine polls.
func (*WindowsAdapter) OSEventDrainInterval() time.Duration { return time.Second }

func (a *WindowsAdapter) DrainOSEvents(ctx context.Context, epoch, since uint64) ([]protocol.ObservedEvent, uint64, error) {
	var dumps []struct {
		Cursor    uint64
		Path      string
		Timestamp time.Time
	}
	if err := a.client.Call(ctx, "wer", map[string]any{"app_id": a.recipe.AppID, "since": since}, &dumps); err != nil {
		return nil, since, err
	}
	var events []protocol.ObservedEvent
	next := since
	for _, d := range dumps {
		if d.Cursor <= since {
			continue
		}
		if d.Cursor > next {
			next = d.Cursor
		}
		events = append(events, protocol.ObservedEvent{
			Seq:         d.Cursor,
			Epoch:       epoch,
			Category:    "crash",
			Summary:     "WER LocalDumps: " + a.recipe.AppID,
			Attribution: protocol.AttrBackground,
			Severity:    "error",
			Timestamp:   d.Timestamp,
			EvidenceRef: d.Path,
		})
	}
	return events, next, nil
}
