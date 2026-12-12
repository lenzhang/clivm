package engine

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"

	p "clivm/internal/protocol"
)

type binding struct {
	window, source string
	revision       uint64
	bounds         p.Rect
	fp             p.NodeFingerprint
}

func bind(n p.UINode, window string) binding {
	if n.WindowID != "" {
		window = n.WindowID
	}
	b := binding{window: window, source: n.HybridSource, revision: n.SubtreeRevision, fp: p.NodeFingerprint{Role: n.Role, Label: n.Name, TestID: n.TestID, ParentItem: n.ParentItem}}
	// A graft inherits the native snapshot revision, which unrelated native
	// animations can change. Validate its own hit rectangle and fingerprint.
	if n.HybridSource != "" {
		b.revision = 0
		b.bounds = n.Bounds
	}
	return b
}

func visit(nodes []p.UINode, f func(p.UINode)) {
	for _, n := range nodes {
		f(n)
		visit(n.Children, f)
	}
}

func (e *Executor) snapshot(ctx context.Context, q p.UIQuery) (*p.UISnapshot, error) {
	epoch := e.session.Identity.Epoch
	ui, err := e.device.InspectUI(ctx, epoch, q)
	if err != nil {
		return nil, err
	}
	if ui == nil || (ui.Epoch != 0 && ui.Epoch != epoch) {
		return nil, errors.New("missing or stale UI snapshot")
	}
	if ui.Revision > e.session.UIRevision {
		e.session.UIRevision = ui.Revision
	}
	return ui, nil
}

// InspectUI binds only handles exposed to the caller. Internal polling must
// never silently rebind a recycled list cell before an action is validated.
func (e *Executor) InspectUI(ctx context.Context, q p.UIQuery) (*p.UISnapshot, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ui, err := e.snapshot(ctx, q)
	if err != nil {
		return nil, err
	}
	e.handles = make(map[string]binding)
	add := func(n p.UINode) {
		if n.Ref != "" {
			e.handles[n.Ref] = bind(n, ui.FocusedWindow)
		}
	}
	visit(ui.Nodes, add)
	if ui.SystemModal != nil {
		visit(ui.SystemModal.Actions, add)
	}
	return ui, nil
}

func (e *Executor) InvalidateUI() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.handles = make(map[string]binding)
	e.session.UIRevision++
}

func (e *Executor) Resync(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.handles = make(map[string]binding)
	e.session.UIRevision++
	_, err := e.snapshot(ctx, p.UIQuery{Scope: "focused"})
	return err
}

func matches(s p.Selector, n p.UINode) bool {
	return (s.Ref == "" || s.Ref == n.Ref) && (s.Role == "" || s.Role == n.Role) && (s.Name == "" || s.Name == n.Name) && (s.TestID == "" || s.TestID == n.TestID)
}
func fingerprintMatches(want, got p.NodeFingerprint) bool {
	return (want.Role == "" || want.Role == got.Role) && (want.Label == "" || want.Label == got.Label) && (want.TestID == "" || want.TestID == got.TestID) && (want.ParentItem == "" || want.ParentItem == got.ParentItem)
}

func (e *Executor) resolve(nodes []p.UINode, window string, s p.Selector, depth int) (p.UINode, p.ExecutionStatus) {
	if depth > 64 {
		return p.UINode{}, p.ExecFailed
	}
	if s.Within != nil {
		parent, status := e.resolve(nodes, window, *s.Within, depth+1)
		if status != "" {
			return p.UINode{}, status
		}
		nodes = parent.Children
	}
	var match p.UINode
	count := 0
	visit(nodes, func(n p.UINode) {
		if !matches(s, n) {
			return
		}
		if s.Fingerprint != nil && !fingerprintMatches(*s.Fingerprint, bind(n, window).fp) {
			return
		}
		count++
		match = n
	})
	if count == 0 {
		return match, p.ExecStaleRef
	}
	if count > 1 {
		return match, p.ExecAmbiguousTarget
	}
	if s.Ref != "" {
		prior, ok := e.handles[s.Ref]
		if ok && prior != bind(match, window) || !ok && e.handles != nil {
			return match, p.ExecStaleRef
		}
	}
	return match, ""
}

func (e *Executor) target(ui *p.UISnapshot, req *p.ActionRequest) p.ExecutionStatus {
	s := &req.Target
	nodes := ui.Nodes
	modal := ui.SystemModal
	blocking := modal != nil && modal.Status != p.OverlayNone
	if blocking {
		if modal.Status != p.OverlayBlockingInteractable || *s == (p.Selector{}) {
			return p.ExecBlocked
		}
		nodes = modal.Actions
	}
	if *s == (p.Selector{}) {
		return ""
	}
	node, status := e.resolve(nodes, ui.FocusedWindow, *s, 0)
	if status != "" {
		if blocking && status == p.ExecStaleRef {
			found := false
			visit(nodes, func(n p.UINode) {
				if matches(*s, n) {
					found = true
				}
			})
			if !found {
				return p.ExecBlocked
			}
		}
		return status
	}
	// Grafted handles are local to this snapshot. Native adapters only know
	// the guest coordinates of the verified hybrid target.
	if node.HybridSource != "" {
		b := node.Bounds
		if !node.Enabled || !node.Interactive || b.W <= 0 || b.H <= 0 {
			return p.ExecBlocked
		}
		req.From = &p.Rect{X: b.X + b.W/2, Y: b.Y + b.H/2}
		req.Target = p.Selector{}
		return ""
	}
	b := bind(node, ui.FocusedWindow)
	s.Ref = node.Ref
	s.Fingerprint = &b.fp
	return ""
}

// Ignore snapshot-wide revision counters and unfocused window animations.
func focused(ui *p.UISnapshot) []p.UINode {
	var nodes []p.UINode
	for _, n := range ui.Nodes {
		if ui.FocusedWindow == "" || n.WindowID == "" || n.WindowID == ui.FocusedWindow {
			nodes = append(nodes, n)
		}
	}
	return nodes
}
func diff(a, b *p.UISnapshot) []string {
	var changes []string
	if a.FocusedWindow != b.FocusedWindow {
		changes = append(changes, "focus: "+b.FocusedWindow)
	}
	if a.KeyboardVisible != b.KeyboardVisible {
		changes = append(changes, fmt.Sprintf("keyboard: %t", b.KeyboardVisible))
	}
	if !reflect.DeepEqual(a.SystemModal, b.SystemModal) {
		changes = append(changes, "system modal changed")
	}
	if !reflect.DeepEqual(focused(a), focused(b)) || (len(b.Nodes) == 0 && a.Revision != b.Revision) {
		if len(b.Changes) > 0 {
			changes = append(changes, b.Changes...)
		} else {
			changes = append(changes, "focused subtree changed")
		}
	}
	return slices.Clip(changes)
}
