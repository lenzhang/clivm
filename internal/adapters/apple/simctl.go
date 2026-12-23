// Package apple implements headless CoreSimulator and macOS guest transports.
package apple

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/hotdeploy"
	"clivm/internal/inject"
	p "clivm/internal/protocol"
)

type Runner func(context.Context, string, ...string) ([]byte, error)

func (run Runner) command(ctx context.Context, bin string, args ...string) ([]byte, error) {
	if run != nil {
		return run(ctx, bin, args...)
	}
	start := time.Now()
	cmd := exec.CommandContext(ctx, bin, args...)
	// A child that inherits stdout must not delay the error after a kill.
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err == nil {
		return out, nil
	}
	var stderr string
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		out, stderr = nil, strings.TrimSpace(string(exit.Stderr))
	}
	// Report the expired context rather than "signal: killed".
	if ctxErr := ctx.Err(); ctxErr != nil {
		err = fmt.Errorf("killed after %s: %w", time.Since(start).Round(100*time.Millisecond), ctxErr)
	}
	if stderr != "" {
		return out, fmt.Errorf("%s: %w: %s", bin, err, stderr)
	}
	return out, fmt.Errorf("%s: %w", bin, err)
}

// Simctl errors start with the subcommand, such as "simctl bootstatus: ".
func (run Runner) Simctl(ctx context.Context, args ...string) ([]byte, error) {
	out, err := run.command(ctx, "xcrun", append([]string{"simctl"}, args...)...)
	if err != nil && len(args) > 0 {
		err = fmt.Errorf("simctl %s: %w", args[0], err)
	}
	return out, err
}

type Simulator struct {
	// gesture pairs a share viewer's press and release.
	gesture                adapters.Gesture
	UDID, AppID, SessionID string
	DiagnosticReportsDir   string
	Run                    Runner
	Injection              *inject.DarwinInjectConfig
	// Baguette and WDA read the screen and touch it. Baguette is used if both
	// are set. Without either only simctl's own functions work.
	Baguette *Baguette
	WDA      *WDAClient
	frames   atomic.Uint64
	pid      atomic.Int64
	// frameSize holds the last screenshot as width<<32 | height and scale
	// the derived pixels per point as float64 bits. See screenScale.
	frameSize, scale atomic.Uint64
	// scaleMu guards the probe that derives scale for frames. See frameScale.
	scaleMu      sync.Mutex
	scaleProbing bool
	scaleRetry   time.Time
	scaleBackoff time.Duration

	crashMu     sync.Mutex
	crashSeq    uint64
	seenCrashes map[[32]byte]time.Time

	// logMu guards the cached crash-log scan that polling reads without
	// blocking on simctl.
	logMu       sync.Mutex
	logReports  []crashReport
	logScanned  time.Time
	logScanning bool
}

const (
	simOSPollInterval = time.Second
	simLogRefresh     = 3 * time.Second
)

// OSEventDrainInterval paces directory scans while the engine polls.
func (*Simulator) OSEventDrainInterval() time.Duration { return simOSPollInterval }

// DrainOSEventsCached returns events found in recent report files and the
// latest crash-log scan. A stale log scan refreshes in the background; the
// polling loop never waits for `simctl spawn log show`.
func (s *Simulator) DrainOSEventsCached(ctx context.Context, epoch, since uint64) ([]p.ObservedEvent, uint64, error) {
	reports := s.recentCrashes(ctx)
	if len(reports) == 0 && s.UDID != "" && s.AppID != "" && ctx.Err() == nil {
		reports = s.cachedCrashLogs()
	}
	events, cursor := s.crashEvents(reports, epoch, since)
	return events, cursor, nil
}

var _ adapters.DeviceAdapter = (*Simulator)(nil)

func (*Simulator) Name() string { return "apple-simctl" }

func (s *Simulator) Capabilities(ctx context.Context) map[string]p.CapabilityDescriptor {
	ui, source := p.CapConditional, "baguette"
	if s.WDA != nil || s.Baguette != nil {
		ui = p.CapAvailable
	}
	if s.WDA != nil && s.Baguette == nil {
		source = "WDA"
	}
	return map[string]p.CapabilityDescriptor{
		"capture.screenshot": {Status: p.CapAvailable, Source: "simctl"},
		"ui.tree":            {Status: ui, Source: source},
		"ui.interact":        {Status: ui, Source: source},
		"state.roots":        {Status: p.CapAvailable, Source: "simctl"},
	}
}

