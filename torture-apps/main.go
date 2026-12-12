// Command torture-apps exercises the provider without a daemon or GUI.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	p "clivm/internal/protocol"
	"clivm/internal/providers"
	"clivm/internal/providers/torture"
)

// settle observes only the submit subtree. Require a real countdown tick
// while observing a stable button, even with an active network stream.
func settle(ctx context.Context, a *torture.Instance, epoch uint64) (p.SettleReport, error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	var rev uint64
	var countdown string
	for {
		s, err := a.InspectUI(ctx, epoch, p.UIQuery{})
		if err != nil {
			return p.SettleReport{}, err
		}
		var next uint64
		var value string
		for _, n := range s.Nodes {
			switch n.Ref {
			case "@e_submit":
				next = n.SubtreeRevision
			case "@e_countdown":
				value = n.Value
			}
		}
		if next != 0 && next == rev && countdown != "" && countdown != value {
			return p.SettleReport{Status: "settled", DurationMS: time.Since(start).Milliseconds(), Pending: []string{"animation", "websocket", "polling"}}, nil
		}
		rev, countdown = next, value
		select {
		case <-ctx.Done():
			return p.SettleReport{Status: "budget_exhausted"}, ctx.Err()
		case <-tick.C:
		}
	}
}

func run(ctx context.Context) (result p.ActionResult, err error) {
	r := torture.NewProvider()
	const id = "ground-truth"
	h, err := r.Create(ctx, providers.InstanceSpec{InstanceID: id, Headless: true})
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, r.Destroy(context.Background(), h.InstanceID)) }()
	if err = r.Start(ctx, id); err != nil {
		return result, err
	}
	a, err := r.Instance(id)
	if err != nil {
		return result, err
	}
	b, err := r.VerifyRestoreBarrier(ctx, id)
	if err != nil {
		return result, err
	}
	if !b.ChannelOK || !b.NetworkResetOK || !b.GraphicsCanaryOK || b.FailureReason != "" {
		return result, fmt.Errorf("barrier failed: %+v", b)
	}
	epoch := a.Epoch()
	result.Identity = p.IdentityTuple{EnvironmentID: "torture", InstanceID: id, SessionID: id, Epoch: epoch, ActionID: "order-1"}
	_, cursor, err := a.DrainAppEvents(ctx, epoch, 0)
	if err != nil {
		return result, err
	}
	result.Execution, err = a.PerformAction(ctx, epoch, p.ActionRequest{Kind: p.ActionTap, ActionID: result.Identity.ActionID, Epoch: epoch, SessionID: id, Target: p.Selector{Ref: "@e_submit"}})
	if err != nil {
		return result, err
	}
	result.Settle, err = settle(ctx, a, epoch)
	if err != nil {
		return result, err
	}
	events, cursor, err := a.DrainAppEvents(ctx, epoch, cursor)
	if err != nil {
		return result, err
	}
	result.Observation = p.ObservationReport{Coverage: map[string]string{"network": "app_instrumented", "db": "online_backup"}, Cursor: cursor, Events: events}
	var noise, submitted, socket bool
	for _, e := range events {
		switch {
		case e.Attribution == p.AttrBackground && e.Fields["status"] == "500":
			noise = true
		case e.Fields["protocol"] == "websocket":
			socket = true
		case e.Attribution == p.AttrDirect && e.ActionID == result.Identity.ActionID && e.Fields["status"] == "201":
			submitted = true
		}
	}
	rows, err := a.QuerySQLiteReadOnly(ctx, "@sandbox", "app.db", "SELECT count(*) AS n FROM orders")
	if err != nil {
		return result, err
	}
	if !noise || !socket || !submitted || len(rows) != 1 || rows[0]["n"] != float64(1) {
		return result, fmt.Errorf("unexpected events or order count: %v %v", events, rows)
	}
	result.Assertion = p.AssertionReport{Status: p.AssertPassed, Expected: "1", Actual: fmt.Sprint(rows[0]["n"])}
	return result, nil
}

func main() {
	result, err := run(context.Background())
	if err == nil {
		err = json.NewEncoder(os.Stdout).Encode(result)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
