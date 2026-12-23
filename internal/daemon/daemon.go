// Package daemon owns runtime leases and serializes changes to each session.
package daemon

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/engine"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
	"clivm/internal/snapshot"
	"clivm/internal/vision"
)

type ShareProvider interface {
	StartShare(ctx context.Context, sess p.SessionInfo, adapter adapters.DeviceAdapter, cfg p.ShareConfig, onControl func(p.ControlOwner) error) (*p.ShareLease, error)
	StopShare(ctx context.Context, sessionID string) error
}

type RuntimeFactory func() providers.RuntimeProvider
type DeviceFactory func(context.Context, *providers.InstanceHandle) (adapters.DeviceAdapter, error)
type AppFactory func(context.Context, *providers.InstanceHandle) (adapters.AppAdapter, error)

// Registry entries are tried in registration order when no provider is specified.
type Registry struct {
	entries []factories
	Share   ShareProvider
	// Release is that of snapshot.Store.
	Release map[string]func(device string) error
	// FastStart, if set, names the snapshot of a freshly booted guest that
	// sessions of the target start from when the request names none.
	FastStart func(p.TargetOS) string
}
type factories struct {
	runtime RuntimeFactory
	device  DeviceFactory
	app     AppFactory
}

func (r *Registry) Register(runtime RuntimeFactory, device DeviceFactory, app AppFactory) {
	r.entries = append(r.entries, factories{runtime, device, app})
}

type Daemon struct {
	registry   Registry
	snapshots  *snapshot.Store
	snapshotMu sync.RWMutex // keep a resolved snapshot live through lease publication
	mu         sync.Mutex
	sessions   map[string]*session
	ended      []endedSession // the latest, oldest first
	starting   map[sessionName]bool
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	cleanupErr error
}

type session struct {
	// ops serializes RPCs. Share callbacks take only mu, so Start/StopShare
	// can call back synchronously while the RPC retains lifecycle ownership.
	generation atomic.Uint64
	ops        sync.Mutex
	mu         sync.Mutex
	info       p.SessionInfo
	name       sessionName
	// published is the last SessionInfo copied while mu was held, so List
	// does not wait for a long operation that holds mu.
	published         atomic.Pointer[p.SessionInfo]
	arch              string
	provider          providers.RuntimeProvider
	device            adapters.DeviceAdapter
	app               adapters.AppAdapter
	exec              *engine.Executor
	share             ShareProvider
	stream            *sharedDevice
	recorder          *vision.SessionRecorder
	network           sessionNetwork
	launchScreenshots []string
	// created is set once the provider returns a handle to destroy.
	created bool
	lease   lease
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	err     error
}

func New(registry Registry) *Daemon {
	ctx, cancel := context.WithCancel(context.Background())
	store := snapshot.NewStore(snapshot.ResolveRoot())
	store.Release = registry.Release
	return &Daemon{registry: registry, snapshots: store, sessions: make(map[string]*session), ctx: ctx, cancel: cancel}
}

func (d *Daemon) Close() error {
	d.mu.Lock()
	d.cancel()
	d.mu.Unlock()
	d.wg.Wait()
	return d.cleanupErr
}

func recipeFor(req p.UpRequest) (p.EnvironmentRecipe, error) {
	var r p.EnvironmentRecipe
	if req.Recipe != nil {
		r = *req.Recipe
	} else if req.RecipePath != "" {
		f, err := os.Open(req.RecipePath)
		if err != nil {
			return r, err
		}
		defer f.Close()
		if err = json.NewDecoder(f).Decode(&r); err != nil {
			return r, fmt.Errorf("provide a decoded recipe or JSON recipe path: %w", err)
		}
	}
	if req.Name != "" {
		r.Name = req.Name
	}
	if req.Target != "" {
		r.Target = req.Target
	}
	if req.AppID != "" {
		r.AppID = req.AppID
	}
	if req.ArtifactPath != "" {
		r.ArtifactPath = req.ArtifactPath
	}
	if req.LeaseTTLSeconds != 0 {
		r.LeaseTTLSeconds = req.LeaseTTLSeconds
	}
	r.RequireCapabilities = slices.Concat(r.RequireCapabilities, req.RequireCapabilities)
	return r, nil
}

func ttl(seconds int) (time.Duration, error) {
	if seconds == 0 {
		return 2 * time.Hour, nil
	}
	if seconds < 0 || int64(seconds) > int64((1<<63-1)/time.Second) {
		return 0, invalid("invalid TTL")
	}
	return time.Duration(seconds) * time.Second, nil
}

