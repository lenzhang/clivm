package share

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	p "clivm/internal/protocol"
)

// Recordings belong to a single live lease. Stopping the share drops typed
// data and prevents a new token from retrieving a previous viewer's actions.
type recorder struct {
	steps     []p.BatchStep
	down      *p.ActionRequest
	mergeText bool
}

func (m *Manager) lookup(sessionID string) *session {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.shares[sessionID]
}

// RecordedSteps returns an independent copy, including gesture endpoints.
func (m *Manager) RecordedSteps(sessionID string) []p.BatchStep {
	if s := m.lookup(sessionID); s != nil {
		return s.recordedSteps()
	}
	return nil
}

func (s *session) recordedSteps() []p.BatchStep {
	s.writer.Lock()
	defer s.writer.Unlock()
	out := make([]p.BatchStep, len(s.repro.steps))
	for i, step := range s.repro.steps {
		a := *step.Action
		if a.From != nil {
			point := *a.From
			a.From = &point
		}
		if a.To != nil {
			point := *a.To
			a.To = &point
		}
		out[i].Action = &a
	}
	return out
}

func (m *Manager) ClearRecordedSteps(sessionID string) {
	if s := m.lookup(sessionID); s != nil {
		s.clearRecording()
	}
}

func (s *session) clearRecording() {
	s.writer.Lock()
	defer s.writer.Unlock()
	s.repro = recorder{}
	s.notify()
}

func (m *Manager) ExportReproYAML(sessionID string) ([]byte, error) {
	return exportYAML(m.RecordedSteps(sessionID))
}

