package apple

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
)

// MacOSGuestAdapter implements adapters.DeviceAdapter over a VM-bound GuestBridge (vsock).
type MacOSGuestAdapter struct {
	bridge GuestBridge
	appID  string
	mu     sync.Mutex
	pid    int
	rev    uint64
}

var _ adapters.DeviceAdapter = (*MacOSGuestAdapter)(nil)

func NewMacOSGuestAdapter(bridge GuestBridge, appID string) *MacOSGuestAdapter {
	return &MacOSGuestAdapter{bridge: bridge, appID: appID}
}

func (*MacOSGuestAdapter) Name() string { return "macos-vz-guest" }

func (*MacOSGuestAdapter) Capabilities(context.Context) map[string]p.CapabilityDescriptor {
	return map[string]p.CapabilityDescriptor{
		"ui.tree":   {Status: p.CapAvailable, Source: "AXUIElement"},
		"ui.act":    {Status: p.CapAvailable, Source: "CGEvent"},
		"ui.frame":  {Status: p.CapAvailable, Source: "ScreenCaptureKit"},
		"state.fs":  {Status: p.CapConditional, Scope: "target_app"},
		"proc.info": {Status: p.CapAvailable, Source: "macos-helper"},
	}
}

func (m *MacOSGuestAdapter) DeployApp(ctx context.Context, artifactPath string, mode p.DeployMode) (adapters.DeployReport, error) {
	var rep adapters.DeployReport
	err := m.bridge.Call(ctx, "POST", "/deploy", map[string]any{
		"app_id":        m.appID,
		"artifact_path": artifactPath,
		"mode":          mode,
	}, &rep)
	// Only the guest can update its installed bundle. Some helpers sync
	// the hot delta but leave process restart to the adapter.
	if err == nil && mode == p.DeployHot && rep.PID == 0 {
		if err = m.StopApp(ctx, m.appID); err == nil {
			rep.PID, err = m.LaunchApp(ctx, m.appID)
		}
		return rep, err
	}
	if err == nil && rep.PID > 0 {
		m.mu.Lock()
		m.pid = rep.PID
		m.mu.Unlock()
	}
	return rep, err
}

func (m *MacOSGuestAdapter) LaunchApp(ctx context.Context, appID string) (int, error) {
	var reply struct {
		PID int `json:"pid"`
	}
	if err := m.bridge.Call(ctx, "POST", "/launch", map[string]any{"app_id": appID}, &reply); err != nil {
		return 0, err
	}
	m.mu.Lock()
	m.pid = reply.PID
	m.mu.Unlock()
	return reply.PID, nil
}

func (m *MacOSGuestAdapter) StopApp(ctx context.Context, appID string) error {
	return m.bridge.Call(ctx, "POST", "/stop", map[string]any{"app_id": appID}, nil)
}

func (m *MacOSGuestAdapter) InspectUI(ctx context.Context, epoch uint64, query p.UIQuery) (*p.UISnapshot, error) {
	m.mu.Lock()
	pid := m.pid
	m.rev++
	rev := m.rev
	m.mu.Unlock()
	if pid <= 0 && m.appID != "" {
		group, err := m.ProcessGroup(ctx, m.appID)
		if err != nil {
			return nil, fmt.Errorf("discover macOS app PID: %w", err)
		}
		for _, member := range group.Members {
			if member.Role == "main" && member.Running && member.PID > 0 {
				m.mu.Lock()
				// A concurrent launch or deploy may have supplied a newer PID.
				if m.pid <= 0 {
					m.pid = member.PID
				}
				pid = m.pid
				m.mu.Unlock()
				break
			}
		}
	}
	if pid <= 0 {
		return nil, errors.New("target macOS app PID not launched")
	}
	root, err := m.bridge.Tree(ctx, pid)
	if err != nil {
		return nil, err
	}
	s := &p.UISnapshot{Epoch: epoch, Revision: rev, FocusedWindow: root.Title}
	flattenAX(root, query, s)
	return s, nil
}

