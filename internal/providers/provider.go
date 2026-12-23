package providers

import (
	"context"
	"errors"

	"clivm/internal/protocol"
)

// ErrBusy matches a start that other sessions hold up. It succeeds once one
// of them ends.
var ErrBusy = errors.New("held by another session")

// Busy returns an error that reads msg and matches ErrBusy.
func Busy(msg string) error { return busyError(msg) }

type busyError string

func (e busyError) Error() string      { return string(e) }
func (busyError) Is(target error) bool { return target == ErrBusy }

// InstanceSpec specifies how a RuntimeProvider allocates or clones a target instance.
type InstanceSpec struct {
	InstanceID     string
	Recipe         protocol.EnvironmentRecipe
	WorkDir        string
	Headless       bool
	TemplateDir    string
	CheckpointPath string
	// Cold asks for a boot even if the template or checkpoint holds the
	// memory of a running guest. Create fails if it can only continue.
	Cold bool
	// BootInstead tells that CheckpointPath holds no more than a freshly
	// booted guest. A provider that cannot continue it may boot instead and
	// tell why in BarrierReport.StartNote.
	BootInstead bool
}

// InstanceHandle describes a running or paused runtime instance.
type InstanceHandle struct {
	InstanceID      string                 `json:"instance_id"`
	ProviderName    string                 `json:"provider_name"`
	Target          protocol.TargetOS      `json:"target"`
	Execution       protocol.ExecutionKind `json:"execution"`
	ControlEndpoint string                 `json:"control_endpoint"`
	AppBridgeAddr   string                 `json:"app_bridge_addr,omitempty"`
	WorkDir         string                 `json:"work_dir"`
	Metadata        map[string]string      `json:"metadata,omitempty"`
}

// BarrierReport captures the verification results of the mandatory Restore Barrier.
type BarrierReport struct {
	ChannelOK        bool  `json:"channel_ok"`
	ClockSkewMS      int64 `json:"clock_skew_ms"`
	NetworkResetOK   bool  `json:"network_reset_ok"`
	GraphicsCanaryOK bool  `json:"graphics_canary_ok"`
	// Continued tells that the guest did not boot but goes on from the
	// memory in its snapshot, with the apps that ran then.
	Continued bool `json:"continued,omitempty"`
	// KeepApp has the daemon leave such an app alone, as the provider has
	// ended it or lets it go on.
	KeepApp bool `json:"keep_app,omitempty"`
	// StartNote tells why a guest that was to continue booted instead.
	StartNote     string `json:"start_note,omitempty"`
	FailureReason string `json:"failure_reason,omitempty"`
}

// RuntimeProvider manages VM / Simulator / Container lifecycle independently of UI automation.
type RuntimeProvider interface {
	Name() string
	SupportedTargets() []protocol.TargetOS
	ExecutionKind() protocol.ExecutionKind
	LifecycleCapabilities() protocol.LifecycleCapabilities

	Create(ctx context.Context, spec InstanceSpec) (*InstanceHandle, error)
	Start(ctx context.Context, instanceID string) error
	Pause(ctx context.Context, instanceID string) error
	Resume(ctx context.Context, instanceID string) error
	VerifyRestoreBarrier(ctx context.Context, instanceID string) (BarrierReport, error)
	Reset(ctx context.Context, instanceID string, scope protocol.ResetScope) error
	FocusNativeWindow(ctx context.Context, instanceID string) error
	Destroy(ctx context.Context, instanceID string) error
}

// Availability is optional. A provider that cannot start any instance on
// this host or build explains why, so the daemon can try the next provider
// registered for the target instead of failing inside Start.
type Availability interface {
	Available() error
}

// OptIn is optional. A provider that stands in for only a part of its target,
// such as one that runs an app without its system, is used only by requests
// that name it.
type OptIn interface {
	OptIn() bool
}

// DisplayCapturer is optional. It reads the virtual display from the
// hypervisor, such as a QEMU screendump, without involving the guest. It
// returns PNG data and the frame size.
type DisplayCapturer interface {
	CaptureFrame(ctx context.Context, instanceID string) (data []byte, width, height int, err error)
}

type latestFrameKey struct{}

// WithLatestFrame marks a capture that may return the newest frame the
// display already has. A recorder polls again a frame later, so it need not
// wait for a frame newer than its request, as a screenshot after input does.
func WithLatestFrame(ctx context.Context) context.Context {
	return context.WithValue(ctx, latestFrameKey{}, true)
}

// LatestFrame reports whether ctx came from WithLatestFrame.
func LatestFrame(ctx context.Context) bool {
	latest, _ := ctx.Value(latestFrameKey{}).(bool)
	return latest
}

// ResetScoper is optional. A provider that resets only some scopes lists
// them, so the daemon can refuse another scope before it ends shares and
// recordings. Other providers return ErrUnsupported from Reset.
type ResetScoper interface {
	ResetScopes() []protocol.ResetScope
}

// WarmSnapshotSaver is optional. Snapshots belong to the running instance.
type WarmSnapshotSaver interface {
	SaveWarmSnapshot(ctx context.Context, instanceID, name string) error
}

type SnapshotSaveOptions struct {
	Name        string
	Description string
	// DiskOnly leaves out the memory of a running guest, which a provider
	// may otherwise save too for a faster start.
	DiskOnly bool
}

type SnapshotArtifact struct {
	Provider string            `json:"provider"`
	Target   protocol.TargetOS `json:"target"`
	Arch     string            `json:"arch,omitempty"`
	Portable bool              `json:"portable"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

type SnapshotProvider interface {
	SaveSnapshot(ctx context.Context, instanceID, dstDir string, opts SnapshotSaveOptions) (SnapshotArtifact, error)
}

// SnapshotFitter is optional. A provider without a template directory tells
// itself whether the guest in the stored snapshot dir can stand in for a boot,
// and why not.
type SnapshotFitter interface {
	SnapshotFits(dir string) error
}
