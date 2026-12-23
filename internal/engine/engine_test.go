package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
)

type device struct {
	adapters.DeviceAdapter
	reads, clicks       int
	ui                  p.UISnapshot
	animate, hang       bool
	last                p.ActionRequest
	failure, inspectErr error
}

func (d *device) Capabilities(context.Context) map[string]p.CapabilityDescriptor { return nil }
func (d *device) InspectUI(ctx context.Context, epoch uint64, _ p.UIQuery) (*p.UISnapshot, error) {
	d.reads++
	if d.inspectErr != nil {
		return nil, d.inspectErr
	}
	if d.hang && d.clicks > 0 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ui := d.ui
	ui.Epoch = epoch
	if d.animate {
		ui.Nodes = []p.UINode{{Name: fmt.Sprint(d.reads)}}
	}
	return &ui, nil
}
func (d *device) PerformAction(_ context.Context, _ uint64, r p.ActionRequest) (p.ExecutionReport, error) {
	d.clicks++
	d.last = r
	return p.ExecutionReport{}, d.failure
}
func (d *device) DrainOSEvents(_ context.Context, epoch, since uint64) ([]p.ObservedEvent, uint64, error) {
	if d.clicks == 0 || since != 0 {
		return nil, since, nil
	}
	return []p.ObservedEvent{{Epoch: epoch - 1}, {Epoch: epoch, Summary: "input", ActionID: d.last.ActionID}}, 10, nil
}

type bridge struct {
	adapters.AppAdapter
	d    *device
	caps map[string]p.CapabilityDescriptor
}

func (a *bridge) Available(context.Context) bool                                 { return true }
func (a *bridge) Capabilities(context.Context) map[string]p.CapabilityDescriptor { return a.caps }
func (a *bridge) DrainAppEvents(_ context.Context, epoch, since uint64) ([]p.ObservedEvent, uint64, error) {
	if a.d.clicks == 0 || since != 0 {
		return nil, since, nil
	}
	return []p.ObservedEvent{{Epoch: epoch, Category: "state", Summary: "purchased"}, {Epoch: epoch, Category: "network", Fields: map[string]string{"url": "/buy", "status": "201"}}}, 5, nil
}
func (a *bridge) QueryLiveSQL(context.Context, string, string) ([]map[string]any, error) {
	return []map[string]any{{"count": 2}}, nil
}

func setup() (*Executor, *device) {
	s := &p.SessionInfo{Identity: p.IdentityTuple{SessionID: "s", Epoch: 1}, ControlOwner: p.OwnerAgentControl}
	d := &device{ui: p.UISnapshot{Nodes: []p.UINode{{Ref: "@e1", Role: "button", Name: "Buy", TestID: "buy", ParentItem: "book"}}}}
	return NewExecutor(s, d, &bridge{d: d}), d
}
func TestConcurrentReplayAndOwner(t *testing.T) {
	e, d := setup()
	req := p.ActionRequest{ActionID: "once", Kind: p.ActionTap}
	e.session.ControlOwner = p.OwnerHumanControl
	if r := e.Execute(t.Context(), req); r.Execution.Status != p.ExecPausedByHuman || d.reads != 0 {
		t.Fatal(r)
	}
	e.session.ControlOwner = p.OwnerAgentControl
	var wg sync.WaitGroup
	results := make(chan p.ActionResult, 32)
	for range cap(results) {
		wg.Go(func() { results <- e.Execute(t.Context(), req) })
	}
	wg.Wait()
	close(results)
	applied := 0
	for r := range results {
		if r.Execution.Status != p.ExecApplied {
			t.Fatal(r)
		}
		if !r.Execution.Deduplicated {
			applied++
		}
	}
	if applied != 1 || d.clicks != 1 || d.reads != 1 {
		t.Fatal(applied, d.clicks, d.reads)
	}
	d.failure = errors.New("lost acknowledgement")
	req.ActionID = "unknown"
	e.Execute(t.Context(), req)
	if r := e.Execute(t.Context(), req); r.Execution.Status != p.ExecOutcomeUnknown || !r.Execution.Deduplicated || d.clicks != 2 {
		t.Fatal(r)
	}
}

