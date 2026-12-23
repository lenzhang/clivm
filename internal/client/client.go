// Package client implements the clivmd HTTP API over Unix sockets and TCP.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
)

type Client struct {
	base string
	http *http.Client
	dir  string // escaped, see p.HeaderWorkspace
	ends atomic.Pointer[sessionEnd]
}

type sessionEnd struct {
	session string
	at      time.Time
}

// SessionEnds names the session whose lease soon runs out, if an answer said
// so. A nil client has none.
func (c *Client) SessionEnds() (session string, at time.Time) {
	if c == nil {
		return "", at
	}
	if e := c.ends.Load(); e != nil {
		return e.session, e.at
	}
	return "", at
}

func localSockets() (current, fallback string) {
	current = os.Getenv(p.EnvSocketPath)
	if home, err := os.UserHomeDir(); err == nil {
		fallback = filepath.Join(home, ".clivm", "clivmd.sock")
		if strings.HasPrefix(current, "~/") {
			current = filepath.Join(home, current[2:])
		}
	}
	return current, fallback
}

// New uses an explicit socket first, then an explicit host, then the
// default user socket. Start only during dialing, before any request bytes are sent.
func New() *Client {
	socket, fallback := localSockets()
	host := os.Getenv(p.EnvDaemonURL)
	if socket == "" && host == "" {
		socket = fallback
	}
	if host == "" {
		host = fmt.Sprintf("http://127.0.0.1:%d", p.DefaultHTTPPort)
	}
	return newClient(host, socket, true)
}

// NewForSocket connects to exactly one Unix socket without daemon autostart.
func NewForSocket(socket string) *Client {
	return newClient("http://unix", socket, false)
}