func axUINode(n AXNode, ref string, rev uint64) p.UINode {
	val := ""
	if n.Value != nil {
		val = fmt.Sprint(n.Value)
	}
	return p.UINode{
		Ref:             ref,
		WindowID:        "macos-app",
		SubtreeRevision: rev,
		Role:            n.Role,
		Name:            n.Title,
		Value:           val,
		Bounds:          p.Rect{X: int(n.Position.X), Y: int(n.Position.Y), W: int(n.Size.Width), H: int(n.Size.Height)},
		Enabled:         n.Enabled,
		Focused:         n.Focused,
		Interactive:     n.Enabled,
	}
}

func flattenAX(root AXNode, q p.UIQuery, s *p.UISnapshot) {
	const tokensPerNode = 32
	find := strings.ToLower(q.FindText)
	matches := func(n p.UINode) bool {
		return find == "" || strings.Contains(strings.ToLower(n.Name), find) ||
			strings.Contains(strings.ToLower(n.Value), find) || strings.Contains(strings.ToLower(n.Role), find)
	}
	var visit func(AXNode, bool)
	visit = func(n AXNode, within bool) {
		// Assign refs in full-tree order, even outside the requested subtree.
		s.TotalNodes++
		ref := "@e" + strconv.Itoa(s.TotalNodes)
		within = within || ref == q.WithinRef
		if within && !s.Truncated {
			node := axUINode(n, ref, s.Revision)
			if (!q.Interactive || node.Interactive) && matches(node) {
				if q.TokenBudget > 0 && (len(s.Nodes)+1)*tokensPerNode > q.TokenBudget {
					s.Truncated = true
				} else {
					s.Nodes = append(s.Nodes, node)
				}
			}
		}
		for _, ch := range n.Children {
			visit(ch, within)
		}
	}
	visit(root, q.WithinRef == "")
	s.ReturnedNodes = len(s.Nodes)
}

func (m *MacOSGuestAdapter) PerformAction(ctx context.Context, epoch uint64, req p.ActionRequest) (p.ExecutionReport, error) {
	var rep p.ExecutionReport
	err := m.bridge.Call(ctx, "POST", "/act?epoch="+strconv.FormatUint(epoch, 10), req, &rep)
	return rep, err
}

func (m *MacOSGuestAdapter) CaptureFrame(ctx context.Context, epoch uint64) (*p.FramePacket, error) {
	return m.bridge.CaptureFrame(ctx, epoch)
}

func (m *MacOSGuestAdapter) InjectRemoteInput(ctx context.Context, ev p.RemoteInputEvent) error {
	return m.bridge.InjectRemoteInput(ctx, ev)
}

func (m *MacOSGuestAdapter) ProcessGroup(ctx context.Context, appID string) (*p.ProcessGroupStatus, error) {
	var st p.ProcessGroupStatus
	err := m.bridge.Call(ctx, "GET", "/proc?app_id="+appID, nil, &st)
	return &st, err
}

func (m *MacOSGuestAdapter) StateRoots(ctx context.Context, appID string) ([]adapters.StateRootInfo, error) {
	var roots []adapters.StateRootInfo
	err := m.bridge.Call(ctx, "GET", "/state/roots?app_id="+appID, nil, &roots)
	return roots, err
}

func (m *MacOSGuestAdapter) QuerySQLiteReadOnly(ctx context.Context, rootAlias, relDBPath, sqlQuery string) ([]map[string]any, error) {
	var rows []map[string]any
	err := m.bridge.Call(ctx, "POST", "/state/sql", map[string]string{
		"root":  rootAlias,
		"db":    relDBPath,
		"query": sqlQuery,
	}, &rows)
	return rows, err
}

func (m *MacOSGuestAdapter) DrainOSEvents(ctx context.Context, epoch uint64, since uint64) ([]p.ObservedEvent, uint64, error) {
	var reply struct {
		Events []p.ObservedEvent `json:"events"`
		Cursor uint64            `json:"cursor"`
	}
	err := m.bridge.Call(ctx, "GET", fmt.Sprintf("/events?epoch=%d&since=%d", epoch, since), nil, &reply)
	return reply.Events, reply.Cursor, err
}
