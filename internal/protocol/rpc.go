package protocol

import (
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Default daemon endpoints & environment variables.
const (
	EnvSocketPath = "CLIVM_SOCKET"
	EnvDaemonURL  = "CLIVM_HOST"
	EnvSessionID  = "CLIVM_SESSION"

	DefaultHTTPPort = 7331
)

// Standard HTTP/Unix-socket JSON API routes served by clivmd.
const (
	RouteSnapshots      = "/v1/snapshots"
	RouteSnapshotImport = "/v1/snapshots/import"
	RouteSnapshotByName = "/v1/snapshots/"
	SubSnapshot         = "snapshot"

	RouteHealth      = "/v1/health"
	RouteSessions    = "/v1/sessions"  // POST: UpRequest -> SessionInfo; GET: []SessionInfo
	RouteSessionByID = "/v1/sessions/" // + {sid}[/{subroute}]
	SubCapabilities  = "capabilities"  // GET -> CapabilityReport
	SubUI            = "ui"            // POST: UIQuery -> UISnapshot
	SubAct           = "act"           // POST: ActionRequest -> ActionResult
	SubDo            = "do"            // POST: BatchRequest -> BatchResult
	SubEvents        = "events"        // GET ?since=N -> EventsResponse
	SubDeploy        = "deploy"        // POST: DeployRequest -> DeployResponse
	SubReset         = "reset"         // POST: ResetRequest -> SessionInfo
	SubStateRoots    = "state/roots"   // GET -> StateRootsResponse
	SubStateSQL      = "state/sql"     // POST: SQLQueryRequest -> SQLQueryResponse
	SubFixture       = "fixture"       // POST: FixtureRequest -> FixtureResponse
	SubClock         = "clock"         // POST: ClockRequest -> ClockResponse
	SubProc          = "proc"          // GET -> ProcessGroupStatus
	SubShare         = "share"         // POST: ShareRequest -> ShareLease; DELETE -> stop share
	SubControl       = "control"       // POST: ControlRequest -> SessionInfo (single-writer lock transition)
	SubExtend        = "extend"        // POST: ExtendRequest -> SessionInfo
	SubDown          = "down"          // POST -> DownResponse
)

// HeaderSessionEnds tells, in the answers to the last requests of a lease,
// when it runs out (RFC 3339).
const HeaderSessionEnds = "Clivm-Session-Ends"

// HeaderWorkspace is the path-escaped directory of the caller, in which the
// session names it uses were given.
const HeaderWorkspace = "Clivm-Workspace"

// AllSessions stands for every session of a directory in the CLI.
const AllSessions = "all"

// CheckSessionName accepts letters of any script, digits, - and _. A name
// goes into file names and lists, and must not look like an ID.
func CheckSessionName(name string) error {
	bad := func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_' }
	n := utf8.RuneCountInString(name)
	if n == 0 || n > 25 || name[0] == '-' || name == AllSessions || !utf8.ValidString(name) || strings.IndexFunc(name, bad) >= 0 {
		return fmt.Errorf("invalid session name %q: use up to 25 letters, digits, - and _, and not %q", name, AllSessions)
	}
	return nil
}

// ExtendRequest makes a session last at least TTLSeconds from now, or as long
// again as it was granted if that is 0.
type ExtendRequest struct {
	TTLSeconds int `json:"ttl_seconds,omitempty"`
}

type DownResponse struct {
	OK        bool   `json:"ok"`
	SessionID string `json:"session_id,omitempty"`
	// SavedRecording is that of SessionInfo.
	SavedRecording string `json:"saved_recording,omitempty"`
}

type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type UpRequest struct {
	Snapshot string `json:"snapshot,omitempty"`
	// Cold boots the guest rather than continue one from its saved memory:
	// the template, or the disk of Snapshot.
	Cold                bool               `json:"cold,omitempty"`
	Name                string             `json:"name,omitempty"`
	SessionName         string             `json:"session_name,omitempty"`
	RecipePath          string             `json:"recipe_path,omitempty"`
	Recipe              *EnvironmentRecipe `json:"recipe,omitempty"`
	Target              TargetOS           `json:"target,omitempty"`
	Provider            string             `json:"provider,omitempty"`
	AppID               string             `json:"app_id,omitempty"`
	ArtifactPath        string             `json:"artifact_path,omitempty"`
	WaitStableMS        int                `json:"wait_stable_ms,omitempty"`
	WaitForeground      string             `json:"wait_foreground,omitempty"`
	WaitVisible         string             `json:"wait_visible,omitempty"`
	ArtifactSource      string             `json:"artifact_source,omitempty"`
	WorkspaceDir        string             `json:"workspace_dir,omitempty"`
	RequireCapabilities []string           `json:"require_capabilities,omitempty"`
	Headless            *bool              `json:"headless,omitempty"`
	LeaseTTLSeconds     int                `json:"lease_ttl_seconds,omitempty"`
}

type BatchStep struct {
	// On names the session of the step, for clivm do. The daemon runs the
	// steps of one session.
	On     string              `json:"on,omitempty"`
	Action *ActionRequest      `json:"action,omitempty"`
	Expect *AssertionCondition `json:"expect,omitempty"`
}

type BatchRequest struct {
	SessionID string      `json:"session_id"`
	Steps     []BatchStep `json:"steps"`
	FailFast  bool        `json:"fail_fast"`
}

type BatchResult struct {
	SessionID   string         `json:"session_id"`
	Epoch       uint64         `json:"epoch"`
	Completed   int            `json:"completed"`
	Total       int            `json:"total"`
	AbortedAt   int            `json:"aborted_at,omitempty"` // 1-based index when FailFast stops
	StepResults []ActionResult `json:"step_results"`
	// Sessions names the session of each step result if they differ.
	Sessions []string `json:"sessions,omitempty"`
}

type EventsResponse struct {
	SessionID string          `json:"session_id"`
	Epoch     uint64          `json:"epoch"`
	Cursor    uint64          `json:"cursor"`
	Events    []ObservedEvent `json:"events"`
}

type DeployRequest struct {
	ArtifactPath   string     `json:"artifact_path"`
	AppID          string     `json:"app_id,omitempty"`
	WaitStableMS   int        `json:"wait_stable_ms,omitempty"`
	WaitForeground string     `json:"wait_foreground,omitempty"`
	WaitVisible    string     `json:"wait_visible,omitempty"`
	ArtifactSource string     `json:"artifact_source,omitempty"`
	Mode           DeployMode `json:"mode"`
}

type DeployResponse struct {
	AppStatus      AppStatus        `json:"app_status,omitempty"`
	AppCheck       *AppHealthReport `json:"app_check,omitempty"`
	ArtifactSHA256 string           `json:"artifact_sha256,omitempty"`
	ArtifactSource string           `json:"artifact_source,omitempty"`
	Session        SessionInfo      `json:"session"`
	AppID          string           `json:"app_id"`
	BuildID        string           `json:"build_id"`
	PID            int              `json:"pid"`
	Replaced       bool             `json:"replaced"`
	DurationMS     int64            `json:"duration_ms"`
}

type ResetRequest struct {
	Scope ResetScope `json:"scope"`
}

type SQLQueryRequest struct {
	Source    string `json:"source,omitempty"` // "auto" | "app_bridge" | "sandbox"
	RootAlias string `json:"root_alias,omitempty"`
	DBPath    string `json:"db_path"`
	Query     string `json:"query"`
}

type SQLQueryResponse struct {
	Source      string           `json:"source"`
	Consistency string           `json:"consistency"` // "in_process" | "online_backup" | "offline"
	Rows        []map[string]any `json:"rows"`
}

type FixtureRequest struct {
	Operation string         `json:"operation"` // "apply" | "verify"
	Name      string         `json:"name"`
	Params    map[string]any `json:"params,omitempty"`
}

type FixtureResponse struct {
	Name     string `json:"name"`
	Applied  bool   `json:"applied"`
	Verified bool   `json:"verified"`
	Detail   string `json:"detail,omitempty"`
}

type ClockRequest struct {
	Operation string `json:"operation"` // "freeze" | "advance"
	Scope     string `json:"scope"`     // "application"
	FreezeAt  string `json:"freeze_at,omitempty"`
	AdvanceMS int64  `json:"advance_ms,omitempty"`
}

type ClockResponse struct {
	Scope       string    `json:"scope"`
	CurrentTime time.Time `json:"current_time"`
}

type ShareRequest struct {
	Mode       ShareMode `json:"mode"`
	TTLSeconds int       `json:"ttl_seconds,omitempty"`
	MaxViewers int       `json:"max_viewers,omitempty"`
	RelayURL   string    `json:"relay_url,omitempty"`
	// LAN opens the share to the local network at this address of the
	// computer. "auto" chooses one.
	LAN string `json:"lan,omitempty"`
	// LANPort is 7332 or, if that is taken, any free port by default.
	LANPort int `json:"lan_port,omitempty"`
}

type ControlRequest struct {
	TargetOwner ControlOwner `json:"target_owner"`
	Holder      string       `json:"holder,omitempty"`
}

const (
	SubScreenshot      = "screenshot"
	SubRecordStart     = "record/start"
	SubRecordStop      = "record/stop"
	SubNetStatus       = "net/status"
	SubNetMock         = "net/mock"
	SubNetClear        = "net/clear"
	SubNetThrottle     = "net/throttle"
	SubNetRecord       = "net/record"
	SubNetReplay       = "net/replay"
	SubNetTraces       = "net/traces"
	SubShareRepro      = "share/repro"
	SubShareReproClear = "share/repro/clear"
	SubWarm            = "warm"
)

type ScreenshotMark struct {
	Index  int    `json:"index"`
	Ref    string `json:"ref"`
	Role   string `json:"role"`
	Name   string `json:"name"`
	TestID string `json:"test_id"`
	Bounds Rect   `json:"bounds"`
}

type ScreenshotResponse struct {
	Data      []byte           `json:"data"`
	Format    string           `json:"format"`
	Width     int              `json:"width"`
	Height    int              `json:"height"`
	Annotated bool             `json:"annotated"`
	Marks     []ScreenshotMark `json:"marks,omitempty"`
	SavedPath string           `json:"saved_path,omitempty"`
}

type RecordStartRequest struct {
	FPS int `json:"fps"`
}

type RecordStartResponse struct {
	FPS int `json:"fps"`
}

type RecordStopRequest struct {
	MP4Path   string `json:"mp4_path"`
	StripPath string `json:"strip_path,omitempty"`
}

type RecordStopResponse struct {
	Frames       int    `json:"frames"`
	UniqueFrames int    `json:"unique_frames"`
	DurationMS   int64  `json:"duration_ms"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	MP4Path      string `json:"mp4_path,omitempty"`
	StripPath    string `json:"strip_path,omitempty"`
	Bytes        int64  `json:"bytes"`
}

type NetStatusResponse struct {
	NetProxyURL   string `json:"net_proxy_url"`
	NetGatewayURL string `json:"net_gateway_url"`
	Profile       string `json:"profile"`
	Mocks         int    `json:"mocks"`
	RuleID        string `json:"rule_id,omitempty"`
	Recording     bool   `json:"recording"`
	Replaying     bool   `json:"replaying"`
	CassettePath  string `json:"cassette_path,omitempty"`
}

type NetMockRequest struct {
	PathPrefix string `json:"path_prefix"`
	Method     string `json:"method,omitempty"`
	Status     int    `json:"status"`
	Body       string `json:"body,omitempty"`
	DelayMS    int    `json:"delay_ms,omitempty"`
	Hits       int    `json:"hits,omitempty"`
}

type NetThrottleRequest struct {
	Profile string `json:"profile"`
}

type NetCassetteRequest struct {
	Operation string `json:"operation,omitempty"`
	Path      string `json:"path,omitempty"`
}

type NetTrace struct {
	Seq        uint64    `json:"seq"`
	Timestamp  time.Time `json:"timestamp"`
	Method     string    `json:"method"`
	URL        string    `json:"url"`
	Status     int       `json:"status"`
	DurationMS int64     `json:"duration_ms"`
	Mocked     bool      `json:"mocked"`
	RuleID     string    `json:"rule_id,omitempty"`
	Error      string    `json:"error,omitempty"`
}

type NetTracesResponse struct {
	Cursor uint64     `json:"cursor"`
	Traces []NetTrace `json:"traces"`
}

type ShareReproResponse struct {
	YAML      string `json:"yaml"`
	Steps     int    `json:"steps"`
	SavedPath string `json:"saved_path,omitempty"`
}

type WarmSnapshotRequest struct {
	Name        string `json:"name"`
	TemplateDir string `json:"template_dir,omitempty"`
}

type WarmSnapshotResponse struct {
	Name        string    `json:"name"`
	Provider    string    `json:"provider"`
	TemplateDir string    `json:"template_dir,omitempty"`
	CapturedAt  time.Time `json:"captured_at"`
}

type SnapshotSaveRequest struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// DiskOnly saves space, but the guest then boots on every restore.
	DiskOnly bool `json:"disk_only,omitempty"`
}

type SnapshotCloneRequest struct {
	TargetName  string `json:"target_name"`
	Description string `json:"description,omitempty"`
}

type SnapshotExportRequest struct {
	OutputPath string `json:"output_path"`
	Standalone bool   `json:"standalone,omitempty"`
}

type SnapshotExportResponse struct {
	Snapshot   SnapshotInfo `json:"snapshot"`
	OutputPath string       `json:"output_path"`
	Format     string       `json:"format"`
	Bytes      int64        `json:"bytes"`
}

type SnapshotImportRequest struct {
	SourcePath string `json:"source_path"`
	Name       string `json:"name,omitempty"`
}
