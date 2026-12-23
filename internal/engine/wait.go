package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	p "clivm/internal/protocol"
)

const pollInterval = 25 * time.Millisecond

func waitNeedsUI(w p.WaitSpec) bool {
	return w.Mode == p.WaitSettle || w.Mode == p.WaitUntil && w.Condition != nil &&
		(w.Condition.Kind == "visible" || w.Condition.Kind == "not_visible")
}

func (e *Executor) wait(parent context.Context, w p.WaitSpec, before *p.UISnapshot, r *p.ActionResult) {
	if w.Mode == p.WaitAck {
		return
	}
	start := time.Now()
	defer func() { r.Settle.DurationMS = time.Since(start).Milliseconds() }()
	budget := 300 * time.Millisecond
	if w.Mode == p.WaitSettle {
		if w.BudgetMS > 0 {
			budget = time.Duration(min(int64(w.BudgetMS), 300)) * time.Millisecond
		}
		r.Settle.Status = "budget_exhausted"
		r.Settle.Pending = []string{"animation"}
	} else {
		budget = 3 * time.Second
		if ms := w.Condition.TimeoutMS; ms > 0 {
			budget = time.Duration(min(int64(ms), int64((1<<63-1)/time.Millisecond))) * time.Millisecond
		}
		r.Settle.Status = "timeout"
		r.Assertion = p.AssertionReport{Status: p.AssertFailed, Expected: w.Condition.Expected}
		if r.Assertion.Expected == "" {
			r.Assertion.Expected = w.Condition.Expr
		}
	}
	ctx, cancel := context.WithTimeout(parent, budget)
	defer cancel()
	if w.Mode == p.WaitUntil {
		if reason := e.unsupported(ctx, *w.Condition); reason != "" {
			r.Assertion.Status = p.AssertInconclusive
			r.Assertion.Reason = reason
			return
		}
	}
	var prev, last *p.UISnapshot
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		var ui *p.UISnapshot
		var err error
		if before != nil || waitNeedsUI(w) {
			ui, err = e.snapshot(ctx, p.UIQuery{Scope: "focused"})
			if err != nil {
				r.Observation.Coverage["ui"] = "unavailable"
			} else {
				r.Observation.Coverage["ui"] = "full"
				if before != nil {
					r.Observation.UIDiff = diff(before, ui)
				}
			}
		}
		e.drainPaced(ctx, r.Identity.ActionID, &r.Observation)
		if ctx.Err() != nil {
			break
		}
		if w.Mode == p.WaitSettle {
			if err != nil {
				r.Settle.Pending = []string{"ui"}
				return
			}
			if prev != nil && len(diff(prev, ui)) == 0 {
				r.Settle.Status = "settled"
				r.Settle.Pending = nil
				return
			}
			prev = ui
		} else {
			if ui != nil {
				last = ui
			}
			passed, actual, reason := e.check(ctx, *w.Condition, ui, r)
			r.Assertion.Actual = actual
			if ctx.Err() != nil {
				break
			}
			if reason != "" {
				r.Assertion.Status = p.AssertInconclusive
				r.Assertion.Reason = reason
				return
			}
			if passed {
				r.Assertion.Status = p.AssertPassed
				r.Settle.Status = "condition_met"
				return
			}
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	if w.Mode == p.WaitUntil {
		r.Assertion.Reason = "condition timed out"
		if near := containing(last, w.Condition.Expr); near != "" && w.Condition.Kind == "visible" {
			r.Assertion.Reason += fmt.Sprintf(". visible compares whole texts, and one that contains this is %q", near)
		}
		if parent.Err() != nil {
			r.Assertion.Status = p.AssertInconclusive
			r.Assertion.Reason = parent.Err().Error()
		}
	}
}

// containing finds the shortest text on the screen that has part in it.
func containing(ui *p.UISnapshot, part string) (near string) {
	if ui == nil || part == "" {
		return ""
	}
	look := func(n p.UINode) {
		for _, text := range []string{n.Name, n.Value} {
			if strings.Contains(text, part) && (near == "" || len(text) < len(near)) {
				near = text
			}
		}
	}
	visit(ui.Nodes, look)
	if m := ui.SystemModal; m != nil {
		look(p.UINode{Name: m.Title, Value: m.Message})
		visit(m.Actions, look)
	}
	return near
}

func eventCondition(kind string) bool { return kind == "app_event" || kind == "net_status" }

func (e *Executor) unsupported(ctx context.Context, c p.AssertionCondition) string {
	names := []string{c.Kind}
	var caps map[string]p.CapabilityDescriptor
	switch c.Kind {
	case "visible", "not_visible":
		names = append(names, "ui", "inspect_ui")
		caps = e.device.Capabilities(ctx)
	case "app_event", "net_status", "sql_equals":
		if e.app == nil || !e.app.Available(ctx) {
			return "app bridge unavailable"
		}
		caps = e.app.Capabilities(ctx)
		switch c.Kind {
		case "net_status":
			names = append(names, "network", "network_trace")
		case "app_event":
			names = append(names, "app_events")
		case "sql_equals":
			names = append(names, "sql", "live_sql")
		}
	}
	for _, key := range names {
		if cap, ok := caps[key]; ok {
			switch cap.Status {
			case p.CapUnsupported, p.CapDenied, p.CapTemporarilyUnavailable, p.CapUnknown, "unavailable":
				return fmt.Sprintf("%s: %s %s", key, cap.Status, cap.Reason)
			}
		}
	}
	return ""
}

func (e *Executor) check(ctx context.Context, c p.AssertionCondition, ui *p.UISnapshot, r *p.ActionResult) (ok bool, actual, reason string) {
	switch c.Kind {
	case "visible", "not_visible":
		if ui == nil {
			return false, "", "UI unavailable"
		}
		seen := false
		match := func(n p.UINode) {
			if c.Expr != "" && (n.Name == c.Expr || n.TestID == c.Expr || n.Ref == c.Expr || n.Value == c.Expr) {
				seen = true
			}
		}
		visit(ui.Nodes, match)
		if m := ui.SystemModal; m != nil {
			visit(m.Actions, match)
			seen = seen || c.Expr != "" && (m.Title == c.Expr || m.Message == c.Expr)
		}
		if !seen && ui.Truncated {
			return false, "", "incomplete UI snapshot"
		}
		return seen == (c.Kind == "visible"), fmt.Sprint(seen), ""
	case "sql_equals":
		// Expr is a scalar query, optionally prefixed with "database::".
		db, query, found := strings.Cut(c.Expr, "::")
		if !found {
			db, query = "", c.Expr
		}
		rows, err := e.app.QueryLiveSQL(ctx, db, query)
		if err != nil {
			return false, "", err.Error()
		}
		r.Observation.Coverage["db"] = "in_process"
		if len(rows) == 0 {
			return false, "no rows", ""
		}
		if len(rows) != 1 || len(rows[0]) != 1 {
			return false, "", "expected a scalar SQL result"
		}
		for _, v := range rows[0] {
			actual = fmt.Sprint(v)
			if b, ok := v.([]byte); ok {
				actual = string(b)
			}
			return actual == c.Expected, actual, ""
		}
	case "app_event", "net_status":
		if r.Observation.Coverage["app"] != "full" {
			return false, "", "app events unavailable"
		}
		for _, ev := range r.Observation.Events {
			if !e.appEvents[ev.Seq] {
				continue
			}
			if id := r.Identity.ActionID; id != "" && (ev.Attribution == p.AttrBackground || ev.ActionID != "" && ev.ActionID != id || ev.Fields["action_id"] != "" && ev.Fields["action_id"] != id) {
				continue
			}
			f := ev.Fields
			if c.Kind == "net_status" {
				if ev.Category != "network" || !(strings.Contains(ev.Summary, c.Expr) || strings.Contains(f["url"], c.Expr) || strings.Contains(f["path"], c.Expr)) {
					continue
				}
				actual = f["status"]
				if actual == "" {
					actual = f["status_code"]
				}
				if actual != "" && (actual == c.Expected || c.Expected == "") {
					return true, actual, ""
				}
			} else if c.Expr == "" || slices.Contains([]string{ev.Summary, ev.Category, f["name"], f["event"]}, c.Expr) {
				actual = f["value"]
				if actual == "" {
					actual = ev.Summary
				}
				if c.Expected == "" || actual == c.Expected {
					return true, actual, ""
				}
			}
		}
	}
	return false, actual, ""
}
