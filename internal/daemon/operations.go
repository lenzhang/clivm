package daemon

import (
	"context"
	"encoding/json"
	"maps"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
)

func (s *session) bridge(ctx context.Context) bool { return s.app != nil && s.app.Available(ctx) }
func (s *session) capabilities(ctx context.Context) p.CapabilityReport {
	caps := make(map[string]p.CapabilityDescriptor)
	l := s.provider.LifecycleCapabilities()
	for k, v := range map[string]p.CapabilityStatus{"cold_boot": l.ColdBoot, "pause_resume": l.PauseResume, "disk_clone": l.DiskClone, "save_restore": l.SaveRestore, "concurrent_memory_fork": l.ConcurrentMemoryFork} {
		if v != "" {
			caps[k] = p.CapabilityDescriptor{Status: v, Source: s.info.Provider}
		}
	}
	maps.Copy(caps, s.device.Capabilities(ctx))
	if s.bridge(ctx) {
		maps.Copy(caps, s.app.Capabilities(ctx))
	}
	return p.CapabilityReport{SessionID: s.info.Identity.SessionID, Platform: s.info.Target, Execution: s.info.Execution, Provider: s.info.Provider, AppBuild: s.info.AppBuildID, Capabilities: caps}
}

func (s *session) deploy(ctx context.Context, req p.DeployRequest) (p.DeployResponse, error) {
	if req.Mode == "" {
		req.Mode = p.DeployUpgrade
	}
	report, err := s.device.DeployApp(ctx, req.ArtifactPath, req.Mode)
	if err != nil {
		return p.DeployResponse{}, err
	}
	s.exec.InvalidateUI()
	if report.AppID != "" {
		s.info.AppID = report.AppID
	} else if req.AppID != "" {
		s.info.AppID = req.AppID
	}
	s.info.AppBuildID, s.info.AppPID = report.BuildID, report.PID
	return p.DeployResponse{Session: s.info, AppID: s.info.AppID, BuildID: report.BuildID, PID: report.PID, Replaced: report.Replaced, DurationMS: report.DurationMS}, nil
}

// The protocol declares this response by name without a Go definition.
type StateRootsResponse struct {
	Roots []adapters.StateRootInfo `json:"roots"`
}

func (s *session) sql(ctx context.Context, req p.SQLQueryRequest) (p.SQLQueryResponse, error) {
	var rows []map[string]any
	var err error
	switch req.Source {
	case "", "auto", "app_bridge":
		if s.bridge(ctx) {
			rows, err = s.app.QueryLiveSQL(ctx, req.DBPath, req.Query)
			return p.SQLQueryResponse{Source: "app_bridge", Consistency: "in_process", Rows: rows}, err
		}
		if req.Source == "app_bridge" {
			return p.SQLQueryResponse{}, unsupported("app bridge unavailable")
		}
	case "sandbox":
	default:
		return p.SQLQueryResponse{}, invalid("unknown SQL source")
	}
	rows, err = s.device.QuerySQLiteReadOnly(ctx, req.RootAlias, req.DBPath, req.Query)
	return p.SQLQueryResponse{Source: "sandbox", Consistency: "online_backup", Rows: rows}, err
}

func (s *session) fixture(ctx context.Context, req p.FixtureRequest) (p.FixtureResponse, error) {
	r := p.FixtureResponse{Name: req.Name}
	if !s.bridge(ctx) {
		return r, unsupported("app bridge unavailable")
	}
	var err error
	switch req.Operation {
	case "apply":
		err = s.app.ApplyFixture(ctx, req.Name, req.Params)
		r.Applied = err == nil
	case "verify":
		r.Verified, r.Detail, err = s.app.VerifyFixture(ctx, req.Name)
	default:
		err = invalid("unknown fixture operation")
	}
	return r, err
}
func (s *session) clock(ctx context.Context, req p.ClockRequest) (p.ClockResponse, error) {
	r := p.ClockResponse{Scope: "application"}
	if !s.bridge(ctx) {
		return r, unsupported("app bridge unavailable")
	}
	var err error
	switch req.Operation {
	case "freeze":
		r.CurrentTime = time.Now()
		if req.FreezeAt != "" {
			r.CurrentTime, err = time.Parse(time.RFC3339Nano, req.FreezeAt)
			if err != nil {
				return r, invalid(err.Error())
			}
		}
		err = s.app.FreezeClock(ctx, r.CurrentTime)
	case "advance":
		delta := time.Duration(req.AdvanceMS) * time.Millisecond
		if delta.Milliseconds() != req.AdvanceMS {
			return r, invalid("clock duration overflow")
		}
		r.CurrentTime, err = s.app.AdvanceClock(ctx, delta)
	default:
		err = invalid("unknown clock operation")
	}
	return r, err
}

func (s *session) batch(ctx context.Context, req p.BatchRequest) (p.BatchResult, error) {
	b := p.BatchResult{SessionID: s.info.Identity.SessionID, Epoch: s.info.Identity.Epoch, Total: len(req.Steps)}
	if req.SessionID != "" && req.SessionID != b.SessionID {
		return b, invalid("session mismatch")
	}
	// Repeating a cached action with a large subtree can amplify a small
	// request. Stop before dispatching any more steps once the response is full.
	const maxBatchBytes = 32 << 20
	size := 0
	since := s.info.EventCursor
	for i, step := range req.Steps {
		if ctx.Err() != nil {
			return b, ctx.Err()
		}
		if size >= maxBatchBytes {
			b.AbortedAt = i + 1
			break
		}
		var r p.ActionResult
		switch {
		case step.Action != nil:
			action := *step.Action
			if step.Expect != nil {
				action.Wait = p.WaitSpec{Mode: p.WaitUntil, Condition: step.Expect}
			}
			since = s.info.EventCursor
			r = s.exec.Execute(ctx, action)
		case step.Expect != nil:
			r = s.exec.Expect(ctx, *step.Expect, since)
		default:
			return b, invalid("empty batch step")
		}
		data, err := json.Marshal(r)
		if err != nil {
			return b, err
		}
		size += len(data)
		b.StepResults = append(b.StepResults, r)
		b.Completed++
		if req.FailFast && (r.Execution.Status != p.ExecApplied || r.Assertion.Status == p.AssertFailed || r.Assertion.Status == p.AssertInconclusive) {
			b.AbortedAt = i + 1
			break
		}
	}
	return b, nil
}
