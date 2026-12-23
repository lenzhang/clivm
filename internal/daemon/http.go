package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	p "clivm/internal/protocol"
	"clivm/internal/version"
)

type apiError struct {
	status        int
	code, message string
}

func (e *apiError) Error() string  { return e.message }
func invalid(msg string) error     { return &apiError{400, "invalid_request", msg} }
func unsupported(msg string) error { return &apiError{501, "unsupported", msg} }

var missing = &apiError{404, "session_not_found", "unknown or expired session"}

func respond(w http.ResponseWriter, result any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		var api *apiError
		if !errors.As(err, &api) {
			api = &apiError{500, "operation_failed", err.Error()}
		}
		w.WriteHeader(api.status)
		result = p.APIError{Code: api.code, Message: api.message}
	}
	if result == nil {
		result = map[string]bool{"ok": true}
	}
	json.NewEncoder(w).Encode(result)
}

func decode(w http.ResponseWriter, r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return invalid(err.Error())
	}
	if dec.Decode(new(any)) != io.EOF {
		return invalid("expected one JSON value")
	}
	return nil
}

func (d *Daemon) lookup(id string) *session {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sessions[id]
}
func (d *Daemon) List() []p.SessionInfo {
	d.mu.Lock()
	live := make([]*session, 0, len(d.sessions))
	for _, s := range d.sessions {
		live = append(live, s)
	}
	d.mu.Unlock()
	out := make([]p.SessionInfo, 0, len(live))
	for _, s := range live {
		if s.ctx.Err() != nil {
			continue
		}
		if info := s.published.Load(); info != nil {
			listed := *info
			listed.ExpiresAt, _ = s.lease.expires()
			out = append(out, listed)
		}
	}
	slices.SortStableFunc(out, func(a, b p.SessionInfo) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out
}

// publishLocked copies s.info for lock-free listing. Hold s.mu, or call
// before the session is visible to other goroutines.
func (s *session) publishLocked() {
	s.showLeaseLocked()
	info := s.info
	s.published.Store(&info)
}

func (d *Daemon) Down(id string) error {
	_, err := d.DownContext(context.Background(), id, "")
	return err
}

// DownContext requests session teardown and waits for it until ctx ends.
// Cancelling ctx does not cancel the teardown itself.
func (d *Daemon) DownContext(ctx context.Context, id, workspace string) (p.DownResponse, error) {
	s, err := d.find(id, workspace)
	if err != nil {
		return p.DownResponse{}, err
	}
	s.cancel()
	select {
	case <-s.done:
		return p.DownResponse{OK: s.err == nil, SessionID: s.info.Identity.SessionID, SavedRecording: s.info.SavedRecording}, s.err
	case <-ctx.Done():
		return p.DownResponse{}, &apiError{504, "teardown_pending", "session teardown is still running"}
	}
}

func (s *session) run(parent context.Context, op func(context.Context) (any, error)) (any, error) {
	s.ops.Lock()
	defer s.ops.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.publishLocked()
	if s.ctx.Err() != nil {
		return nil, missing
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.showLeaseLocked()
	result, err := op(ctx)
	if err != nil && context.Cause(s.ctx) == errLeaseOver {
		err = &apiError{missing.status, missing.code, "the session's lease ran out during this command. clivm extend keeps a session longer"}
	}
	return result, err
}

// workspace is the directory that the caller works in, if it says so.
func workspace(r *http.Request) string {
	dir, err := url.PathUnescape(r.Header.Get(p.HeaderWorkspace))
	if err != nil {
		return ""
	}
	return dir
}

const sessionRoute = p.RouteSessionByID + "{sid}"

// Decode before taking the session lock, and release it before writing the
// response. A slow client must not hold a lease open or stall another writer.
func route[T any](mux *http.ServeMux, d *Daemon, method, path string, op func(*session, context.Context, T, *http.Request) (any, error)) {
	pattern := method + " " + sessionRoute
	if path != "" {
		pattern += "/" + path
	}
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		s, err := d.find(r.PathValue("sid"), workspace(r))
		if err != nil {
			respond(w, nil, err)
			return
		}
		epoch := s.generation.Load()
		var req T
		if method == http.MethodPost {
			if err := decode(w, r, &req); err != nil {
				respond(w, nil, err)
				return
			}
		}
		result, err := s.run(r.Context(), func(ctx context.Context) (any, error) {
			if epoch != s.info.Identity.Epoch {
				return nil, &apiError{409, "stale_epoch", "session reset while request was queued"}
			}
			if s.info.ControlOwner == p.OwnerHumanControl || s.info.ControlOwner == p.OwnerResyncUI {
				switch path {
				case p.SubSnapshot, p.SubDeploy, p.SubFixture, p.SubClock, p.SubWarm, p.SubNetMock, p.SubNetThrottle, p.SubNetReplay, p.SubNetClear:
					return nil, &apiError{409, "paused_by_human", "agent does not hold control"}
				}
			}
			return op(s, ctx, req, r)
		})
		if err == missing {
			err = d.gone(r.PathValue("sid"), workspace(r))
		} else if end, soon := s.lease.expires(); soon {
			w.Header().Set(p.HeaderSessionEnds, end.UTC().Format(time.RFC3339))
		}
		respond(w, result, err)
	})
}