func (s *Simulator) plist(ctx context.Context, path, key string) (string, error) {
	data, err := s.Run.command(ctx, "/usr/bin/plutil", "-extract", key, "raw", "-o", "-", "--", filepath.Join(path, "Info.plist"))
	if err != nil {
		return "", err
	}
	value := strings.TrimSpace(string(data))
	if value == "" || filepath.Base(value) != value || value == ".." || value == "." {
		return "", fmt.Errorf("invalid %s", key)
	}
	return value, nil
}

// ValidateBundle runs before allocating a clone and again before install.
func (s *Simulator) ValidateBundle(ctx context.Context, path string) (string, error) {
	if filepath.Ext(path) != ".app" {
		return "", errors.New("apple-simctl requires an iOS Simulator .app bundle")
	}
	exe, err := s.plist(ctx, path, "CFBundleExecutable")
	if err != nil {
		return "", err
	}
	binary := filepath.Join(path, exe)
	if err := ValidateSimulatorBinary(binary); err != nil {
		return "", err
	}
	return binary, nil
}

func (s *Simulator) DeployApp(ctx context.Context, path string, mode p.DeployMode) (adapters.DeployReport, error) {
	start := time.Now()
	var report adapters.DeployReport
	binary, err := s.ValidateBundle(ctx, path)
	if err != nil {
		return report, err
	}
	app, err := s.plist(ctx, path, "CFBundleIdentifier")
	if err != nil {
		return report, err
	}
	if s.AppID != "" && s.AppID != app {
		return report, fmt.Errorf("expected bundle %s, got %s", s.AppID, app)
	}
	f, err := os.Open(binary)
	if err != nil {
		return report, err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err = io.Copy(hash, f); err != nil {
		return report, err
	}
	report.AppID = app
	report.BuildID = fmt.Sprintf("%x", hash.Sum(nil))
	install := true
	switch mode {
	case p.DeployHot:
		out, lookupErr := s.Run.Simctl(ctx, "get_app_container", s.UDID, app, "app")
		if lookupErr == nil {
			install = false
			if err = s.StopApp(ctx, app); err != nil {
				return report, err
			}
			report.Replaced, err = s.syncBundle(ctx, path, strings.TrimSpace(string(out)))
			if err != nil {
				return report, err
			}
		} else if ctx.Err() != nil {
			return report, ctx.Err()
		}
	case p.DeployClean, p.DeployReinstall:
		if _, err = s.Run.Simctl(ctx, "uninstall", s.UDID, app); err != nil {
			return report, err
		}
	case p.DeployUpgrade, "":
	default:
		return report, errors.ErrUnsupported
	}
	if install {
		if _, err = s.Run.Simctl(ctx, "install", s.UDID, path); err != nil {
			return report, err
		}
		report.Replaced = true
	}
	report.PID, err = s.LaunchApp(ctx, app)
	report.DurationMS = time.Since(start).Milliseconds()
	return report, err
}

// syncBundle mirrors only the installed code bundle after stopping the app.
func (s *Simulator) syncBundle(ctx context.Context, src, dst string) (bool, error) {
	if !filepath.IsAbs(dst) || filepath.Ext(dst) != ".app" || filepath.Clean(dst) != dst {
		return false, errors.New("invalid simulator app container")
	}
	info, err := os.Lstat(dst)
	if err != nil || !info.IsDir() {
		return false, errors.New("expected a directory for the installed simulator app")
	}
	src, err = filepath.Abs(src)
	if err != nil {
		return false, err
	}
	src, err = filepath.EvalSymlinks(src)
	if err != nil {
		return false, err
	}
	dst, err = filepath.EvalSymlinks(dst)
	if err != nil {
		return false, err
	}
	if src == dst || strings.HasPrefix(src, dst+"/") || strings.HasPrefix(dst, src+"/") {
		return false, errors.New("overlapping simulator app bundles")
	}
	report, err := hotdeploy.SyncAppBundle(ctx, src, dst)
	return !report.Unchanged, err
}

func (s *Simulator) LaunchApp(ctx context.Context, app string) (int, error) {
	run := s.Run
	if s.Injection != nil {
		if app == "" || (s.AppID != "" && app != s.AppID) {
			return 0, errors.New("expected configured debug application")
		}
		path, err := s.Run.Simctl(ctx, "get_app_container", s.UDID, app, "app")
		if err != nil {
			return 0, err
		}
		cfg := *s.Injection
		cfg.TargetBinary, err = s.ValidateBundle(ctx, strings.TrimSpace(string(path)))
		if err != nil {
			return 0, err
		}
		env := cfg.SimctlChildEnv()
		if env == nil {
			return 0, fmt.Errorf("debug bridge launch: %w", cfg.Validate(true))
		}
		run = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
			var launch []string
			for k, v := range env {
				launch = append(launch, k+"="+v)
			}
			launch = append(launch, bin)
			return s.Run.command(ctx, "/usr/bin/env", append(launch, args...)...)
		}
	}
	data, err := run.Simctl(ctx, "launch", s.UDID, app)
	if err != nil {
		return 0, err
	}
	id, raw, ok := strings.Cut(strings.TrimSpace(string(data)), ":")
	pid, err := strconv.Atoi(strings.TrimSpace(raw))
	if !ok || id != app || err != nil || pid <= 0 {
		return 0, fmt.Errorf("invalid simctl launch response %q", data)
	}
	// ProcessGroup tracks only the configured app, even after an explicit
	// launch of a different bundle.
	if app == s.AppID {
		s.pid.Store(int64(pid))
		// An in-app bridge starts with the app. Probe the scale again now.
		s.scaleMu.Lock()
		s.scaleRetry, s.scaleBackoff = time.Time{}, 0
		s.scaleMu.Unlock()
	}
	return pid, nil
}

