package protocol

import "time"

// TargetOS identifies the guest platform under verification.
type TargetOS string

const (
	TargetAndroid   TargetOS = "android"
	TargetIOS       TargetOS = "ios"
	TargetMacOS     TargetOS = "macos"
	TargetWindows   TargetOS = "windows"
	TargetHarmonyOS TargetOS = "harmonyos"
)

// ExecutionKind separates execution mechanism from locality and speed tiers.
type ExecutionKind string

const (
	ExecPhysical           ExecutionKind = "physical"
	ExecNativeVM           ExecutionKind = "native_vm"
	ExecEmulator           ExecutionKind = "emulator"
	ExecSimulator          ExecutionKind = "simulator"
	ExecCompatibilityLayer ExecutionKind = "compatibility_layer"
	ExecContainer          ExecutionKind = "container"
)

// IdentityTuple is the mandatory 5-tuple attached to every session request,
// response, event, and evidence artifact to prevent stale-epoch contamination
// and non-idempotent replay.
type IdentityTuple struct {
	EnvironmentID string `json:"environment_id"`
	InstanceID    string `json:"instance_id"`
	SessionID     string `json:"session_id"`
	Epoch         uint64 `json:"epoch"`
	ActionID      string `json:"action_id,omitempty"`
}

// ControlOwner enforces the single-writer lock between AI Agent and human testers.
type ControlOwner string

const (
	OwnerAgentControl  ControlOwner = "AGENT_CONTROL"
	OwnerHumanViewOnly ControlOwner = "HUMAN_VIEW_ONLY"
	OwnerHumanControl  ControlOwner = "HUMAN_CONTROL"
	OwnerResyncUI      ControlOwner = "RESYNC_UI"
)

// SessionPhase tracks the Restore Barrier and lifecycle transitions.
type SessionPhase string

const (
	PhaseAllocating         SessionPhase = "ALLOCATING"
	PhaseNewEpoch           SessionPhase = "NEW_EPOCH"
	PhaseChannelReconnected SessionPhase = "CHANNEL_RECONNECTED"
	PhaseClockSyncVerified  SessionPhase = "CLOCK_SYNC_VERIFIED"
	PhaseNetworkReset       SessionPhase = "NETWORK_RESET"
	PhaseGraphicsCanaryOK   SessionPhase = "GRAPHICS_CANARY_FRAME_OK"
	PhaseAppReady           SessionPhase = "APP_READY"
	PhaseLeased             SessionPhase = "LEASED"
	PhaseReleased           SessionPhase = "RELEASED"
	PhaseFailed             SessionPhase = "FAILED"
)

// CapabilityStatus expresses fine-grained capability negotiation outcomes.
type CapabilityStatus string

const (
	CapAvailable              CapabilityStatus = "available"
	CapPartial                CapabilityStatus = "partial"
	CapConditional            CapabilityStatus = "conditional"
	CapUnsupported            CapabilityStatus = "unsupported"
	CapDenied                 CapabilityStatus = "denied"
	CapTemporarilyUnavailable CapabilityStatus = "temporarily_unavailable"
	CapUnknown                CapabilityStatus = "unknown"
)

type CapabilityDescriptor struct {
	Status   CapabilityStatus `json:"status"`
	Scope    string           `json:"scope,omitempty"`
	Source   string           `json:"source,omitempty"`
	Requires []string         `json:"requires,omitempty"`
	Reason   string           `json:"reason,omitempty"`
}

type CapabilityReport struct {
	SessionID    string                          `json:"session_id"`
	Platform     TargetOS                        `json:"platform"`
	Execution    ExecutionKind                   `json:"execution"`
	Provider     string                          `json:"provider"`
	AppBuild     string                          `json:"app_build,omitempty"`
	Capabilities map[string]CapabilityDescriptor `json:"capabilities"`
}

// LifecycleCapabilities explicitly separates pause/resume, disk clone, save/restore, and memory fork.
type LifecycleCapabilities struct {
	ColdBoot             CapabilityStatus `json:"cold_boot"`
	PauseResume          CapabilityStatus `json:"pause_resume"`
	DiskClone            CapabilityStatus `json:"disk_clone"`
	SaveRestore          CapabilityStatus `json:"save_restore"`
	ConcurrentMemoryFork CapabilityStatus `json:"concurrent_memory_fork"`
}

