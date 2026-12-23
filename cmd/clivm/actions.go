package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"clivm/internal/client"
	p "clivm/internal/protocol"
)

var pointArg = regexp.MustCompile(`^\d+,\d+$`)

func point(s string) (*p.Rect, error) {
	if s == "" {
		return nil, nil
	}
	x, y, ok := strings.Cut(s, ",")
	a, e1 := strconv.Atoi(x)
	b, e2 := strconv.Atoi(y)
	if !ok || e1 != nil || e2 != nil {
		return nil, fmt.Errorf("invalid point %q, expected x,y", s)
	}
	return &p.Rect{X: a, Y: b}, nil
}

func (c *command) act() (any, error) {
	f := c.flags
	a := p.ActionRequest{}
	f.StringVar(&a.ActionID, "action-id", "", "stable deduplication ID")
	f.Uint64Var(&a.Epoch, "epoch", 0, "expected session epoch")
	f.BoolVar(&a.Idempotent, "idempotent", false, "mark action safe to repeat")
	f.StringVar(&a.Target.Ref, "ref", "", "UI handle")
	f.StringVar(&a.Target.Role, "role", "", "semantic role")
	f.StringVar(&a.Target.Name, "name", "", "semantic name")
	f.StringVar(&a.Target.TestID, "test-id", "", "semantic test ID")
	f.StringVar(&a.Text, "text", "", "text to enter")
	f.StringVar(&a.Key, "key", "", "key to press")
	from := f.String("from", "", "start x,y")
	to := f.String("to", "", "end x,y")
	observe := f.String("observe", "", "comma-separated observation categories")
	wait := f.String("wait", "settle", "ack, settle or until")
	budget := f.Duration("budget", 300*time.Millisecond, "settle budget (capped at 300ms)")
	until := f.String("until", "", "kind:expr (default visible)")
	expected := f.String("expected", "", "expected assertion value")
	timeout := f.Duration("timeout", 5*time.Second, "assertion timeout")
	pos, err := c.parse()
	if err != nil {
		return nil, err
	}
	kinds := []string{"tap", "type", "swipe", "key", "back", "scroll", "launch"}
	if len(pos) > 1 && !slices.Contains(kinds, pos[0]) && c.session == "" {
		c.session, pos = pos[0], pos[1:]
	}
	if len(pos) == 0 || !slices.Contains(kinds, pos[0]) {
		return nil, fmt.Errorf("act requires one of %s", strings.Join(kinds, ", "))
	}
	a.Kind, pos = p.ActionKind(pos[0]), pos[1:]
	take := func(dest *string) {
		if len(pos) > 0 && *dest == "" {
			*dest, pos = pos[0], pos[1:]
		}
	}
	switch a.Kind {
	case p.ActionTap, p.ActionType:
		// A tap also takes guest screen coordinates, as in tap 180,400.
		if a.Kind == p.ActionTap && len(pos) > 0 && *from == "" && pointArg.MatchString(pos[0]) {
			take(from)
		}
		if a.Target.TestID == "" && a.Target.Role == "" && a.Target.Name == "" && *from == "" {
			take(&a.Target.Ref)
		}
		if a.Target == (p.Selector{}) && (a.Kind == p.ActionType || *from == "") {
			return nil, errors.New("specify a ref or semantic selector, or for tap the screen point x,y")
		}
		if a.Kind == p.ActionType {
			take(&a.Text)
			if a.Text == "" {
				return nil, errors.New("type requires text")
			}
		}
	case p.ActionLaunch:
		take(&a.Text)
	case "back":
		if a.Key != "" {
			return nil, errors.New("back does not accept --key")
		}
		a.Kind, a.Key = p.ActionKey, "Back"
	case p.ActionKey:
		take(&a.Key)
		if a.Key == "" {
			return nil, errors.New("key required")
		}
	case p.ActionSwipe, p.ActionScroll:
		take(from)
		take(to)
		if *to == "" || (*from == "" && a.Target == (p.Selector{})) {
			return nil, errors.New("gesture requires --to x,y and either --from x,y or a target selector")
		}
	}
	if len(pos) > 0 {
		return nil, errors.New("unexpected action arguments")
	}
	if a.From, err = point(*from); err != nil {
		return nil, err
	}
	if a.To, err = point(*to); err != nil {
		return nil, err
	}
	a.Observe = list(*observe)
	if *until != "" {
		kind, expr, ok := strings.Cut(*until, ":")
		if !ok {
			kind, expr = "visible", *until
		}
		if kind == "" || expr == "" || *timeout < time.Millisecond {
			return nil, errors.New("invalid assertion or timeout")
		}
		a.Wait.Condition = &p.AssertionCondition{Kind: kind, Expr: expr, Expected: *expected, TimeoutMS: int(timeout.Milliseconds())}
		*wait = "until"
	}
	a.Wait.Mode = p.WaitMode(*wait)
	switch a.Wait.Mode {
	case p.WaitSettle:
		if *budget < time.Millisecond {
			return nil, errors.New("budget must be at least 1ms")
		}
		a.Wait.BudgetMS = int(budget.Milliseconds())
	case p.WaitUntil:
		if a.Wait.Condition == nil {
			return nil, errors.New("--wait until requires --until")
		}
	case p.WaitAck:
	default:
		return nil, errors.New("unknown wait mode")
	}
	sid, err := c.resolve()
	if err != nil {
		return nil, err
	}
	if a.ActionID == "" {
		a.ActionID = rand.Text()
	}
	r, err := c.daemon.Act(c.ctx, sid, a)
	if err != nil {
		return nil, fmt.Errorf("action_id=%s: %w", a.ActionID, err)
	}
	c.failed = a.Wait.Condition != nil && r.Assertion.Status != p.AssertPassed
	return r, nil
}