// StopApp also succeeds when the app is not running, such as after a crash.
func (s *Simulator) StopApp(ctx context.Context, app string) error {
	_, err := s.Run.Simctl(ctx, "terminate", s.UDID, app)
	if err == nil || notRunning(err) {
		s.pid.Store(0)
		return nil
	}
	return err
}

// notRunning reports the ESRCH that simctl terminate returns for an app that
// is not running. Xcode 27 says "found nothing to terminate".
func notRunning(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "domain=NSPOSIXErrorDomain, code=3)") ||
		strings.Contains(msg, "found nothing to terminate") || strings.Contains(msg, "No such process")
}

func (s *Simulator) StateRoots(ctx context.Context, app string) ([]adapters.StateRootInfo, error) {
	out, err := s.Run.Simctl(ctx, "get_app_container", s.UDID, app, "data")
	if err != nil {
		return nil, err
	}
	path := strings.TrimSpace(string(out))
	if err := OwnContainer(s.UDID, path); err != nil {
		return nil, err
	}
	return []adapters.StateRootInfo{{Alias: "@sandbox", Status: p.CapAvailable, Access: "ro", RealPath: path}}, nil
}

var simulatorDir = regexp.MustCompile(`/CoreSimulator/Devices/([0-9A-Fa-f-]{36})/`)

// OwnContainer refuses a path inside another Simulator, which simctl reports
// for a clone whose apps are still registered at the source. Resetting or
// reading it would hit the wrong session.
func OwnContainer(udid, path string) error {
	if m := simulatorDir.FindStringSubmatch(path); m != nil && !strings.EqualFold(m[1], udid) {
		return fmt.Errorf("the app of Simulator %s is registered in Simulator %s: deploy the app again", udid, m[1])
	}
	return nil
}

func (s *Simulator) ProcessGroup(ctx context.Context, app string) (*p.ProcessGroupStatus, error) {
	pid := int(s.pid.Load())
	if pid == 0 || app != s.AppID {
		return nil, errors.ErrUnsupported
	}
	out, err := s.Run.Simctl(ctx, "spawn", s.UDID, "launchctl", "list")
	if err != nil {
		return nil, err
	}
	running := false
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[0] == strconv.Itoa(pid) && strings.Contains(fields[2], app) {
			running = true
			break
		}
	}
	return &p.ProcessGroupStatus{AppID: app, Members: []p.ProcessMember{{Name: app, Role: "main", PID: pid, Running: running}}}, nil
}