func TestHandleRecycling(t *testing.T) {
	for _, change := range []func(*p.UINode){
		func(n *p.UINode) { n.ParentItem = "shoe" },
		func(n *p.UINode) { n.Role = "link" },
		func(n *p.UINode) { n.Name = "Cancel" },
		func(n *p.UINode) { n.TestID = "other" },
		func(n *p.UINode) { n.WindowID = "popup" },
		func(n *p.UINode) { n.SubtreeRevision++ },
	} {
		e, d := setup()
		if _, err := e.InspectUI(t.Context(), p.UIQuery{}); err != nil {
			t.Fatal(err)
		}
		change(&d.ui.Nodes[0])
		r := e.Execute(t.Context(), p.ActionRequest{Target: p.Selector{Ref: "@e1"}})
		if r.Execution.Status != p.ExecStaleRef || r.UpdatedSubtree == nil || d.clicks != 0 {
			t.Fatal(r)
		}
	}
}
func TestSemanticAndModal(t *testing.T) {
	e, d := setup()
	node := d.ui.Nodes[0]
	d.ui.Nodes = append(d.ui.Nodes, p.UINode{TestID: "row", Children: []p.UINode{{Ref: "@e2", Role: "button", Name: "Buy"}}})
	do := func(target p.Selector, want p.ExecutionStatus) {
		t.Helper()
		r := e.Execute(t.Context(), p.ActionRequest{Kind: p.ActionTap, Target: target})
		if r.Execution.Status != want || want != p.ExecApplied && r.UpdatedSubtree == nil {
			t.Fatal(r)
		}
	}
	do(p.Selector{Name: "Buy"}, p.ExecAmbiguousTarget)
	do(p.Selector{Name: "Buy", Role: "button", Within: &p.Selector{TestID: "row"}}, p.ExecApplied)
	if d.last.Target.Ref != "@e2" {
		t.Fatal(d.last)
	}
	do(p.Selector{Ref: "@e1", Fingerprint: &p.NodeFingerprint{ParentItem: "car"}}, p.ExecStaleRef)
	d.ui.SystemModal = &p.SystemModal{Status: p.OverlayBlockingInaccessible, Actions: []p.UINode{node}}
	do(p.Selector{Ref: "@e1"}, p.ExecBlocked)
	d.ui.SystemModal.Status = p.OverlayBlockingInteractable
	do(p.Selector{Ref: "@e2"}, p.ExecBlocked)
	do(p.Selector{TestID: "buy"}, p.ExecApplied)
	if d.clicks != 2 {
		t.Fatal(d.clicks)
	}
}

func TestSettleAndCursor(t *testing.T) {
	e, d := setup()
	req := p.ActionRequest{ActionID: "once", Wait: p.WaitSpec{Mode: p.WaitSettle}}
	r := e.Execute(t.Context(), req)
	o := r.Observation
	if r.Settle.Status != "settled" || o.Cursor != 3 || len(o.Events) != 3 || o.DroppedEvents != 1 || o.Events[0].Attribution != p.AttrDirect || o.Events[1].Attribution != p.AttrTemporal {
		t.Fatal(r)
	}
	o.Events[2].Fields["status"] = "mutated"
	if got := e.Events(t.Context(), 2); len(got.Events) != 1 || got.Events[0].Fields["status"] != "201" {
		t.Fatal(got)
	}
	if got := e.Execute(t.Context(), req); got.Observation.Events[2].Fields["status"] != "201" {
		t.Fatal(got)
	}
	d.animate = true
	req.ActionID = "next"
	req.Wait.BudgetMS = 60
	r = e.Execute(t.Context(), req)
	if r.Settle.Status != "budget_exhausted" || len(r.Settle.Pending) == 0 || len(r.Observation.UIDiff) == 0 || r.Settle.DurationMS > 250 {
		t.Fatal(r)
	}
	e, d = setup()
	d.hang = true
	req.ActionID = "timeout"
	req.Wait.BudgetMS = 10000
	r = e.Execute(t.Context(), req)
	if r.Settle.Status != "budget_exhausted" || r.Settle.DurationMS > 550 {
		t.Fatal(r)
	}
}