func (d *Daemon) Up(parent context.Context, req p.UpRequest) (p.SessionInfo, error) {
	d.mu.Lock()
	if err := d.ctx.Err(); err != nil {
		d.mu.Unlock()
		return p.SessionInfo{}, err
	}
	d.wg.Add(1)
	d.mu.Unlock()
	defer d.wg.Done()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := context.AfterFunc(d.ctx, cancel)
	defer stop()
	if err := validateStability(req.WaitStableMS); err != nil {
		return p.SessionInfo{}, err
	}
	recipe, err := recipeFor(req)
	if err != nil {
		return p.SessionInfo{}, err
	}
	var snap p.SnapshotInfo
	var checkpoint string
	if req.Snapshot != "" {
		recipe.Snapshot = req.Snapshot
	}
	if recipe.Snapshot != "" {
		d.snapshotMu.RLock()
		defer d.snapshotMu.RUnlock()
		snap, checkpoint, err = d.snapshots.ResolveContext(ctx, recipe.Snapshot)
		if err != nil {
			return p.SessionInfo{}, snapshotError(err)
		}
		if recipe.Target != "" && recipe.Target != snap.Target || req.Provider != "" && req.Provider != snap.Provider {
			return p.SessionInfo{}, invalid("snapshot target/provider mismatch")
		}
		recipe.Target, req.Provider = snap.Target, snap.Provider
		if recipe.AppID == "" {
			recipe.AppID = snap.AppID
		}
		if recipe.Arch == "" {
			recipe.Arch = snap.Arch
		}
	}
	duration, err := ttl(recipe.LeaseTTLSeconds)
	if err != nil {
		return p.SessionInfo{}, err
	}
	name := sessionName{req.WorkspaceDir, req.SessionName}
	if err := d.reserveName(name); err != nil {
		return p.SessionInfo{}, err
	}
	defer d.releaseName(name)
	var unavailable []string
	for _, f := range d.registry.entries {
		provider := f.runtime()
		if req.Provider != "" && req.Provider != provider.Name() {
			continue
		}
		if o, ok := inner(provider).(providers.OptIn); ok && req.Provider == "" && o.OptIn() {
			continue
		}
		targets := provider.SupportedTargets()
		// Try the next provider for the target rather than fail in Start.
		if a, ok := provider.(providers.Availability); ok {
			if err := a.Available(); err != nil {
				if recipe.Target == "" || slices.Contains(targets, recipe.Target) {
					unavailable = append(unavailable, err.Error())
				}
				continue
			}
		}
		if recipe.Target == "" && len(targets) > 0 {
			recipe.Target = targets[0]
		}
		if !slices.Contains(targets, recipe.Target) {
			continue
		}
		note := ""
		if recipe.Snapshot == "" && !req.Cold && d.registry.FastStart != nil {
			if name := d.registry.FastStart(recipe.Target); name != "" {
				d.snapshotMu.RLock()
				defer d.snapshotMu.RUnlock() // the loop ends with this provider
				snap, checkpoint, err = d.fastStart(ctx, name, provider, recipe)
				if err != nil {
					log.Printf("Booting %s from its template, not from the fast start snapshot %s: %v", recipe.Target, name, err)
					note = fmt.Sprintf("the fast start snapshot %s was not used: %v. %s", name, err, repeatFastStart(recipe.Target))
					snap, checkpoint = p.SnapshotInfo{}, ""
				}
			}
		}
		spec := providers.InstanceSpec{InstanceID: rand.Text(), CheckpointPath: checkpoint, Recipe: recipe, Cold: req.Cold, BootInstead: checkpoint != "" && recipe.Snapshot == "", Headless: req.Headless == nil || *req.Headless}
		s := &session{name: name, arch: recipe.Arch, provider: provider, share: d.registry.Share, done: make(chan struct{})}
		identity := p.IdentityTuple{SessionID: rand.Text(), InstanceID: spec.InstanceID, EnvironmentID: recipe.Name}
		if identity.EnvironmentID == "" {
			identity.EnvironmentID = rand.Text()
		}
		s.info = p.SessionInfo{
			Name: name.name, WorkspaceDir: req.WorkspaceDir, Snapshot: snap.Name, StartNote: note, Identity: identity, Phase: p.PhaseAllocating,
			Target: recipe.Target, Provider: provider.Name(), Execution: provider.ExecutionKind(),
			AppID: recipe.AppID, ControlOwner: p.OwnerAgentControl, CreatedAt: time.Now(),
		}
		startup := p.DeployRequest{
			AppID: recipe.AppID, ArtifactPath: recipe.ArtifactPath, ArtifactSource: req.ArtifactSource,
			WaitStableMS: req.WaitStableMS, WaitForeground: req.WaitForeground, WaitVisible: req.WaitVisible,
		}
		if err = s.allocate(ctx, spec, f, startup); err != nil {
			if errors.Is(err, providers.ErrBusy) {
				err = &apiError{409, "host_busy", err.Error()}
			}
			cleanup := s.destroy()
			if !s.created {
				// Without a handle there is seldom anything to destroy, and
				// the attempt reports only an unknown instance.
				cleanup = nil
			}
			return p.SessionInfo{}, errors.Join(err, cleanup)
		}
		if s.info.Start == p.StartBooted && s.info.StartNote == "" && !req.Cold && snap.Metadata["memory"] == "saved" {
			s.info.StartNote = fmt.Sprintf("the memory in snapshot %s did not fit or failed, so the guest booted from the snapshot's disk. An update of the emulator or the host's system does that; the log of clivmd has more", snap.Name)
			if recipe.Snapshot == "" {
				s.info.StartNote += ". " + repeatFastStart(recipe.Target)
			}
		}
		if spec.BootInstead && s.info.Start == p.StartBooted && snapshotFitter(provider) != nil {
			// That guest has the provider's own disk, not the snapshot's.
			s.info.Snapshot = ""
			if s.info.StartNote != "" {
				s.info.StartNote += ". " + repeatFastStart(recipe.Target)
			}
		}
		if s.info.AppBuildID == "" && recipe.ArtifactPath == "" {
			s.info.AppBuildID = snap.AppBuildID
		}
		d.mu.Lock()
		if ctx.Err() != nil || d.ctx.Err() != nil {
			d.mu.Unlock()
			return p.SessionInfo{}, errors.Join(context.Canceled, s.destroy())
		}
		s.startLease(d.ctx, duration)
		s.publishLocked()
		d.sessions[identity.SessionID] = s
		info := s.info
		d.wg.Add(1)
		go d.reap(s, identity.SessionID)
		d.mu.Unlock()
		return info, nil
	}
	if len(unavailable) > 0 {
		return p.SessionInfo{}, unsupported(strings.Join(unavailable, "; "))
	}
	return p.SessionInfo{}, d.noProvider(recipe.Target, req.Provider)
}

