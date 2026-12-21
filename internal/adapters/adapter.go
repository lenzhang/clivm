package adapters

import (
	"context"
	"time"

	"clivm/internal/protocol"
)

type StateRootInfo struct {
	Alias    string                    `json:"alias"` // e.g. "@sandbox", "@prefs", "@cache"
	Status   protocol.CapabilityStatus `json:"status"`
	Access   string                    `json:"access,omitempty"` // "ro" | "rw"
	RealPath string                    `json:"real_path,omitempty"`
	Reason   string                    `json:"reason,omitempty"`
}

type DeployReport struct {
	AppID      string `json:"app_id"`
	BuildID    string `json:"build_id"`
	PID        int    `json:"pid"`
	Replaced   bool   `json:"replaced"`
	DurationMS int64  `json:"duration_ms"`
}

// DeviceAdapter provides non-intrusive background UI inspection, virtual input injection,
// background frame capture (never hijacking host physical mouse/focus), and OS-level probes.
type DeviceAdapter interface {
	Name() string
	Capabilities(ctx context.Context) map[string]protocol.CapabilityDescriptor

	DeployApp(ctx context.Context, artifactPath string, mode protocol.DeployMode) (DeployReport, error)
	LaunchApp(ctx context.Context, appID string) (int, error)
	StopApp(ctx context.Context, appID string) error

	InspectUI(ctx context.Context, epoch uint64, query protocol.UIQuery) (*protocol.UISnapshot, error)
	PerformAction(ctx context.Context, epoch uint64, req protocol.ActionRequest) (protocol.ExecutionReport, error)

	// Background virtual framebuffer & virtual HID (zero host cursor/focus interference)
	CaptureFrame(ctx context.Context, epoch uint64) (*protocol.FramePacket, error)
	InjectRemoteInput(ctx context.Context, ev protocol.RemoteInputEvent) error

	// OS-level gray-box probes
	ProcessGroup(ctx context.Context, appID string) (*protocol.ProcessGroupStatus, error)
	StateRoots(ctx context.Context, appID string) ([]StateRootInfo, error)
	QuerySQLiteReadOnly(ctx context.Context, rootAlias, relDBPath, sqlQuery string) ([]map[string]any, error)
	DrainOSEvents(ctx context.Context, epoch uint64, sinceCursor uint64) ([]protocol.ObservedEvent, uint64, error)
}

// OSEventPacer lets an adapter that queries the guest for OS events say how
// often polling is worthwhile. The engine skips DrainOSEvents between
// intervals in its wait and pre-action polls; explicit event reads are fresh.
type OSEventPacer interface {
	OSEventDrainInterval() time.Duration
}

// OSEventPoller lets an adapter keep expensive OS log collection off the
// polling loop. DrainOSEventsCached returns what the latest scan found,
// starts a background refresh when the cache is stale, and does not wait for
// a guest command. Its cursor and epoch rules match DrainOSEvents.
type OSEventPoller interface {
	DrainOSEventsCached(ctx context.Context, epoch uint64, sinceCursor uint64) ([]protocol.ObservedEvent, uint64, error)
}

// AppAdapter (L1 Debug Bridge) talks to the optional `#if DEBUG` in-app CLIVM bridge
// for 100% attributed network traces, live WAL-safe DB assertions, business fixtures, and virtual app clock.
type AppAdapter interface {
	Available(ctx context.Context) bool
	Capabilities(ctx context.Context) map[string]protocol.CapabilityDescriptor

	ApplyFixture(ctx context.Context, fixtureName string, params map[string]any) error
	VerifyFixture(ctx context.Context, fixtureName string) (bool, string, error)
	QueryLiveSQL(ctx context.Context, dbName, sqlQuery string) ([]map[string]any, error)
	GetRuntimeKV(ctx context.Context, namespace, key string) (any, bool, error)

	FreezeClock(ctx context.Context, at time.Time) error
	AdvanceClock(ctx context.Context, delta time.Duration) (time.Time, error)

	DrainAppEvents(ctx context.Context, epoch uint64, sinceCursor uint64) ([]protocol.ObservedEvent, uint64, error)
}