type pacedDevice struct {
	*device
	interval                time.Duration
	cachedCalls, freshCalls int
}

func (d *pacedDevice) DrainOSEvents(_ context.Context, epoch, since uint64) ([]p.ObservedEvent, uint64, error) {
	d.freshCalls++
	return d.device.DrainOSEvents(context.Background(), epoch, since)
}

func (d *pacedDevice) DrainOSEventsCached(_ context.Context, epoch, since uint64) ([]p.ObservedEvent, uint64, error) {
	d.cachedCalls++
	return nil, since, nil
}

func (d *pacedDevice) OSEventDrainInterval() time.Duration { return d.interval }

func TestOSEventPollingIsPaced(t *testing.T) {
	s := &p.SessionInfo{Identity: p.IdentityTuple{SessionID: "s", Epoch: 1}, ControlOwner: p.OwnerAgentControl}
	d := &pacedDevice{device: &device{ui: p.UISnapshot{Nodes: []p.UINode{{Ref: "@e1", Name: "Buy"}}}}, interval: time.Hour}
	e := NewExecutor(s, d, nil)
	r := e.Execute(t.Context(), p.ActionRequest{ActionID: "wait", Kind: p.ActionTap, Wait: p.WaitSpec{Mode: p.WaitSettle}})
	if r.Settle.Status != "settled" || d.cachedCalls != 1 || d.freshCalls != 0 {
		t.Fatalf("settle: cached=%d fresh=%d result=%+v", d.cachedCalls, d.freshCalls, r)
	}
	// Explicit event reads stay fresh regardless of the polling interval.
	e.Events(t.Context(), 0)
	if d.freshCalls != 1 || d.cachedCalls != 1 {
		t.Fatalf("events: cached=%d fresh=%d", d.cachedCalls, d.freshCalls)
	}
}

func TestUntil(t *testing.T) {
	for _, tc := range []struct {
		kind, expr, expected string
		want                 p.AssertionStatus
	}{
		{"visible", "Buy", "", p.AssertPassed}, {"not_visible", "Gone", "", p.AssertPassed},
		{"visible", "Gone", "", p.AssertFailed}, {"app_event", "purchased", "", p.AssertPassed},
		{"sql_equals", "db::select count(*) from purchases", "2", p.AssertPassed},
		{"net_status", "/buy", "201", p.AssertPassed}, {"net_status", "/buy", "500", p.AssertFailed},
	} {
		e, _ := setup()
		r := e.Execute(t.Context(), p.ActionRequest{Wait: p.WaitSpec{Mode: p.WaitUntil, Condition: &p.AssertionCondition{Kind: tc.kind, Expr: tc.expr, Expected: tc.expected, TimeoutMS: 60}}})
		if r.Assertion.Status != tc.want {
			t.Fatal(tc, r)
		}
	}
	e, _ := setup()
	e.app.(*bridge).caps = map[string]p.CapabilityDescriptor{"sql": {Status: p.CapUnsupported}}
	if r := e.Expect(t.Context(), p.AssertionCondition{Kind: "sql_equals"}, 0); r.Assertion.Status != p.AssertInconclusive {
		t.Fatal(r)
	}
	e.app = nil
	if r := e.Expect(t.Context(), p.AssertionCondition{Kind: "app_event"}, 0); r.Assertion.Status != p.AssertInconclusive {
		t.Fatal(r)
	}
}