// noProvider says what to do when no provider serves a request. Providers are
// registered from the saved configuration when the daemon starts.
func (d *Daemon) noProvider(target p.TargetOS, name string) error {
	var known []string
	for _, f := range d.registry.entries {
		provider := f.runtime()
		if target == "" || slices.Contains(provider.SupportedTargets(), target) {
			known = append(known, provider.Name())
		}
	}
	what, option := "a guest", ""
	if target != "" {
		what, option = string(target), " --target "+string(target)
	}
	msg := "nothing is set up to run " + what
	if name != "" {
		msg = fmt.Sprintf("provider %s is not set up to run %s", name, what)
		if len(known) > 0 {
			msg += fmt.Sprintf(" (this clivmd has %s)", strings.Join(known, ", "))
		}
	}
	return unsupported(fmt.Sprintf("%s. Run clivm doctor%s, then clivm setup%s. If that is done, end the other sessions and restart clivmd, which reads the configuration when it starts", msg, option, option))
}

func repeatFastStart(target p.TargetOS) string {
	return fmt.Sprintf("clivm setup --target %s --fast-start makes a new one", target)
}

// fastStart resolves the snapshot that stands in for a boot of the provider's
// template. It returns none for another provider's. Hold d.snapshotMu.
func (d *Daemon) fastStart(ctx context.Context, name string, provider providers.RuntimeProvider, recipe p.EnvironmentRecipe) (p.SnapshotInfo, string, error) {
	snap, dir, err := d.snapshots.ResolveContext(ctx, name)
	switch {
	case err != nil:
		return snap, "", err
	case snap.Provider != provider.Name():
		return p.SnapshotInfo{}, "", nil // the request asks for another one
	case snap.Target != recipe.Target:
		return snap, "", fmt.Errorf("it is for %s", snap.Target)
	case recipe.Arch != "" && snap.Arch != "" && recipe.Arch != snap.Arch:
		return snap, "", fmt.Errorf("it is for %s", snap.Arch)
	}
	if fitter := snapshotFitter(provider); fitter != nil {
		if err := fitter.SnapshotFits(dir); err != nil {
			return snap, "", err
		}
	} else if !snapshot.FitsTemplate(snap, templateDir(provider)) {
		return snap, "", errors.New("the template has changed since")
	}
	return snap, dir, nil
}