func (c *command) batch() (any, error) {
	file := c.flags.String("file", "", "batch file or - for stdin")
	fast := c.flags.Bool("fail-fast", true, "abort after first failure")
	pos, err := c.parse()
	if err != nil {
		return nil, err
	}
	if *file == "" && len(pos) > 0 {
		*file, pos = pos[len(pos)-1], pos[:len(pos)-1]
	}
	if len(pos) > 1 || len(pos) == 1 && c.session != "" {
		return nil, errors.New("do [session] FILE|-")
	}
	if len(pos) == 1 {
		c.session = pos[0]
	}
	var data []byte
	switch {
	case *file == "":
		return nil, errors.New("do requires a batch file or - for stdin")
	case *file == "-":
		data, err = io.ReadAll(c.stdin)
		c.input = data
	case strings.HasPrefix(*file, "{") || strings.HasPrefix(*file, "["):
		data = []byte(*file)
	default:
		data, err = os.ReadFile(*file)
	}
	if err != nil {
		return nil, err
	}
	b, err := client.ParseBatch(data)
	if err != nil {
		return nil, err
	}
	if c.session == "" {
		c.session = b.SessionID
	}
	sid, err := c.resolve()
	directed := slices.ContainsFunc(b.Steps, func(s p.BatchStep) bool { return s.On != "" })
	if directed {
		var many *several
		if c.fanned || errors.As(err, &many) {
			return nil, errors.New("these steps name their sessions with on, so give do no more than one session, for the steps without")
		}
		for i, step := range b.Steps {
			if step.On == "" && err != nil {
				return nil, fmt.Errorf("step %d needs on: NAME, as there is no default session", i+1)
			}
			if step.On == p.AllSessions || strings.Contains(step.On, ",") {
				return nil, fmt.Errorf("step %d can run on one session only", i+1)
			}
		}
	} else if err != nil {
		return nil, err
	}
	c.flags.Visit(func(f *flag.Flag) {
		if f.Name == "fail-fast" {
			b.FailFast = *fast
		}
	})
	for _, step := range b.Steps {
		if a := step.Action; a != nil {
			a.SessionID = sid
			if a.ActionID == "" {
				a.ActionID = rand.Text()
			}
			if a.Wait.Mode == "" {
				a.Wait.Mode = p.WaitSettle
				if a.Wait.BudgetMS == 0 {
					a.Wait.BudgetMS = 300
				}
			}
		}
	}
	do := func() (p.BatchResult, error) { return c.daemon.Do(c.ctx, sid, b) }
	if directed {
		do = func() (p.BatchResult, error) { return c.doSeveral(b, sid) }
	}
	result, err := do()
	if err != nil {
		return nil, err
	}
	c.failed = result.Completed != len(b.Steps)
	for i, step := range b.Steps {
		if step.Expect != nil || step.Action != nil && step.Action.Wait.Condition != nil {
			if i >= len(result.StepResults) || result.StepResults[i].Assertion.Status != p.AssertPassed {
				c.failed = true
			}
		}
	}
	return result, nil
}