// EnvironmentRecipe represents a git-committable clivm.yaml specification.
type EnvironmentRecipe struct {
	Snapshot            string            `json:"snapshot,omitempty" yaml:"snapshot,omitempty"`
	CDPURL              string            `json:"cdp_url,omitempty" yaml:"cdp_url,omitempty"`
	FlutterURL          string            `json:"flutter_url,omitempty" yaml:"flutter_url,omitempty"`
	AutoInject          bool              `json:"auto_inject,omitempty" yaml:"auto_inject,omitempty"`
	Name                string            `json:"name" yaml:"name"`
	Target              TargetOS          `json:"target" yaml:"target"`
	OSVersion           string            `json:"os_version,omitempty" yaml:"os_version,omitempty"`
	Arch                string            `json:"arch,omitempty" yaml:"arch,omitempty"`
	TemplatePolicy      string            `json:"template_policy,omitempty" yaml:"template_policy,omitempty"` // "preauthorized" | "first_run"
	AppID               string            `json:"app_id" yaml:"app_id"`
	ArtifactPath        string            `json:"artifact_path,omitempty" yaml:"artifact_path,omitempty"`
	SymbolsPath         string            `json:"symbols_path,omitempty" yaml:"symbols_path,omitempty"`
	StateRoots          map[string]string `json:"state_roots,omitempty" yaml:"state_roots,omitempty"`
	RequireCapabilities []string          `json:"require_capabilities,omitempty" yaml:"require_capabilities,omitempty"`
	DefaultFixture      string            `json:"default_fixture,omitempty" yaml:"default_fixture,omitempty"`
	LeaseTTLSeconds     int               `json:"lease_ttl_seconds,omitempty" yaml:"lease_ttl_seconds,omitempty"`
}

// AppStatus describes the most recent startup check, independently of the lease.
type AppStatus string

const (
	AppStatusNone            AppStatus = "none"
	AppStatusRunning         AppStatus = "running"
	AppStatusCrashedOnLaunch AppStatus = "crashed_on_launch"
	AppStatusExited          AppStatus = "exited"
	AppStatusUnknown         AppStatus = "unknown"
)

type AppHealthReport struct {
	Stage              string    `json:"stage"`
	Alive              bool      `json:"alive"`
	StableMS           int64     `json:"stable_ms,omitempty"`
	ForegroundApp      string    `json:"foreground_app,omitempty"`
	VisibleText        string    `json:"visible_text,omitempty"`
	FailureReason      string    `json:"failure_reason,omitempty"`
	CrashSummary       string    `json:"crash_summary,omitempty"`
	LastScreenshotPath string    `json:"last_screenshot_path,omitempty"`
	CheckedAt          time.Time `json:"checked_at,omitempty"`
}

// StartMode tells how the session's guest came up.
type StartMode string

const (
	// StartBooted is a real boot, from a template or a snapshot's disk.
	StartBooted StartMode = "booted"
	// StartContinued guests go on from a saved memory state. They booted
	// before that was saved.
	StartContinued StartMode = "continued"
)