// targetAt names the control at a point, or the focused one for a nil point.
// wait reads the UI tree now. Otherwise only a tree that was read before the
// input and still matches the screen counts: a guest can take a second to
// dump its UI, and a touch must not wait for that.
func (s *session) targetAt(ctx context.Context, point *p.Rect, wait bool) p.Selector {
	if !wait {
		ui, unchanged := s.hints.current()
		return findTarget(ui, point, unchanged)
	}
	budget := 350 * time.Millisecond
	if point == nil {
		budget = 60 * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	ui, err := s.device.InspectUI(ctx, s.epoch, hintQuery)
	if err != nil || ui == nil || (ui.Epoch != 0 && ui.Epoch != s.epoch) {
		return p.Selector{}
	}
	return findTarget(ui, point, func(p.Rect) bool { return true })
}

var hintQuery = p.UIQuery{Scope: "focused", Interactive: true}

// findTarget returns the smallest enabled control at point whose area passes
// valid.
func findTarget(ui *p.UISnapshot, point *p.Rect, valid func(p.Rect) bool) p.Selector {
	if ui == nil {
		return p.Selector{}
	}
	nodes := ui.Nodes
	if modal := ui.SystemModal; modal != nil && modal.Status != p.OverlayNone {
		nodes = modal.Actions
	}
	var target p.Selector
	var bounds p.Rect
	var smallest int64
	var visit func([]p.UINode)
	visit = func(nodes []p.UINode) {
		for _, n := range nodes {
			visit(n.Children)
			b := n.Bounds
			if !n.Interactive || !n.Enabled || b.W <= 0 || b.H <= 0 ||
				(ui.FocusedWindow != "" && n.WindowID != "" && n.WindowID != ui.FocusedWindow) {
				continue
			}
			if point == nil {
				if !n.Focused {
					continue
				}
			} else if point.X < b.X || point.Y < b.Y || point.X >= b.X+b.W || point.Y >= b.Y+b.H {
				continue
			}
			sel := p.Selector{Role: n.Role, Name: n.Name, TestID: n.TestID}
			area := int64(b.W) * int64(b.H)
			if sel != (p.Selector{}) && (smallest == 0 || area < smallest) {
				target, bounds, smallest = sel, b, area
			}
		}
	}
	visit(nodes)
	if smallest == 0 || !valid(bounds) {
		return p.Selector{}
	}
	return target
}

// Under writer, resolve the pre-input UI. Never commit a failed injection.
func (s *session) prepareInput(ctx context.Context, ev p.RemoteInputEvent, wait bool) *p.ActionRequest {
	switch ev.Kind {
	case "pointer_move":
		return nil
	case "text":
		return &p.ActionRequest{Kind: p.ActionType, Text: ev.Text, Target: s.targetAt(ctx, nil, wait)}
	case "key":
		if utf8.RuneCountInString(ev.Key) == 1 {
			return &p.ActionRequest{Kind: p.ActionType, Text: ev.Key, Target: s.targetAt(ctx, nil, wait)}
		}
		return &p.ActionRequest{Kind: p.ActionKey, Key: ev.Key}
	}
	s.mu.Lock()
	scale := max(s.scale, 1)
	s.mu.Unlock()
	point := func(x, y int) *p.Rect { return &p.Rect{X: int(float64(x) / scale), Y: int(float64(y) / scale)} }
	from := point(ev.X, ev.Y)
	a := &p.ActionRequest{Kind: p.ActionTap, From: from}
	if start := s.repro.down; ev.Kind == "pointer_up" && start != nil {
		dx, dy := from.X-start.From.X, from.Y-start.From.Y
		if dx > 4 || dx < -4 || dy > 4 || dy < -4 {
			return &p.ActionRequest{Kind: p.ActionSwipe, Target: start.Target, From: start.From, To: from}
		}
		// A pointer-down already sampled this position before the guest
		// had a chance to open a new screen.
		if dx == 0 && dy == 0 {
			a.Target = start.Target
			if a.Target != (p.Selector{}) {
				a.From = nil
			}
			return a
		}
	}
	a.Target = s.targetAt(ctx, from, wait)
	if ev.Kind == "wheel" {
		a.Kind = p.ActionSwipe
		a.To = point(ev.X-ev.DeltaX, ev.Y-ev.DeltaY)
	} else if ev.Kind != "pointer_down" && a.Target != (p.Selector{}) {
		a.From = nil
	}
	return a
}

func (r *recorder) endGesture() {
	r.down = nil
	r.mergeText = false
}

func (r *recorder) record(ev p.RemoteInputEvent, a *p.ActionRequest) bool {
	switch ev.Kind {
	case "pointer_down":
		r.down = a
		return false
	case "pointer_move":
		return false
	case "pointer_up", "tap":
		r.down = nil
	}
	if a.Kind == p.ActionType && r.mergeText {
		last := r.steps[len(r.steps)-1].Action
		if last.Target == a.Target {
			last.Text += a.Text
			return false
		}
	}
	r.mergeText = a.Kind == p.ActionType
	r.steps = append(r.steps, p.BatchStep{Action: a})
	return true
}

var simpleScalar = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_.-]*$`)

func yamlString(value string) string {
	if simpleScalar.MatchString(value) {
		switch strings.ToLower(value) {
		case "true", "false", "yes", "no", "on", "off", "null", "y", "n":
		default:
			return value
		}
	}
	b, _ := json.Marshal(value)
	return string(b)
}

// Emit only replayable fields. Session, epoch, refs and action IDs are
// resolved afresh by clivm do. JSON quoting protects arbitrary guest text.
func exportYAML(steps []p.BatchStep) ([]byte, error) {
	if len(steps) == 0 {
		return nil, errors.New("no recorded steps")
	}
	var out strings.Builder
	out.WriteString("fail_fast: true\nsteps:\n")
	for _, step := range steps {
		a := step.Action
		fmt.Fprintf(&out, "  - action:\n      kind: %s\n", a.Kind)
		var fields []string
		for _, f := range []struct{ key, value string }{{"role", a.Target.Role}, {"name", a.Target.Name}, {"test_id", a.Target.TestID}} {
			if f.value != "" {
				fields = append(fields, f.key+": "+yamlString(f.value))
			}
		}
		if len(fields) > 0 {
			fmt.Fprintf(&out, "      target: {%s}\n", strings.Join(fields, ", "))
		}
		if a.Text != "" {
			fmt.Fprintf(&out, "      text: %s\n", yamlString(a.Text))
		}
		if a.Key != "" {
			fmt.Fprintf(&out, "      key: %s\n", yamlString(a.Key))
		}
		if a.From != nil {
			fmt.Fprintf(&out, "      from: {x: %d, y: %d}\n", a.From.X, a.From.Y)
		}
		if a.To != nil {
			fmt.Fprintf(&out, "      to: {x: %d, y: %d}\n", a.To.X, a.To.Y)
		}
	}
	return []byte(out.String()), nil
}