func (c *command) nested(name string) (any, error) {
	var sql p.SQLQueryRequest
	var params string
	var verbs []string
	switch name {
	case "state":
		verbs = []string{"roots", "sql"}
		c.flags.StringVar(&sql.DBPath, "db", "", "database path")
		c.flags.StringVar(&sql.RootAlias, "root", "", "state root alias")
		c.flags.StringVar(&sql.Source, "source", "auto", "auto, app_bridge or sandbox")
		c.flags.StringVar(&sql.Query, "query", "", "read-only SQL")
	case "clock":
		verbs = []string{"freeze", "advance"}
	case "fixture":
		verbs = []string{"apply", "verify"}
		c.flags.StringVar(&params, "params", "", "fixture params as JSON object")
	}
	pos, err := c.parse()
	if err != nil {
		return nil, err
	}
	if len(pos) > 1 && !slices.Contains(verbs, pos[0]) && c.session == "" {
		c.session, pos = pos[0], pos[1:]
	}
	if len(pos) == 0 || !slices.Contains(verbs, pos[0]) {
		return nil, fmt.Errorf("%s requires %s", name, strings.Join(verbs, " or "))
	}
	verb, pos := pos[0], pos[1:]
	n := 1
	if verb == "roots" {
		n = 0
	}
	if verb == "sql" {
		n = 0
		if sql.DBPath == "" {
			n++
		}
		if sql.Query == "" {
			n++
		}
	}
	sid, pos, err := c.operands(pos, n)
	if err != nil {
		return nil, err
	}
	switch verb {
	case "roots":
		return c.daemon.StateRoots(c.ctx, sid)
	case "sql":
		if sql.DBPath == "" {
			sql.DBPath, pos = pos[0], pos[1:]
		}
		if sql.Query == "" {
			sql.Query = pos[0]
		}
		return c.daemon.StateSQL(c.ctx, sid, sql)
	case "apply", "verify":
		req := p.FixtureRequest{Operation: verb, Name: pos[0]}
		if params != "" {
			if err := json.Unmarshal([]byte(params), &req.Params); err != nil {
				return nil, err
			}
		}
		r, err := c.daemon.Fixture(c.ctx, sid, req)
		c.failed = verb == "verify" && !r.Verified || verb == "apply" && !r.Applied
		return r, err
	default:
		req := p.ClockRequest{Operation: verb, Scope: "application"}
		if verb == "freeze" {
			if _, err := time.Parse(time.RFC3339Nano, pos[0]); err != nil {
				return nil, err
			}
			req.FreezeAt = pos[0]
		} else {
			duration, err := time.ParseDuration(pos[0])
			if err != nil || duration < time.Millisecond {
				return nil, errors.New("advance requires a positive duration of at least 1ms")
			}
			req.AdvanceMS = duration.Milliseconds()
		}
		return c.daemon.Clock(c.ctx, sid, req)
	}
}