type SessionInfo struct {
	// Name can stand for the session ID in the directory WorkspaceDir.
	Name     string    `json:"name,omitempty"`
	Snapshot string    `json:"snapshot,omitempty"`
	Start    StartMode `json:"start,omitempty"`
	// StartNote tells why a guest that was to continue booted instead, or
	// what to know about one that did continue.
	StartNote      string           `json:"start_note,omitempty"`
	Identity       IdentityTuple    `json:"identity"`
	Target         TargetOS         `json:"target"`
	Provider       string           `json:"provider"`
	Execution      ExecutionKind    `json:"execution"`
	Phase          SessionPhase     `json:"phase"`
	ControlOwner   ControlOwner     `json:"control_owner"`
	AppID          string           `json:"app_id,omitempty"`
	AppBuildID     string           `json:"app_build_id,omitempty"`
	AppPID         int              `json:"app_pid,omitempty"`
	AppStatus      AppStatus        `json:"app_status,omitempty"`
	AppCheck       *AppHealthReport `json:"app_check,omitempty"`
	ArtifactSHA256 string           `json:"artifact_sha256,omitempty"`
	ArtifactSource string           `json:"artifact_source,omitempty"`
	WorkspaceDir   string           `json:"workspace_dir,omitempty"`
	UIRevision     uint64           `json:"ui_revision"`
	EventCursor    uint64           `json:"event_cursor"`
	ClockSkewMS    int64            `json:"clock_skew_ms"`
	ShareURL       string           `json:"share_url,omitempty"`
	// SavedRecording is the last recording that a reset or the end of the
	// session cut off. The daemon keeps it there.
	SavedRecording string    `json:"saved_recording,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	ExpiresAt      time.Time `json:"expires_at"`
}

// OverlayStatus highlights system-level dialogs or focus blockers at the top of UI inspection.
type OverlayStatus string

const (
	OverlayNone                 OverlayStatus = "NONE"
	OverlayBlockingInteractable OverlayStatus = "BLOCKING_INTERACTABLE"
	OverlayBlockingReadonly     OverlayStatus = "BLOCKING_READONLY"
	OverlayBlockingInaccessible OverlayStatus = "BLOCKING_INACCESSIBLE"
	OverlayUnknown              OverlayStatus = "UNKNOWN_OVERLAY"
)

type Rect struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

type NodeFingerprint struct {
	Role       string `json:"role"`
	Label      string `json:"label,omitempty"`
	TestID     string `json:"test_id,omitempty"`
	ParentItem string `json:"parent_item,omitempty"`
}

type UINode struct {
	HybridSource    string   `json:"hybrid_source,omitempty"`
	Ref             string   `json:"ref"` // Short handle e.g. "@e1"
	WindowID        string   `json:"window_id,omitempty"`
	SubtreeRevision uint64   `json:"subtree_revision"`
	Role            string   `json:"role"`
	Name            string   `json:"name,omitempty"`
	Value           string   `json:"value,omitempty"`
	TestID          string   `json:"test_id,omitempty"`
	ParentItem      string   `json:"parent_item,omitempty"`
	Bounds          Rect     `json:"bounds"`
	Enabled         bool     `json:"enabled"`
	Focused         bool     `json:"focused,omitempty"`
	Interactive     bool     `json:"interactive"`
	Children        []UINode `json:"children,omitempty"`
}

type SystemModal struct {
	Status  OverlayStatus `json:"status"`
	Title   string        `json:"title,omitempty"`
	Message string        `json:"message,omitempty"`
	Actions []UINode      `json:"actions,omitempty"`
}

type UIQuery struct {
	Scope       string `json:"scope,omitempty"` // "focused" | "app" | "all"
	Interactive bool   `json:"interactive,omitempty"`
	WithinRef   string `json:"within_ref,omitempty"`
	FindText    string `json:"find_text,omitempty"`
	SinceRev    uint64 `json:"since_rev,omitempty"`
	TokenBudget int    `json:"token_budget,omitempty"`
}

type UISnapshot struct {
	Epoch           uint64       `json:"epoch"`
	Revision        uint64       `json:"revision"`
	FocusedWindow   string       `json:"focused_window,omitempty"`
	KeyboardVisible bool         `json:"keyboard_visible,omitempty"`
	SystemModal     *SystemModal `json:"system_modal,omitempty"`
	TotalNodes      int          `json:"total_nodes"`
	ReturnedNodes   int          `json:"returned_nodes"`
	Truncated       bool         `json:"truncated"`
	Nodes           []UINode     `json:"nodes"`
	Changes         []string     `json:"changes,omitempty"`
}

// Selector supports both short ephemeral handles (@e12 with fingerprint verification)
// and replayable structural semantic selectors.
type Selector struct {
	Ref         string           `json:"ref,omitempty"`
	Role        string           `json:"role,omitempty"`
	Name        string           `json:"name,omitempty"`
	TestID      string           `json:"test_id,omitempty"`
	Within      *Selector        `json:"within,omitempty"`
	Fingerprint *NodeFingerprint `json:"fingerprint,omitempty"`
}

type WaitMode string

const (
	WaitAck    WaitMode = "ack"
	WaitSettle WaitMode = "settle"
	WaitUntil  WaitMode = "until"
)

type AssertionCondition struct {
	Kind      string `json:"kind"` // "visible" | "not_visible" | "app_event" | "sql_equals" | "net_status"
	Expr      string `json:"expr"`
	Expected  string `json:"expected,omitempty"`
	TimeoutMS int    `json:"timeout_ms,omitempty"`
}

type WaitSpec struct {
	Mode      WaitMode            `json:"mode"`
	BudgetMS  int                 `json:"budget_ms,omitempty"`
	Condition *AssertionCondition `json:"condition,omitempty"`
}

type ActionKind string

const (
	ActionTap    ActionKind = "tap"
	ActionType   ActionKind = "type"
	ActionSwipe  ActionKind = "swipe"
	ActionKey    ActionKind = "key"
	ActionScroll ActionKind = "scroll"
	ActionLaunch ActionKind = "launch"
)

type InputMethod string

const (
	InputPhysical      InputMethod = "physical"
	InputAccessibility InputMethod = "accessibility"
	InputDOM           InputMethod = "dom"
	InputTestHook      InputMethod = "test_hook"
)

type ActionRequest struct {
	SessionID  string     `json:"session_id"`
	Epoch      uint64     `json:"epoch,omitempty"`
	ActionID   string     `json:"action_id"`
	Kind       ActionKind `json:"kind"`
	Target     Selector   `json:"target,omitempty"`
	Text       string     `json:"text,omitempty"`
	Key        string     `json:"key,omitempty"`
	From       *Rect      `json:"from,omitempty"`
	To         *Rect      `json:"to,omitempty"`
	Idempotent bool       `json:"idempotent,omitempty"`
	Wait       WaitSpec   `json:"wait"`
	Observe    []string   `json:"observe,omitempty"` // ["ui", "network", "logs", "state", "proc"]
}

type ExecutionStatus string

const (
	ExecApplied         ExecutionStatus = "applied"
	ExecBlocked         ExecutionStatus = "blocked"
	ExecStaleRef        ExecutionStatus = "stale_ref"
	ExecAmbiguousTarget ExecutionStatus = "ambiguous_target"
	ExecPausedByHuman   ExecutionStatus = "paused_by_human"
	ExecOutcomeUnknown  ExecutionStatus = "outcome_unknown"
	ExecFailed          ExecutionStatus = "failed"
)

type AssertionStatus string

const (
	AssertPassed       AssertionStatus = "passed"
	AssertFailed       AssertionStatus = "failed"
	AssertInconclusive AssertionStatus = "inconclusive"
	AssertNotRequested AssertionStatus = "not_requested"
)

type AttributionLevel string

const (
	AttrDirect     AttributionLevel = "direct"
	AttrCorrelated AttributionLevel = "correlated"
	AttrTemporal   AttributionLevel = "temporal"
	AttrBackground AttributionLevel = "background"
	AttrUnknown    AttributionLevel = "unknown"
)

type ObservedEvent struct {
	Seq         uint64            `json:"seq"`
	Epoch       uint64            `json:"epoch"`
	ActionID    string            `json:"action_id,omitempty"`
	Timestamp   time.Time         `json:"timestamp"`
	Category    string            `json:"category"` // "ui" | "network" | "log" | "state" | "proc" | "crash"
	Summary     string            `json:"summary"`
	Severity    string            `json:"severity,omitempty"`
	Attribution AttributionLevel  `json:"attribution"`
	Reason      string            `json:"reason,omitempty"`
	Fields      map[string]string `json:"fields,omitempty"`
	EvidenceRef string            `json:"evidence_ref,omitempty"`
}

type ExecutionReport struct {
	Status       ExecutionStatus `json:"status"`
	InputMethod  InputMethod     `json:"input_method,omitempty"`
	DurationMS   int64           `json:"duration_ms"`
	Error        string          `json:"error,omitempty"`
	Deduplicated bool            `json:"deduplicated,omitempty"`
}

type SettleReport struct {
	Status     string   `json:"status"` // "ack_only" | "settled" | "budget_exhausted" | "condition_met" | "timeout"
	DurationMS int64    `json:"duration_ms"`
	Pending    []string `json:"pending,omitempty"` // e.g. ["network", "animation"]
}

type AssertionReport struct {
	Status   AssertionStatus `json:"status"`
	Expected string          `json:"expected,omitempty"`
	Actual   string          `json:"actual,omitempty"`
	Reason   string          `json:"reason,omitempty"`
}

type ObservationReport struct {
	Coverage      map[string]string `json:"coverage"` // e.g. {"ui":"full", "network":"app_instrumented", "db":"read_only"}
	DroppedEvents int               `json:"dropped_events"`
	Cursor        uint64            `json:"cursor"`
	UIDiff        []string          `json:"ui_diff,omitempty"`
	Events        []ObservedEvent   `json:"events,omitempty"`
}

// ActionResult enforces the 4-dimensional verification contract.
type ActionResult struct {
	Identity       IdentityTuple     `json:"identity"`
	Execution      ExecutionReport   `json:"execution"`
	Settle         SettleReport      `json:"settle"`
	Assertion      AssertionReport   `json:"assertion"`
	Observation    ObservationReport `json:"observation"`
	EvidenceRefs   []string          `json:"evidence_refs,omitempty"`
	UpdatedSubtree *UISnapshot       `json:"updated_subtree,omitempty"`
}

// Deploy & Reset Scopes
type DeployMode string

const (
	DeployHot       DeployMode = "hot"
	DeployUpgrade   DeployMode = "upgrade"
	DeployReinstall DeployMode = "reinstall"
	DeployClean     DeployMode = "clean"
)

type ResetScope string

const (
	ResetProcess  ResetScope = "process"
	ResetAppData  ResetScope = "app-data"
	ResetDevice   ResetScope = "device"
	ResetScenario ResetScope = "scenario"
)

// Process & Crash Diagnostics
type ExitClassification string

const (
	ExitCrash            ExitClassification = "crash"
	ExitANR              ExitClassification = "anr"
	ExitHang             ExitClassification = "hang"
	ExitWatchdog         ExitClassification = "watchdog"
	ExitMemoryPressure   ExitClassification = "memory_pressure"
	ExitNormal           ExitClassification = "normal_exit"
	ExitChildProcessExit ExitClassification = "child_process_exit"
	ExitUnknown          ExitClassification = "unknown"
)

type ProcessMember struct {
	Role      string             `json:"role"` // "main" | "renderer" | "gpu" | "service" | "extension"
	Name      string             `json:"name"`
	PID       int                `json:"pid"`
	Running   bool               `json:"running"`
	RSSBytes  uint64             `json:"rss_bytes,omitempty"`
	Restarts  int                `json:"restarts,omitempty"`
	ExitClass ExitClassification `json:"exit_class,omitempty"`
	ExitCode  int                `json:"exit_code,omitempty"`
}

type ProcessGroupStatus struct {
	AppID       string          `json:"app_id"`
	BuildID     string          `json:"build_id,omitempty"`
	Members     []ProcessMember `json:"members"`
	IPCNotes    []string        `json:"ipc_notes,omitempty"`
	EvidenceIDs []string        `json:"evidence_ids,omitempty"`
}

// Preview & Background Non-Intrusive Streaming
type FramePacket struct {
	SessionID string    `json:"session_id"`
	Epoch     uint64    `json:"epoch"`
	FrameID   uint64    `json:"frame_id"`
	Format    string    `json:"format"` // "jpeg" | "webp" | "png" | "svg"
	Width     int       `json:"width"`
	Height    int       `json:"height"`
	Scale     float64   `json:"scale"`
	Data      []byte    `json:"data"`
	Captured  time.Time `json:"captured"`
}

type RemoteInputEvent struct {
	Kind   string `json:"kind"` // "pointer_down" | "pointer_up" | "pointer_move" | "tap" | "key" | "text" | "wheel"
	X      int    `json:"x,omitempty"`
	Y      int    `json:"y,omitempty"`
	Button int    `json:"button,omitempty"`
	DeltaX int    `json:"delta_x,omitempty"`
	DeltaY int    `json:"delta_y,omitempty"`
	Key    string `json:"key,omitempty"`
	Text   string `json:"text,omitempty"`
}

type ShareMode string

const (
	ShareViewOnly    ShareMode = "view-only"
	ShareInteractive ShareMode = "interactive"
)

type ShareConfig struct {
	SessionID  string        `json:"session_id"`
	Mode       ShareMode     `json:"mode"`
	TTL        time.Duration `json:"ttl"`
	MaxViewers int           `json:"max_viewers"`
	RelayURL   string        `json:"relay_url,omitempty"`
	LAN        string        `json:"lan,omitempty"` // see ShareRequest
	LANPort    int           `json:"lan_port,omitempty"`
}

type ShareLease struct {
	ShareID       string       `json:"share_id"`
	SessionID     string       `json:"session_id"`
	Mode          ShareMode    `json:"mode"`
	Token         string       `json:"token"`
	LANURL        string       `json:"lan_url"`
	RelayShareURL string       `json:"relay_share_url,omitempty"`
	MaxViewers    int          `json:"max_viewers"`
	ActiveViewers int          `json:"active_viewers"`
	ControlOwner  ControlOwner `json:"control_owner"`
	ExpiresAt     time.Time    `json:"expires_at"`
}

type SnapshotFile struct {
	Path       string `json:"path"`
	SizeBytes  int64  `json:"size_bytes"`
	SHA256     string `json:"sha256"`
	BackingRel string `json:"backing_rel,omitempty"`
}

type SnapshotInfo struct {
	Version        int               `json:"version"`
	Name           string            `json:"name"`
	Target         TargetOS          `json:"target"`
	Provider       string            `json:"provider"`
	Arch           string            `json:"arch,omitempty"`
	AppID          string            `json:"app_id,omitempty"`
	AppBuildID     string            `json:"app_build_id,omitempty"`
	ParentSnapshot string            `json:"parent_snapshot,omitempty"`
	Description    string            `json:"description,omitempty"`
	Portable       bool              `json:"portable"`
	SizeBytes      int64             `json:"size_bytes"`             // of Files
	MemoryBytes    int64             `json:"memory_bytes,omitempty"` // disk space of the saved memory, which is not in Files
	Files          []SnapshotFile    `json:"files,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
}