func newClient(host, socket string, autostart bool) *Client {
	tr := &http.Transport{DisableKeepAlives: !autostart}
	if socket != "" || !autostart {
		host = "http://unix"
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			conn, err := dialSocket(ctx, socket)
			if !autostart || !missingSocket(err) || !mayStart(socket) {
				return conn, err
			}
			if err := EnsureDaemon(ctx, socket); err != nil {
				return nil, err
			}
			return dialSocket(ctx, socket)
		}
	}
	dir, _ := os.Getwd()
	return &Client{dir: url.PathEscape(dir), base: strings.TrimRight(host, "/"), http: &http.Client{Transport: tr, Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// longRunning reports operations whose daemon work can outlast the default RPC
// timeout. Snapshot routes, session creation, installs, resets and waits all
// depend on guest boots, disk I/O or explicit wait budgets.
func longRunning(method, route string) bool {
	if strings.HasPrefix(route, p.RouteSnapshotByName) {
		return true
	}
	switch route {
	case p.SubSnapshot, p.SubDeploy, p.SubReset, p.SubAct, p.SubDo, p.SubWarm, p.SubDown:
		return true
	case p.RouteSessions:
		return method == http.MethodPost
	}
	return false
}

type HTTPError struct {
	Status int
	p.APIError
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("daemon HTTP %d %s: %s", e.Status, e.Code, e.Message)
}

func call[T any](ctx context.Context, c *Client, method, sid, route string, in any) (T, error) {
	var out T
	path := route
	if !strings.HasPrefix(route, "/") {
		if err := validateSession(sid); err != nil {
			return out, err
		}
		path = p.RouteSessionByID + url.PathEscape(sid)
		if route != "" {
			path += "/" + route
		}
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return out, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return out, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if sid != "" {
		req.Header.Set(p.HeaderWorkspace, c.dir)
	}
	httpClient := c.http
	// Booting a guest, installing, restoring, snapshotting and waiting on a
	// condition can take longer than the normal RPC timeout. These calls keep
	// the caller's cancellation and deadline (or the operation's own timeout)
	// without the short HTTP client cap.
	if longRunning(method, route) {
		long := *c.http
		long.Timeout = 0
		httpClient = &long
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if at, err := time.Parse(time.RFC3339, resp.Header.Get(p.HeaderSessionEnds)); err == nil {
		c.ends.Store(&sessionEnd{sid, at})
	}
	if resp.StatusCode/100 != 2 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		e := &HTTPError{Status: resp.StatusCode}
		_ = json.Unmarshal(data, &e.APIError)
		if e.Message == "" {
			e.Message = strings.TrimSpace(string(data))
		}
		return out, e
	}
	dec := json.NewDecoder(resp.Body)
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		if err == io.EOF && (route == p.SubDown || method == "DELETE") {
			return out, nil
		}
		return out, fmt.Errorf("%s response: %w", path, err)
	}
	return out, nil
}

type StateRootsResponse struct {
	SessionID string                   `json:"session_id,omitempty"`
	Roots     []adapters.StateRootInfo `json:"roots"`
}

func (c *Client) Health(ctx context.Context) (json.RawMessage, error) {
	return call[json.RawMessage](ctx, c, "GET", "", p.RouteHealth, nil)
}

func (c *Client) Sessions(ctx context.Context) ([]p.SessionInfo, error) {
	return call[[]p.SessionInfo](ctx, c, "GET", "", p.RouteSessions, nil)
}

func (c *Client) Up(ctx context.Context, in p.UpRequest) (p.SessionInfo, error) {
	return call[p.SessionInfo](ctx, c, "POST", "", p.RouteSessions, in)
}

func (c *Client) Session(ctx context.Context, sid string) (p.SessionInfo, error) {
	return call[p.SessionInfo](ctx, c, "GET", sid, "", nil)
}

func (c *Client) Capabilities(ctx context.Context, sid string) (p.CapabilityReport, error) {
	return call[p.CapabilityReport](ctx, c, "GET", sid, p.SubCapabilities, nil)
}

func (c *Client) UI(ctx context.Context, sid string, in p.UIQuery) (p.UISnapshot, error) {
	return call[p.UISnapshot](ctx, c, "POST", sid, p.SubUI, in)
}

func (c *Client) Act(ctx context.Context, sid string, in p.ActionRequest) (p.ActionResult, error) {
	in.SessionID = sid
	return call[p.ActionResult](ctx, c, "POST", sid, p.SubAct, in)
}

func (c *Client) Do(ctx context.Context, sid string, in p.BatchRequest) (p.BatchResult, error) {
	in.SessionID = sid
	return call[p.BatchResult](ctx, c, "POST", sid, p.SubDo, in)
}

func (c *Client) Events(ctx context.Context, sid string, since uint64) (p.EventsResponse, error) {
	return call[p.EventsResponse](ctx, c, "GET", sid, p.SubEvents+"?since="+strconv.FormatUint(since, 10), nil)
}

func (c *Client) Deploy(ctx context.Context, sid string, in p.DeployRequest) (p.DeployResponse, error) {
	return call[p.DeployResponse](ctx, c, "POST", sid, p.SubDeploy, in)
}

func (c *Client) Reset(ctx context.Context, sid string, in p.ResetRequest) (p.SessionInfo, error) {
	return call[p.SessionInfo](ctx, c, "POST", sid, p.SubReset, in)
}

func (c *Client) StateRoots(ctx context.Context, sid string) (StateRootsResponse, error) {
	return call[StateRootsResponse](ctx, c, "GET", sid, p.SubStateRoots, nil)
}

func (c *Client) StateSQL(ctx context.Context, sid string, in p.SQLQueryRequest) (p.SQLQueryResponse, error) {
	return call[p.SQLQueryResponse](ctx, c, "POST", sid, p.SubStateSQL, in)
}

func (c *Client) Fixture(ctx context.Context, sid string, in p.FixtureRequest) (p.FixtureResponse, error) {
	return call[p.FixtureResponse](ctx, c, "POST", sid, p.SubFixture, in)
}

func (c *Client) Clock(ctx context.Context, sid string, in p.ClockRequest) (p.ClockResponse, error) {
	return call[p.ClockResponse](ctx, c, "POST", sid, p.SubClock, in)
}

func (c *Client) Proc(ctx context.Context, sid string) (p.ProcessGroupStatus, error) {
	return call[p.ProcessGroupStatus](ctx, c, "GET", sid, p.SubProc, nil)
}

func (c *Client) Share(ctx context.Context, sid string, in p.ShareRequest) (p.ShareLease, error) {
	return call[p.ShareLease](ctx, c, "POST", sid, p.SubShare, in)
}

func (c *Client) StopShare(ctx context.Context, sid string) (json.RawMessage, error) {
	return call[json.RawMessage](ctx, c, "DELETE", sid, p.SubShare, nil)
}

func (c *Client) Control(ctx context.Context, sid string, in p.ControlRequest) (p.SessionInfo, error) {
	return call[p.SessionInfo](ctx, c, "POST", sid, p.SubControl, in)
}

func (c *Client) Extend(ctx context.Context, sid string, in p.ExtendRequest) (p.SessionInfo, error) {
	return call[p.SessionInfo](ctx, c, "POST", sid, p.SubExtend, in)
}

func (c *Client) Down(ctx context.Context, sid string) (p.DownResponse, error) {
	return call[p.DownResponse](ctx, c, "POST", sid, p.SubDown, struct{}{})
}

func (c *Client) Screenshot(ctx context.Context, sid string, som bool) (p.ScreenshotResponse, error) {
	return call[p.ScreenshotResponse](ctx, c, "GET", sid, p.SubScreenshot+"?som="+strconv.FormatBool(som), nil)
}

func (c *Client) RecordStart(ctx context.Context, sid string, in p.RecordStartRequest) (p.RecordStartResponse, error) {
	return call[p.RecordStartResponse](ctx, c, "POST", sid, p.SubRecordStart, in)
}

func (c *Client) RecordStop(ctx context.Context, sid string, in p.RecordStopRequest) (p.RecordStopResponse, error) {
	return call[p.RecordStopResponse](ctx, c, "POST", sid, p.SubRecordStop, in)
}

func (c *Client) NetStatus(ctx context.Context, sid string) (p.NetStatusResponse, error) {
	return call[p.NetStatusResponse](ctx, c, "GET", sid, p.SubNetStatus, nil)
}

func (c *Client) NetMock(ctx context.Context, sid string, in p.NetMockRequest) (p.NetStatusResponse, error) {
	return call[p.NetStatusResponse](ctx, c, "POST", sid, p.SubNetMock, in)
}

func (c *Client) NetClear(ctx context.Context, sid string) (p.NetStatusResponse, error) {
	return call[p.NetStatusResponse](ctx, c, "POST", sid, p.SubNetClear, struct{}{})
}

func (c *Client) NetThrottle(ctx context.Context, sid string, in p.NetThrottleRequest) (p.NetStatusResponse, error) {
	return call[p.NetStatusResponse](ctx, c, "POST", sid, p.SubNetThrottle, in)
}

func (c *Client) NetRecord(ctx context.Context, sid string, in p.NetCassetteRequest) (p.NetStatusResponse, error) {
	return call[p.NetStatusResponse](ctx, c, "POST", sid, p.SubNetRecord, in)
}

func (c *Client) NetReplay(ctx context.Context, sid string, in p.NetCassetteRequest) (p.NetStatusResponse, error) {
	return call[p.NetStatusResponse](ctx, c, "POST", sid, p.SubNetReplay, in)
}

func (c *Client) NetTraces(ctx context.Context, sid string, since uint64) (p.NetTracesResponse, error) {
	return call[p.NetTracesResponse](ctx, c, "GET", sid, p.SubNetTraces+"?since="+strconv.FormatUint(since, 10), nil)
}

func (c *Client) ExportShareRepro(ctx context.Context, sid string) (p.ShareReproResponse, error) {
	return call[p.ShareReproResponse](ctx, c, "GET", sid, p.SubShareRepro, nil)
}

func (c *Client) ClearShareRepro(ctx context.Context, sid string) (p.ShareReproResponse, error) {
	return call[p.ShareReproResponse](ctx, c, "POST", sid, p.SubShareReproClear, struct{}{})
}

func (c *Client) SaveWarmSnapshot(ctx context.Context, sid string, in p.WarmSnapshotRequest) (p.WarmSnapshotResponse, error) {
	return call[p.WarmSnapshotResponse](ctx, c, "POST", sid, p.SubWarm, in)
}

func (c *Client) SaveSnapshot(ctx context.Context, sid string, q p.SnapshotSaveRequest) (p.SnapshotInfo, error) {
	return call[p.SnapshotInfo](ctx, c, "POST", sid, p.SubSnapshot, q)
}

func (c *Client) ListSnapshots(ctx context.Context, target p.TargetOS) ([]p.SnapshotInfo, error) {
	route := p.RouteSnapshots
	if target != "" {
		route += "?target=" + url.QueryEscape(string(target))
	}
	return call[[]p.SnapshotInfo](ctx, c, "GET", "", route, nil)
}

func (c *Client) InspectSnapshot(ctx context.Context, name string) (p.SnapshotInfo, error) {
	return call[p.SnapshotInfo](ctx, c, "GET", "", p.RouteSnapshotByName+url.PathEscape(name), nil)
}

func (c *Client) CloneSnapshot(ctx context.Context, name string, q p.SnapshotCloneRequest) (p.SnapshotInfo, error) {
	return call[p.SnapshotInfo](ctx, c, "POST", "", p.RouteSnapshotByName+url.PathEscape(name)+"/clone", q)
}

func (c *Client) ExportSnapshot(ctx context.Context, name string, q p.SnapshotExportRequest) (p.SnapshotExportResponse, error) {
	return call[p.SnapshotExportResponse](ctx, c, "POST", "", p.RouteSnapshotByName+url.PathEscape(name)+"/export", q)
}

func (c *Client) ImportSnapshot(ctx context.Context, q p.SnapshotImportRequest) (p.SnapshotInfo, error) {
	return call[p.SnapshotInfo](ctx, c, "POST", "", p.RouteSnapshotImport, q)
}

func (c *Client) DeleteSnapshot(ctx context.Context, name string) error {
	_, err := call[json.RawMessage](ctx, c, "DELETE", "", p.RouteSnapshotByName+url.PathEscape(name), nil)
	return err
}
