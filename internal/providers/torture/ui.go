package torture

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	p "clivm/internal/protocol"
)

func node(ref, role, name string, rev uint64, y int) p.UINode {
	return p.UINode{Ref: ref, WindowID: "main", SubtreeRevision: rev, Role: role, Name: name, TestID: strings.TrimPrefix(ref, "@e_"), Bounds: p.Rect{X: 20, Y: y, W: 280, H: 40}, Enabled: true, Interactive: role == "button" || role == "textbox"}
}

func (a *Instance) nodes() []p.UINode {
	timer := node("@e_countdown", "progressbar", "Countdown", a.rev, 16)
	timer.Value = fmt.Sprint(60 - a.rev%60)
	field := node("@e_name", "textbox", "Name", a.inputRev, 72)
	field.Value, field.Focused = a.text, a.focused
	nodes := []p.UINode{timer, field, node("@e_submit", "button", "Submit", a.formRev, 124),
		node("@e_status", "text", fmt.Sprintf("%s (%d)", a.status, a.orders), a.statusRev, 176),
		node("@e_camera", "button", "Camera", a.formRev, 280),
		node("@e_crash", "button", "Crash Renderer", a.formRev, 332),
		node("@e_user", "text", a.subscription(), a.rev, 384)}
	if !a.deleted {
		del := node("@e_del_1", "button", "删除", a.listRev, 228)
		del.ParentItem = a.item
		nodes = append(nodes, del)
	}
	return nodes
}

func (a *Instance) overlay() *p.SystemModal {
	if !a.modal {
		return nil
	}
	allow := node("@sys_allow", "button", "Allow", a.modalRev, 240)
	allow.WindowID = "system"
	return &p.SystemModal{Status: p.OverlayBlockingInteractable, Title: "Allow Camera?", Actions: []p.UINode{allow}}
}

func (a *Instance) InspectUI(ctx context.Context, epoch uint64, q p.UIQuery) (*p.UISnapshot, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !a.ready() {
		return nil, errOffline
	}
	if epoch != a.epoch {
		return nil, errors.New("stale epoch")
	}
	s := &p.UISnapshot{Epoch: epoch, Revision: a.rev, FocusedWindow: "main", SystemModal: a.overlay(), KeyboardVisible: a.focused}
	if a.modal {
		s.FocusedWindow = "system"
	}
	nodes := a.nodes()
	s.TotalNodes = len(nodes)
	for _, n := range nodes {
		if q.Interactive && !n.Interactive || q.SinceRev >= n.SubtreeRevision || q.Scope == "focused" && n.WindowID != s.FocusedWindow {
			continue
		}
		if q.WithinRef != "" && q.WithinRef != n.Ref && q.WithinRef != n.ParentItem {
			continue
		}
		if !strings.Contains(strings.ToLower(n.Name+" "+n.Value), strings.ToLower(q.FindText)) {
			continue
		}
		if q.TokenBudget > 0 && (len(s.Nodes)+1)*32 > q.TokenBudget {
			s.Truncated = true
			break
		}
		s.Nodes = append(s.Nodes, n)
	}
	s.ReturnedNodes = len(s.Nodes)
	return s, nil
}

func (a *Instance) recycle() {
	a.recycled = true
	a.item = "order-1002"
	a.deleted = false
	a.rev++
	a.listRev = a.rev
}

func matches(n p.UINode, t p.Selector) bool {
	if t.Ref != "" && n.Ref != t.Ref || t.Name != "" && t.Name != n.Name || t.Role != "" && t.Role != n.Role || t.TestID != "" && t.TestID != n.TestID {
		return false
	}
	if w := t.Within; w != nil && (n.ParentItem == "" || n.ParentItem != w.TestID) {
		return false
	}
	if f := t.Fingerprint; f != nil {
		return (f.Role == "" || f.Role == n.Role) && (f.Label == "" || f.Label == n.Name) && (f.TestID == "" || f.TestID == n.TestID) && (f.ParentItem == "" || f.ParentItem == n.ParentItem)
	}
	return true
}

func contains(n p.UINode, x, y int) bool {
	b := n.Bounds
	return x >= b.X && x < b.X+b.W && y >= b.Y && y < b.Y+b.H
}

func (a *Instance) PerformAction(ctx context.Context, epoch uint64, r p.ActionRequest) (p.ExecutionReport, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.ready() {
		return p.ExecutionReport{Status: p.ExecFailed}, errOffline
	}
	if epoch != a.epoch || r.Epoch != 0 && r.Epoch != epoch {
		return p.ExecutionReport{Status: p.ExecStaleRef}, nil
	}
	return a.act(ctx, r)
}

