package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"clivm/internal/client"
	p "clivm/internal/protocol"
)

// several is what a command returns when its session operand names more than
// one, as in "sender,receiver" or "all". The command then runs once for each.
type several struct{ refs []string }

func (s *several) Error() string {
	return "this command works on one session, not on " + strings.Join(s.refs, ", ")
}

// resolve returns the session a command works on.
func (c *command) resolve() (string, error) {
	if c.only != "" {
		return c.only, nil
	}
	ref, err := client.ResolveSession(c.session)
	if err == nil && (ref == p.AllSessions || strings.Contains(ref, ",")) {
		return "", &several{strings.Split(ref, ",")}
	}
	return ref, err
}

// outFile keeps sessions that write a file each from writing the same one:
// shot.png becomes shot-sender.png.
func (c *command) outFile(path string) string {
	if !c.fanned || path == "" {
		return path
	}
	ext := filepath.Ext(path)
	return c.outName(strings.TrimSuffix(path, ext)) + ext
}

func (c *command) outName(name string) string {
	if c.fanned {
		name += "-" + c.only
	}
	return name
}

// ending reminds of a lease that soon runs out.
func (c *command) ending() string {
	sid, end := c.daemon.SessionEnds()
	if sid == "" {
		return ""
	}
	return fmt.Sprintf("clivm: session %s ends at %s. clivm extend %[1]s keeps it.\n", sid, end.Local().Format("15:04"))
}

// outcome is the result of a command for one of several sessions.
type outcome struct {
	Session string      `json:"session"`
	Result  any         `json:"result,omitempty"`
	Error   *p.APIError `json:"error,omitempty"`
	code    int
	note    string
}

type outcomes []outcome

// each runs the command for every session at the same time.
func (c *command) each(name string, refs []string) (outcomes, error) {
	refs, err := c.expand(refs)
	if err != nil {
		return nil, err
	}
	out := make(outcomes, len(refs))
	subs := make([]*command, len(refs))
	for i, ref := range refs {
		subs[i] = newCommand(c.ctx, name, c.args, bytes.NewReader(c.input), c.json)
		subs[i].only, subs[i].fanned = ref, true
	}
	var wg sync.WaitGroup
	for i, sub := range subs {
		wg.Go(func() {
			result, err := sub.execute(name)
			out[i] = outcome{Session: sub.only, Result: result, code: exitCode(name, result, sub.failed), note: sub.ending()}
			if err != nil {
				out[i].Result, out[i].Error, out[i].code = nil, apiError(err), 1
			}
		})
	}
	wg.Wait()
	return out, nil
}

// expand replaces "all" with the sessions that this directory started.
func (c *command) expand(refs []string) ([]string, error) {
	if !slices.Contains(refs, p.AllSessions) {
		seen := make(map[string]bool)
		for _, ref := range refs {
			if ref == "" || seen[ref] {
				return nil, fmt.Errorf("name every session once: %q", strings.Join(refs, ","))
			}
			seen[ref] = true
		}
		return refs, nil
	}
	if len(refs) > 1 {
		return nil, fmt.Errorf("%s cannot be combined with other sessions", p.AllSessions)
	}
	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	sessions, err := c.daemon.Sessions(c.ctx)
	if err != nil {
		return nil, err
	}
	sessions = slices.DeleteFunc(sessions, func(s p.SessionInfo) bool { return s.WorkspaceDir != dir })
	if len(sessions) == 0 {
		return nil, fmt.Errorf("no session was started in %s. clivm ps --all lists the others", dir)
	}
	slices.SortFunc(sessions, func(a, b p.SessionInfo) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), a.CreatedAt.Compare(b.CreatedAt))
	})
	refs = nil
	for _, s := range sessions {
		refs = append(refs, cmp.Or(s.Name, s.Identity.SessionID))
	}
	return refs, nil
}

