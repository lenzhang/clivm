// Package engine serializes device actions and observations for a single lease epoch.
package engine

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
)

// Executor belongs to one session epoch. The daemon serializes lifecycle and
// owner changes with calls here, and replaces the executor on reset.
type Executor struct {
	mu                  sync.Mutex
	session             *p.SessionInfo
	device              adapters.DeviceAdapter
	app                 adapters.AppAdapter
	handles             map[string]binding
	results             map[string][]byte
	cacheBytes          int
	osCursor, appCursor uint64
	// lastOSDrain and osCoverage pace OS event polling.
	lastOSDrain time.Time
	osCoverage  string
	history     []p.ObservedEvent
	appEvents   map[uint64]bool
}

func NewExecutor(session *p.SessionInfo, device adapters.DeviceAdapter, app adapters.AppAdapter) *Executor {
	e := &Executor{session: session, device: device, app: app, results: make(map[string][]byte), appEvents: make(map[uint64]bool)}
	if session.Identity.Epoch > 1 {
		e.handles = make(map[string]binding)
	}
	return e
}

func (e *Executor) result(id string) p.ActionResult {
	identity := e.session.Identity
	identity.ActionID = id
	return p.ActionResult{
		Identity:    identity,
		Execution:   p.ExecutionReport{Status: p.ExecFailed},
		Assertion:   p.AssertionReport{Status: p.AssertNotRequested},
		Settle:      p.SettleReport{Status: "ack_only"},
		Observation: p.ObservationReport{Coverage: map[string]string{}, Cursor: e.session.EventCursor},
	}
}

// Never evict an action ID within its epoch. Apply backpressure before another
// dispatch if the serialized replay log has reached its per-session limit.
const maxReplayBytes = 32 << 20

func (e *Executor) Execute(ctx context.Context, req p.ActionRequest) (r p.ActionResult) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if req.ActionID == "" {
		req.ActionID = rand.Text()
	}
	r = e.result(req.ActionID)
	if owner := e.session.ControlOwner; owner == p.OwnerHumanControl || owner == p.OwnerResyncUI {
		r.Execution.Status = p.ExecPausedByHuman
		return
	}
	if req.SessionID != "" && req.SessionID != r.Identity.SessionID || req.Epoch != 0 && req.Epoch != r.Identity.Epoch {
		r.Execution.Status = p.ExecStaleRef
		r.Execution.Error = "session or epoch mismatch"
		return
	}
	req.SessionID, req.Epoch = r.Identity.SessionID, r.Identity.Epoch
	if cached, ok := e.results[req.ActionID]; ok {
		if json.Unmarshal(cached, &r) != nil {
			r.Execution = p.ExecutionReport{Status: p.ExecOutcomeUnknown, Error: "cached response unavailable"}
		}
		r.Execution.Deduplicated = true
		return
	}
	if e.cacheBytes >= maxReplayBytes {
		r.Execution.Error = "epoch action log full; reset required"
		return
	}
	if err := validateWait(&req.Wait); err != nil {
		r.Execution.Error = err.Error()
		return
	}
	if ctx.Err() != nil {
		r.Execution.Error = ctx.Err().Error()
		return
	}
	// Launching an app by ID needs no UI. A wait may still benefit from
	// a baseline, even if the UI service only becomes ready after launch.
	needsUI := req.Kind != p.ActionLaunch || req.Target != (p.Selector{})
	var before *p.UISnapshot
	var err error
	r.Observation.Coverage["ui"] = "unavailable"
	if needsUI || waitNeedsUI(req.Wait) {
		before, err = e.snapshot(ctx, p.UIQuery{Scope: "focused"})
		if err != nil && needsUI {
			r.Execution.Error = err.Error()
			return
		}
		if before != nil {
			r.Observation.Coverage["ui"] = "full"
		}
	}
	defer func() {
		data, _ := json.Marshal(r)
		e.results[req.ActionID] = data
		e.cacheBytes += len(data) + len(req.ActionID) + 64
	}()
	if before != nil {
		if status := e.target(before, &req); status != "" {
			r.Execution.Status = status
			r.UpdatedSubtree = before
			return
		}
	}
	if req.Wait.Mode == p.WaitUntil && eventCondition(req.Wait.Condition.Kind) {
		// Do not count a queued event from before the action as its success.
		e.drainPaced(ctx, "", nil)
		r.Observation.Cursor = e.session.EventCursor
	}
	if ctx.Err() != nil {
		r.Execution.Error = ctx.Err().Error()
		return
	}
	start := time.Now()
	r.Execution, err = e.device.PerformAction(ctx, req.Epoch, req)
	if r.Execution.DurationMS == 0 {
		r.Execution.DurationMS = time.Since(start).Milliseconds()
	}
	if err != nil {
		if r.Execution.Status == "" || r.Execution.Status == p.ExecApplied {
			r.Execution.Status = p.ExecOutcomeUnknown
		}
		r.Execution.Error = err.Error()
		return
	}
	if r.Execution.Status == "" {
		r.Execution.Status = p.ExecApplied
	}
	if r.Execution.Status == p.ExecApplied {
		e.wait(ctx, req.Wait, before, &r)
	}
	return
}

func validateWait(w *p.WaitSpec) error {
	if w.Mode == "" {
		w.Mode = p.WaitAck
		if w.Condition != nil {
			w.Mode = p.WaitUntil
		}
	}
	switch w.Mode {
	case p.WaitAck, p.WaitSettle:
		return nil
	case p.WaitUntil:
		if w.Condition == nil {
			return errors.New("until requires a condition")
		}
		switch w.Condition.Kind {
		case "visible", "not_visible", "app_event", "net_status", "sql_equals":
			return nil
		}
	}
	return errors.New("unknown wait mode or condition")
}

// Expect evaluates a standalone batch assertion without injecting any input.
func (e *Executor) Expect(ctx context.Context, c p.AssertionCondition, since uint64) p.ActionResult {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.result("")
	r.Execution.Status = p.ExecApplied
	w := p.WaitSpec{Mode: p.WaitUntil, Condition: &c}
	if err := validateWait(&w); err != nil {
		r.Assertion = p.AssertionReport{Status: p.AssertInconclusive, Reason: err.Error()}
		return r
	}
	if eventCondition(c.Kind) {
		r.Observation.Events = e.after(since)
	}
	e.wait(ctx, w, nil, &r)
	return r
}