func (d *Daemon) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+p.RouteHealth, func(w http.ResponseWriter, r *http.Request) {
		respond(w, map[string]string{"status": "ok", "version": version.Version, "commit": version.Commit}, nil)
	})
	mux.HandleFunc("GET "+p.RouteSessions, func(w http.ResponseWriter, r *http.Request) { respond(w, d.List(), nil) })
	mux.HandleFunc("POST "+p.RouteSessions, func(w http.ResponseWriter, r *http.Request) {
		var req p.UpRequest
		if err := decode(w, r, &req); err != nil {
			respond(w, nil, err)
			return
		}
		info, err := d.Up(r.Context(), req)
		respond(w, info, err)
	})
	down := func(w http.ResponseWriter, r *http.Request) {
		result, err := d.DownContext(r.Context(), r.PathValue("sid"), workspace(r))
		respond(w, result, err)
	}
	// This must not wait for a long operation, which it may be meant to save.
	mux.HandleFunc("POST "+sessionRoute+"/"+p.SubExtend, func(w http.ResponseWriter, r *http.Request) {
		var req p.ExtendRequest
		if err := decode(w, r, &req); err != nil {
			respond(w, nil, err)
			return
		}
		info, err := d.Extend(r.PathValue("sid"), workspace(r), req)
		respond(w, info, err)
	})
	mux.HandleFunc("POST "+sessionRoute+"/"+p.SubDown, down)
	mux.HandleFunc("DELETE "+sessionRoute, down)
	route(mux, d, "GET", "", func(s *session, _ context.Context, _ struct{}, _ *http.Request) (any, error) { return s.info, nil })
	route(mux, d, "GET", p.SubCapabilities, func(s *session, ctx context.Context, _ struct{}, _ *http.Request) (any, error) {
		return s.capabilities(ctx), nil
	})
	route(mux, d, "POST", p.SubUI, func(s *session, ctx context.Context, q p.UIQuery, _ *http.Request) (any, error) {
		return s.exec.InspectUI(ctx, q)
	})
	route(mux, d, "POST", p.SubAct, func(s *session, ctx context.Context, q p.ActionRequest, _ *http.Request) (any, error) {
		s.ownID(&q.SessionID)
		return s.exec.Execute(ctx, q), nil
	})
	route(mux, d, "POST", p.SubDo, func(s *session, ctx context.Context, q p.BatchRequest, _ *http.Request) (any, error) {
		return s.batch(ctx, q)
	})
	route(mux, d, "GET", p.SubEvents, func(s *session, ctx context.Context, _ struct{}, r *http.Request) (any, error) {
		var since uint64
		if raw := r.URL.Query().Get("since"); raw != "" {
			n, err := strconv.ParseUint(raw, 10, 64)
			if err != nil {
				return nil, invalid("invalid event cursor")
			}
			since = n
		}
		return s.exec.Events(ctx, since), nil
	})
	route(mux, d, "POST", p.SubDeploy, func(s *session, ctx context.Context, q p.DeployRequest, _ *http.Request) (any, error) {
		return s.deploy(ctx, q)
	})
	route(mux, d, "POST", p.SubReset, func(s *session, ctx context.Context, q p.ResetRequest, _ *http.Request) (any, error) {
		return s.reset(ctx, q)
	})
	route(mux, d, "GET", p.SubStateRoots, func(s *session, ctx context.Context, _ struct{}, _ *http.Request) (any, error) {
		roots, err := s.device.StateRoots(ctx, s.info.AppID)
		return StateRootsResponse{Roots: roots}, err
	})
	route(mux, d, "POST", p.SubStateSQL, func(s *session, ctx context.Context, q p.SQLQueryRequest, _ *http.Request) (any, error) {
		return s.sql(ctx, q)
	})
	route(mux, d, "POST", p.SubFixture, func(s *session, ctx context.Context, q p.FixtureRequest, _ *http.Request) (any, error) {
		return s.fixture(ctx, q)
	})
	route(mux, d, "POST", p.SubClock, func(s *session, ctx context.Context, q p.ClockRequest, _ *http.Request) (any, error) {
		return s.clock(ctx, q)
	})
	route(mux, d, "GET", p.SubProc, func(s *session, ctx context.Context, _ struct{}, _ *http.Request) (any, error) {
		return s.device.ProcessGroup(ctx, s.info.AppID)
	})
	route(mux, d, "POST", p.SubShare, func(s *session, ctx context.Context, q p.ShareRequest, _ *http.Request) (any, error) {
		return s.startShare(ctx, q)
	})
	route(mux, d, "DELETE", p.SubShare, func(s *session, ctx context.Context, _ struct{}, _ *http.Request) (any, error) {
		return nil, s.stopShare(ctx)
	})
	route(mux, d, "POST", p.SubControl, func(s *session, ctx context.Context, q p.ControlRequest, _ *http.Request) (any, error) {
		return s.control(ctx, q.TargetOwner)
	})
	d.snapshotRoutes(mux)
	d.evidenceRoutes(mux)
	d.networkRoutes(mux)
	return mux
}