func TestLaunchWithoutUI(t *testing.T) {
	noWDA := errors.New("WebDriverAgent session required")
	e, d := setup()
	d.inspectErr = noWDA
	req := p.ActionRequest{Kind: p.ActionLaunch, Text: "org.example", ActionID: "launch", Wait: p.WaitSpec{Mode: p.WaitAck}}
	r := e.Execute(t.Context(), req)
	if r.Execution.Status != p.ExecApplied || r.Observation.Coverage["ui"] != "unavailable" ||
		d.reads != 0 || d.clicks != 1 || d.last.Text != req.Text || d.last.Epoch != 1 {
		t.Fatal(r, d)
	}
	if r := e.Execute(t.Context(), req); !r.Execution.Deduplicated || d.clicks != 1 {
		t.Fatal(r, d)
	}
	for _, kind := range []p.ActionKind{p.ActionTap, p.ActionLaunch} {
		r := e.Execute(t.Context(), p.ActionRequest{Kind: kind, Target: p.Selector{TestID: "buy"}})
		if r.Execution.Status != p.ExecFailed || r.Execution.Error != noWDA.Error() || d.clicks != 1 {
			t.Fatal(r, d)
		}
	}
}

func TestLaunchWaitWithoutUI(t *testing.T) {
	for _, tc := range []struct {
		name      string
		wait      p.WaitSpec
		assertion p.AssertionStatus
		reads     int
	}{
		{"settle", p.WaitSpec{Mode: p.WaitSettle}, p.AssertNotRequested, 2},
		{"visible", p.WaitSpec{Mode: p.WaitUntil, Condition: &p.AssertionCondition{Kind: "visible", Expr: "Buy"}}, p.AssertInconclusive, 2},
		{"not visible", p.WaitSpec{Mode: p.WaitUntil, Condition: &p.AssertionCondition{Kind: "not_visible", Expr: "Gone"}}, p.AssertInconclusive, 2},
		{"event", p.WaitSpec{Mode: p.WaitUntil, Condition: &p.AssertionCondition{Kind: "app_event", Expr: "purchased", TimeoutMS: 100}}, p.AssertPassed, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, d := setup()
			d.inspectErr = errors.New("WebDriverAgent session required")
			r := e.Execute(t.Context(), p.ActionRequest{Kind: p.ActionLaunch, Wait: tc.wait})
			if r.Execution.Status != p.ExecApplied || d.clicks != 1 || d.reads != tc.reads ||
				r.Observation.Coverage["ui"] != "unavailable" || r.Assertion.Status != tc.assertion {
				t.Fatal(r, d)
			}
			if tc.wait.Mode == p.WaitSettle && (r.Settle.Status == "settled" || len(r.Settle.Pending) != 1 || r.Settle.Pending[0] != "ui") {
				t.Fatal(r.Settle)
			}
		})
	}
}

// "visible" wants the whole text. Whoever gave a part of it learns so.
func TestVisibleNamesTheTextThatContainsIt(t *testing.T) {
	for _, tc := range []struct{ kind, expr, want string }{
		{"visible", "Hello", `one that contains this is "Last: Added Hello"`},
		{"visible", "Bye", ""},
		{"not_visible", "Buy", ""},
	} {
		e, d := setup()
		d.ui.Nodes = append(d.ui.Nodes, p.UINode{Name: "Last: Added Hello, and more"}, p.UINode{Name: "Last: Added Hello"})
		r := e.Expect(t.Context(), p.AssertionCondition{Kind: tc.kind, Expr: tc.expr, TimeoutMS: 60}, 0)
		if r.Assertion.Status != p.AssertFailed || !strings.HasPrefix(r.Assertion.Reason, "condition timed out") ||
			strings.Contains(r.Assertion.Reason, "contains") != (tc.want != "") || !strings.Contains(r.Assertion.Reason, tc.want) {
			t.Errorf("%s %s: %+v", tc.kind, tc.expr, r.Assertion)
		}
	}
}