// snapshotFitter returns nil when a snapshot is compared with the provider's
// template directory instead.
func snapshotFitter(provider providers.RuntimeProvider) providers.SnapshotFitter {
	fitter, _ := inner(provider).(providers.SnapshotFitter)
	return fitter
}

// inner returns the provider in a wrapper that does not forward every
// optional interface.
func inner(provider providers.RuntimeProvider) providers.RuntimeProvider {
	if w, ok := provider.(unwrapper); ok {
		return w.Unwrap()
	}
	return provider
}

type unwrapper interface {
	Unwrap() providers.RuntimeProvider
}

func templateDir(provider providers.RuntimeProvider) string {
	if t, ok := provider.(interface{ TemplateDir() string }); ok {
		return t.TemplateDir()
	}
	return ""
}

func (s *session) allocate(ctx context.Context, spec providers.InstanceSpec, f factories, startup p.DeployRequest) error {
	handle, err := s.provider.Create(ctx, spec)
	s.created = handle != nil
	if handle != nil && handle.InstanceID != "" {
		s.info.Identity.InstanceID = handle.InstanceID
	}
	if err != nil {
		return err
	}
	if handle == nil {
		return errors.New("provider returned no handle")
	}
	if err = s.provider.Start(ctx, s.info.Identity.InstanceID); err != nil {
		return err
	}
	s.device, err = f.device(ctx, handle)
	if err != nil {
		return err
	}
	if s.device == nil {
		return errors.New("missing device adapter")
	}
	s.device = withHybrid(s.device, spec.Recipe)
	if f.app != nil {
		s.app, err = f.app(ctx, handle)
		if err != nil {
			return err
		}
	}
	s.newEpoch()
	if err = s.restoreBarrier(ctx, startup); err != nil {
		return err
	}
	// An unavailable bridge or fixture after a failed launch must not tear
	// down the device before the caller can inspect it.
	if s.info.AppCheck.FailureReason != "" {
		return nil
	}
	if len(spec.Recipe.RequireCapabilities) > 0 {
		caps := s.capabilities(ctx).Capabilities
		for _, name := range spec.Recipe.RequireCapabilities {
			if caps[name].Status != p.CapAvailable {
				return unsupported("required capability unavailable: " + name)
			}
		}
	}
	if name := spec.Recipe.DefaultFixture; name != "" {
		if !s.bridge(ctx) {
			return unsupported("fixture requires app bridge")
		}
		return s.app.ApplyFixture(ctx, name, nil)
	}
	return nil
}

func (s *session) newEpoch() {
	s.info.Identity.Epoch = s.generation.Add(1)
	s.info.Phase = p.PhaseNewEpoch
	s.info.UIRevision++
	s.info.EventCursor = 0
	s.info.AppPID = 0
	s.exec = engine.NewExecutor(&s.info, s.device, s.app)
}

func (s *session) endApp(ctx context.Context) error {
	group, err := s.device.ProcessGroup(ctx, s.info.AppID)
	if err != nil {
		return err
	}
	if group == nil || !slices.ContainsFunc(group.Members, func(m p.ProcessMember) bool { return m.Running }) {
		return nil
	}
	return s.device.StopApp(ctx, s.info.AppID)
}

const maxClockSkewMS = 1000

func (s *session) restoreBarrier(ctx context.Context, startup p.DeployRequest) error {
	r, err := s.provider.VerifyRestoreBarrier(ctx, s.info.Identity.InstanceID)
	if err != nil {
		return err
	}
	if r.FailureReason != "" {
		return errors.New(r.FailureReason)
	}
	if !r.ChannelOK {
		return errors.New("control channel disconnected")
	}
	s.info.Phase = p.PhaseChannelReconnected
	if r.ClockSkewMS < -maxClockSkewMS || r.ClockSkewMS > maxClockSkewMS {
		return fmt.Errorf("clock skew %d ms", r.ClockSkewMS)
	}
	s.info.ClockSkewMS = r.ClockSkewMS
	s.info.Phase = p.PhaseClockSyncVerified
	if !r.NetworkResetOK {
		return errors.New("network reset failed")
	}
	s.info.Phase = p.PhaseNetworkReset
	if !r.GraphicsCanaryOK {
		return errors.New("graphics canary failed")
	}
	frame, err := s.device.CaptureFrame(ctx, s.info.Identity.Epoch)
	if err != nil {
		return err
	}
	if frame == nil || len(frame.Data) == 0 || frame.Epoch != 0 && frame.Epoch != s.info.Identity.Epoch {
		return errors.New("empty or stale graphics canary")
	}
	s.info.Phase = p.PhaseGraphicsCanaryOK
	switch {
	case s.info.Start != "": // an app or its data was reset
	case r.Continued:
		s.info.Start, s.info.StartNote = p.StartContinued, r.StartNote
	default:
		s.info.Start, s.info.StartNote = p.StartBooted, cmp.Or(r.StartNote, s.info.StartNote)
	}
	if r.Continued && !r.KeepApp && s.info.AppID != "" {
		// The app starts anew from its saved data, as after a boot.
		if err := s.endApp(ctx); err != nil {
			return fmt.Errorf("end the app that ran in the snapshot: %w", err)
		}
	}
	switch {
	case startup.ArtifactPath != "":
		_, err = s.deploy(ctx, startup)
	case s.info.AppID != "":
		err = s.launchAndVerify(ctx, startup)
	default:
		s.info.AppStatus = p.AppStatusNone
		s.info.AppCheck = &p.AppHealthReport{Stage: "none", CheckedAt: time.Now().UTC()}
	}
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	s.info.Phase = p.PhaseLeased
	return nil
}