func (s *Simulator) CaptureFrame(ctx context.Context, epoch uint64) (*p.FramePacket, error) {
	// Recent simctl versions treat "-" as a literal filename.
	dir, err := os.MkdirTemp("", "clivm-simshot-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	outPath := filepath.Join(dir, "frame.png")
	if _, err := s.Run.Simctl(ctx, "io", s.UDID, "screenshot", "--type=png", outPath); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("empty simctl screenshot")
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("invalid simctl screenshot: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, errors.New("invalid simctl screenshot dimensions")
	}
	s.frameSize.Store(uint64(cfg.Width)<<32 | uint64(uint32(cfg.Height)))
	scale := s.frameScale(ctx, cfg.Width, cfg.Height)
	return &p.FramePacket{Epoch: epoch, SessionID: s.SessionID, FrameID: s.frames.Add(1), Format: "png", Width: cfg.Width, Height: cfg.Height, Scale: scale, Data: data, Captured: time.Now()}, nil
}

// QuerySQLiteReadOnly reads the live database: the Simulator's files are files
// of this Mac, and SQLite's locks hold between the app and the query.
func (s *Simulator) QuerySQLiteReadOnly(ctx context.Context, root, db, sql string) ([]map[string]any, error) {
	sql = strings.TrimSuffix(strings.TrimSpace(sql), ";")
	if root != "" && root != "@sandbox" || strings.Contains(sql, ";") ||
		!strings.HasPrefix(strings.ToLower(sql), "select ") && !strings.HasPrefix(strings.ToLower(sql), "with ") {
		return nil, errors.New("expected @sandbox database and one SELECT")
	}
	roots, err := s.StateRoots(ctx, s.AppID)
	if err != nil {
		return nil, err
	}
	dir := roots[0].RealPath
	if !filepath.IsAbs(dir) {
		return nil, errors.New("invalid simulator data container")
	}
	// The app may have put a link there.
	folder, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer folder.Close()
	if st, err := folder.Stat(db); err != nil {
		return nil, err
	} else if !st.Mode().IsRegular() {
		return nil, errors.New("expected a database file")
	}
	uri := (&url.URL{Scheme: "file", Path: filepath.Join(dir, filepath.FromSlash(db)), RawQuery: "mode=ro"}).String()
	return adapters.QuerySQLite(ctx, uri, sql)
}

func (s *Simulator) DrainOSEvents(ctx context.Context, epoch, since uint64) ([]p.ObservedEvent, uint64, error) {
	reports := s.recentCrashes(ctx)
	if len(reports) == 0 && s.UDID != "" && s.AppID != "" && ctx.Err() == nil {
		var ok bool
		reports, ok = s.scanCrashLogs(ctx)
		if ok {
			s.storeLogReports(reports)
		}
	}
	events, cursor := s.crashEvents(reports, epoch, since)
	return events, cursor, nil
}

// crashEvents deduplicates reports and advances the cursor. The executor
// retains event history; only fingerprints for the overlapping report and log
// windows are kept, including across epoch changes.
func (s *Simulator) crashEvents(reports []crashReport, epoch, since uint64) ([]p.ObservedEvent, uint64) {
	s.crashMu.Lock()
	defer s.crashMu.Unlock()
	now := time.Now()
	for key, expires := range s.seenCrashes {
		if now.After(expires) {
			delete(s.seenCrashes, key)
		}
	}
	s.crashSeq = max(s.crashSeq, since)
	var events []p.ObservedEvent
	for _, report := range reports {
		if _, seen := s.seenCrashes[report.key]; seen {
			continue
		}
		if s.seenCrashes == nil {
			s.seenCrashes = make(map[[32]byte]time.Time)
		}
		s.seenCrashes[report.key] = now.Add(crashWindow)
		s.crashSeq++
		events = append(events, p.ObservedEvent{
			Seq: s.crashSeq, Epoch: epoch, Timestamp: report.at,
			Category: "crash", Severity: "error", Attribution: p.AttrDirect,
			Summary: report.summary,
		})
	}
	return events, s.crashSeq
}

func (s *Simulator) storeLogReports(reports []crashReport) {
	s.logMu.Lock()
	s.logReports = reports
	s.logScanned = time.Now()
	s.logMu.Unlock()
}

// cachedCrashLogs returns the last scan and starts one refresh in the
// background when it is stale, so polling never blocks on the guest log.
func (s *Simulator) cachedCrashLogs() []crashReport {
	s.logMu.Lock()
	reports := slices.Clone(s.logReports)
	start := !s.logScanning && (s.logScanned.IsZero() || time.Since(s.logScanned) >= simLogRefresh)
	if start {
		s.logScanning = true
	}
	s.logMu.Unlock()
	if start {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			found, ok := s.scanCrashLogs(ctx)
			cancel()
			s.logMu.Lock()
			if ok {
				s.logReports = found
				s.logScanned = time.Now()
			}
			s.logScanning = false
			s.logMu.Unlock()
		}()
	}
	return reports
}