func (o outcomes) print(asJSON bool, out, stderr io.Writer) int {
	code := 0
	for _, r := range o {
		if r.code == 1 || code == 0 {
			code = r.code
		}
	}
	if asJSON {
		if err := json.NewEncoder(out).Encode(o); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return code
	}
	for _, r := range o {
		fmt.Fprint(stderr, r.note)
		if r.Error != nil {
			fmt.Fprintf(stderr, "clivm: %s: %s\n", r.Session, r.Error.Message)
			continue
		}
		text, err := render(r.Result, false)
		if err != nil {
			fmt.Fprintf(stderr, "clivm: %s: %v\n", r.Session, err)
			code = 1
			continue
		}
		fmt.Fprintf(out, "== %s ==\n%s\n", r.Session, text)
	}
	return code
}

func apiError(err error) *p.APIError {
	var remote *client.HTTPError
	if errors.As(err, &remote) {
		return &remote.APIError
	}
	return &p.APIError{Code: "cli", Message: err.Error()}
}

// upSeveral starts equal guests at the same time. A test that needs all of
// them has no use for some, so if one fails the others end again.
func (c *command) upSeveral(req p.UpRequest, names []string) (outcomes, error) {
	seen := make(map[string]bool)
	for _, name := range names {
		if err := p.CheckSessionName(name); err != nil {
			return nil, err
		}
		if seen[name] {
			return nil, fmt.Errorf("--as names %s twice", name)
		}
		seen[name] = true
	}
	began := time.Now()
	ctx, cancel := context.WithCancel(c.ctx)
	defer cancel()
	out := make(outcomes, len(names))
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		req := req
		req.SessionName = name
		wg.Go(func() {
			s, err := c.daemon.Up(ctx, req)
			if err != nil {
				if ctx.Err() == nil || c.ctx.Err() != nil {
					errs[i] = fmt.Errorf("%s did not start: %w", name, err)
				}
				cancel()
				return
			}
			out[i] = outcome{Session: name, Result: s, code: exitCode("up", s, false)}
		})
	}
	wg.Wait()
	if ctx.Err() == nil {
		return out, client.ClearSession()
	}
	ended, err := c.endStarted(names, req.WorkspaceDir, began)
	errs = append(errs, err)
	if len(ended) > 0 {
		errs = append(errs, fmt.Errorf("ended %s again", strings.Join(ended, ", ")))
	}
	return nil, errors.Join(errs...)
}

// endStarted also finds a session whose answer the canceled request missed.
func (c *command) endStarted(names []string, dir string, began time.Time) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), time.Minute)
	defer cancel()
	sessions, err := c.daemon.Sessions(ctx)
	if err != nil {
		return nil, err
	}
	var ended []string
	var errs []error
	for _, s := range sessions {
		if s.WorkspaceDir != dir || !slices.Contains(names, s.Name) || s.CreatedAt.Before(began) {
			continue
		}
		if _, err := c.daemon.Down(ctx, s.Identity.SessionID); err != nil {
			errs = append(errs, fmt.Errorf("end %s: %w", s.Name, err))
			continue
		}
		ended = append(ended, s.Name)
	}
	slices.Sort(ended)
	return ended, errors.Join(errs...)
}

// doSeveral runs a batch whose steps say where they run. Steps follow each
// other across sessions, so one can check what another caused.
func (c *command) doSeveral(b p.BatchRequest, fallback string) (p.BatchResult, error) {
	total := p.BatchResult{Total: len(b.Steps)}
	for from := 0; from < len(b.Steps); {
		on := cmp.Or(b.Steps[from].On, fallback)
		to := from + 1
		for to < len(b.Steps) && cmp.Or(b.Steps[to].On, fallback) == on {
			to++
		}
		part := p.BatchRequest{FailFast: b.FailFast, Steps: slices.Clone(b.Steps[from:to])}
		for i := range part.Steps {
			part.Steps[i].On = ""
			if a := part.Steps[i].Action; a != nil {
				a.SessionID = on
			}
		}
		r, err := c.daemon.Do(c.ctx, on, part)
		if err != nil {
			return total, fmt.Errorf("steps %d to %d on %s (%d of %d steps were done before): %w", from+1, to, on, total.Completed, total.Total, err)
		}
		total.Completed += r.Completed
		total.StepResults = append(total.StepResults, r.StepResults...)
		for range r.StepResults {
			total.Sessions = append(total.Sessions, on)
		}
		if r.AbortedAt > 0 {
			total.AbortedAt = from + r.AbortedAt
			break
		}
		from = to
	}
	return total, nil
}