func (a *Instance) act(ctx context.Context, r p.ActionRequest) (p.ExecutionReport, error) {
	start := time.Now()
	result := func(status p.ExecutionStatus, err error) (p.ExecutionReport, error) {
		report := p.ExecutionReport{Status: status, InputMethod: p.InputTestHook, DurationMS: time.Since(start).Milliseconds()}
		if err != nil {
			report.Error = err.Error()
		}
		return report, err
	}
	if err := ctx.Err(); err != nil {
		return result(p.ExecFailed, err)
	}
	if a.faults.Hang {
		return result(p.ExecBlocked, nil)
	}
	if a.modal {
		allow := a.overlay().Actions[0]
		if r.Kind != p.ActionTap || !(r.Target.Ref == allow.Ref || r.From != nil && contains(allow, r.From.X, r.From.Y)) || !matches(allow, r.Target) {
			return result(p.ExecBlocked, nil)
		}
		a.modal = false
		a.rev++
		a.record("ui", "Camera allowed", r.ActionID, nil)
		return result(p.ExecApplied, nil)
	}
	if r.Kind == p.ActionSwipe || r.Kind == p.ActionScroll {
		a.recycle()
		return result(p.ExecApplied, nil)
	}
	if r.Kind == p.ActionKey && r.Key == "crash_renderer" {
		a.crash(r.ActionID)
		return result(p.ExecApplied, nil)
	}
	if r.Kind != p.ActionTap && r.Kind != p.ActionType {
		return result(p.ExecFailed, errors.ErrUnsupported)
	}
	var selected *p.UINode
	for _, n := range a.nodes() {
		if !n.Interactive || !matches(n, r.Target) || r.From != nil && !contains(n, r.From.X, r.From.Y) {
			continue
		}
		if r.Kind == p.ActionType && n.Role != "textbox" {
			continue
		}
		if selected != nil {
			return result(p.ExecAmbiguousTarget, nil)
		}
		selected = &n
	}
	if selected == nil {
		return result(p.ExecStaleRef, nil)
	}
	switch selected.Ref {
	case "@e_del_1":
		// A recycled bare handle remains unsafe even after another inspection.
		// Require explicit business identity, or a fresh coordinate hit from HID.
		f := r.Target.Fingerprint
		if a.recycled && (r.Target.Ref != "" || r.From == nil) && r.Target.Within == nil && (f == nil || f.ParentItem == "") {
			return result(p.ExecStaleRef, nil)
		}
		a.deleted = true
		a.record("state", "deleted "+a.item, r.ActionID, map[string]string{"parent_item": a.item})
	case "@e_camera":
		a.modal = true
		a.modalRev = a.rev + 1
	case "@e_crash":
		a.crash(r.ActionID)
	case "@e_name":
		a.focused = true
		if r.Kind == p.ActionType {
			a.text = r.Text
		}
		a.inputRev = a.rev + 1
	case "@e_submit":
		if a.faults.Offline {
			return result(p.ExecBlocked, nil)
		}
		a.poll()
		if a.faults.DelayedFailure {
			a.status = "Success"
			epoch := a.epoch
			time.AfterFunc(150*time.Millisecond, func() {
				a.mu.Lock()
				defer a.mu.Unlock()
				if a.closed || a.epoch != epoch {
					return
				}
				a.status = "Failed"
				a.rev++
				a.statusRev = a.rev
				a.response(r.ActionID, "503")
			})
		} else {
			// No dedup here. Replaying the same action must reveal engine bugs.
			if err := a.db.write(ctx, "INSERT INTO orders(action_id) VALUES ('"+strings.ReplaceAll(r.ActionID, "'", "''")+"')"); err != nil {
				return result(p.ExecOutcomeUnknown, err)
			}
			a.orders++
			a.status = "Submitted"
			a.response(r.ActionID, "201")
		}
		a.statusRev = a.rev + 1
		if a.faults.DisconnectAfterSubmit {
			a.disconnected = true
			a.rev++
			return result(p.ExecOutcomeUnknown, errOffline)
		}
	}
	a.rev++
	a.record("ui", selected.Name, r.ActionID, nil)
	return result(p.ExecApplied, nil)
}

func (a *Instance) response(id, status string) {
	a.record("network", "POST /orders -> "+status, id, map[string]string{"method": "POST", "path": "/orders", "status": status})
	a.events[len(a.events)-1].Attribution = p.AttrDirect
}

func (a *Instance) InjectRemoteInput(ctx context.Context, ev p.RemoteInputEvent) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.ready() {
		return errOffline
	}
	var r p.ActionRequest
	switch ev.Kind {
	case "tap", "pointer_up":
		r.Kind = p.ActionTap
		r.From = &p.Rect{X: ev.X, Y: ev.Y}
	case "pointer_move", "pointer_down":
		return nil
	case "text":
		r.Kind = p.ActionType
		r.Text = ev.Text
	case "wheel":
		r.Kind = p.ActionScroll
	case "key":
		r.Kind = p.ActionKey
		r.Key = ev.Key
	default:
		return errors.ErrUnsupported
	}
	report, err := a.act(ctx, r)
	if err == nil && report.Status != p.ExecApplied {
		return errors.New(string(report.Status))
	}
	return err
}