func (s *session) reset(ctx context.Context, req p.ResetRequest) (p.SessionInfo, error) {
	if req.Scope == "" {
		req.Scope = p.ResetDevice
	}
	// A provider without app-level resets still has an adapter that can stop
	// and launch the app. Another unsupported scope is refused, and the
	// session keeps running. A provider that lists its scopes lets the
	// refusal come before shares and recordings end.
	restart := req.Scope == p.ResetProcess && s.info.AppID != ""
	refuse := func() error {
		return unsupported(fmt.Sprintf("%s does not support reset %s; the session is still running", s.info.Provider, req.Scope))
	}
	listed := true
	if scoper, ok := s.provider.(providers.ResetScoper); ok {
		if scopes := scoper.ResetScopes(); scopes != nil && !slices.Contains(scopes, req.Scope) {
			if !restart {
				return s.info, refuse()
			}
			listed = false
		}
	}
	if err := s.stopShare(ctx); err != nil {
		return s.info, err
	}
	s.keepRecording()
	s.newEpoch()
	s.info.ControlOwner = p.OwnerAgentControl
	var err error
	if listed {
		err = s.provider.Reset(ctx, s.info.Identity.InstanceID, req.Scope)
	}
	if !listed || errors.Is(err, errors.ErrUnsupported) {
		if !restart {
			s.info.Phase = p.PhaseLeased
			return s.info, refuse()
		}
		if err = s.device.StopApp(ctx, s.info.AppID); err == nil {
			err = s.launchAndVerify(ctx, p.DeployRequest{})
		}
		if err == nil {
			s.info.Phase = p.PhaseLeased
		}
		return s.info, err
	}
	if err == nil {
		if req.Scope == p.ResetDevice {
			s.info.Start, s.info.StartNote = "", ""
		}
		err = s.restoreBarrier(ctx, p.DeployRequest{})
	}
	if err != nil {
		s.info.Phase = p.PhaseFailed
		s.cancel()
	}
	return s.info, err
}

// A monotonic deadline also interrupts an in-flight wait. Destruction always
// gets a fresh context, independent of the expired lease or lost HTTP client.
func (d *Daemon) reap(s *session, id string) {
	defer d.wg.Done()
	<-s.ctx.Done()
	s.lease.stop()
	s.ops.Lock()
	s.mu.Lock()
	s.info.Phase = p.PhaseReleased
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err := s.stopShare(ctx)
	cancel()
	s.keepRecording()
	if s.network.gate != nil {
		err = errors.Join(err, s.network.gate.Close())
	}
	s.err = errors.Join(err, s.destroy())
	s.publishLocked()
	s.mu.Unlock()
	s.ops.Unlock()
	d.mu.Lock()
	d.cleanupErr = errors.Join(d.cleanupErr, s.err)
	delete(d.sessions, id)
	d.rememberLocked(endedSession{id, s.name, time.Now(), context.Cause(s.ctx) == errLeaseOver, s.info.SavedRecording})
	close(s.done)
	d.mu.Unlock()
}

func (s *session) destroy() error {
	for _, path := range s.launchScreenshots {
		_ = os.Remove(path)
	}
	var err error
	for range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err = s.provider.Destroy(ctx, s.info.Identity.InstanceID)
		cancel()
		if err == nil {
			return nil
		}
	}
	return fmt.Errorf("destroy instance %s: %w", s.info.Identity.InstanceID, err)
}
