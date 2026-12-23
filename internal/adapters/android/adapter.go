// Package android targets only local Android emulator transports.
package android

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

var ErrNonEmulatorSerialRefused = errors.New("refusing non-emulator Android serial")
var packageName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*(\.[A-Za-z][A-Za-z0-9_]*)+$`)
var activityClass = regexp.MustCompile(`^\.?[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)*$`)
var dbName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

func ValidateEmulatorSerial(serial string) error {
	if !strings.HasPrefix(serial, "emulator-") || len(serial) == len("emulator-") {
		return ErrNonEmulatorSerialRefused
	}
	for _, digit := range serial[len("emulator-"):] {
		if digit < '0' || digit > '9' {
			return ErrNonEmulatorSerialRefused
		}
	}
	return nil
}

type Runner func(context.Context, string, ...string) ([]byte, error)
type Adapter struct {
	// gesture pairs a share viewer's press and release.
	gesture                    adapters.Gesture
	Serial, Package, SessionID string
	Run                        Runner
	sessionMu                  sync.Mutex
	frames                     atomic.Uint64
	fast                       fastUI
	deployMu                   sync.Mutex
	installed                  hotdeploy.ArtifactCache
	AutoInject                 bool
	bridgeMu                   sync.Mutex
	bridgePort                 string
	grpcPort                   atomic.Int64
}

var _ adapters.DeviceAdapter = (*Adapter)(nil)

func NewAdapter(serial, pkg string) (*Adapter, error) {
	if err := ValidateEmulatorSerial(serial); err != nil {
		return nil, err
	}
	return &Adapter{Serial: serial, Package: pkg, fast: fastUI{jar: os.Getenv("CLIVM_ANDROID_FASTUI_JAR")}}, nil
}

// LookupSDKTool respects PATH overrides before trying installed SDKs.
func LookupSDKTool(dir, name string) (string, error) {
	path, _, err := LookupSDKToolRoot(dir, name)
	return path, err
}

// LookupSDKToolRoot is LookupSDKTool that also returns the SDK root the
// tool was found in, or "" for a tool from PATH.
func LookupSDKToolRoot(dir, name string) (path, root string, err error) {
	path, err = exec.LookPath(name)
	if err == nil {
		return path, "", nil
	}
	roots := []string{os.Getenv("ANDROID_SDK_ROOT"), os.Getenv("ANDROID_HOME")}
	if home, err := os.UserHomeDir(); err == nil {
		roots = append(roots, filepath.Join(home, "Library", "Android", "sdk"))
	}
	for _, root := range roots {
		if root != "" {
			if path, err := exec.LookPath(filepath.Join(root, dir, name)); err == nil {
				return path, root, nil
			}
		}
	}
	return "", "", err
}

// This is the sole process boundary for every ADB operation, including probes.
func (a *Adapter) adb(ctx context.Context, args ...string) ([]byte, error) {
	serial := a.Serial
	if err := ValidateEmulatorSerial(serial); err != nil {
		return nil, err
	}
	argv := append([]string{"-s", serial}, args...)
	if a.Run != nil {
		return a.Run(ctx, "adb", argv...)
	}
	bin, err := LookupSDKTool("platform-tools", "adb")
	if err != nil {
		return nil, err
	}
	out, err := exec.CommandContext(ctx, bin, argv...).Output()
	return out, adbError(args, err)
}

// maxADBStderr bounds the adb diagnostics carried in one error.
const maxADBStderr = 1024

// adbError adds what adb printed on stderr, such as "device offline" or
// "device 'emulator-5554' not found", to its bare exit status. The
// *exec.ExitError stays wrapped.
func adbError(args []string, err error) error {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return err
	}
	msg := strings.TrimSpace(string(exit.Stderr))
	if len(msg) > maxADBStderr {
		msg = "..." + strings.ToValidUTF8(msg[len(msg)-maxADBStderr:], "")
	}
	cmd := "adb"
	if len(args) > 0 {
		cmd += " " + args[0]
	}
	if msg == "" {
		return fmt.Errorf("%s: %w", cmd, err)
	}
	return fmt.Errorf("%s: %w: %s", cmd, err, msg)
}

func (*Adapter) Name() string { return "android-avd" }

func (*Adapter) Capabilities(context.Context) map[string]p.CapabilityDescriptor {
	return map[string]p.CapabilityDescriptor{
		"capture.screenshot": {Status: p.CapAvailable, Source: "screencap"},
		"ui.tree":            {Status: p.CapAvailable, Source: "uiautomator"},
		"ui.interact":        {Status: p.CapPartial, Source: "input"},
		"state.sql":          {Status: p.CapConditional, Requires: []string{"debuggable", "sqlite3"}},
	}
}

func (a *Adapter) DeployApp(ctx context.Context, path string, mode p.DeployMode) (adapters.DeployReport, error) {
	start := time.Now()
	report := adapters.DeployReport{AppID: a.Package}
	if !packageName.MatchString(a.Package) {
		return report, errors.New("invalid package name")
	}
	if err := ValidateEmulatorSerial(a.Serial); err != nil {
		return report, err
	}
	switch mode {
	case p.DeployUpgrade, "", p.DeployClean, p.DeployReinstall, p.DeployHot:
	default:
		return report, errors.ErrUnsupported
	}
	a.deployMu.Lock()
	defer a.deployMu.Unlock()
	abs, err := filepath.Abs(path)
	if err != nil {
		return report, err
	}
	if st, err := os.Stat(abs); err != nil {
		return report, err
	} else if !st.Mode().IsRegular() {
		return report, errors.New("expected APK file")
	}
	report.BuildID, _, err = hotdeploy.ComputeArtifactHash(abs)
	if err != nil {
		return report, err
	}
	if mode == p.DeployHot && a.installed.ShouldSkipInstall(a.Serial, a.Package, report.BuildID).Unchanged {
		if err := a.StopApp(ctx, a.Package); err != nil {
			return report, err
		}
	} else {
		// A failed replacement (especially after uninstall) invalidates the cache.
		a.installed.Invalidate(a.Serial, a.Package)
		switch mode {
		case p.DeployClean, p.DeployReinstall:
			if _, err = a.adb(ctx, "uninstall", a.Package); err == nil {
				_, err = a.adb(ctx, "install", abs)
			}
		case p.DeployHot:
			_, err = a.adb(ctx, "install", "-r", "--fastdeploy", abs)
			if err != nil && ctx.Err() == nil {
				_, err = a.adb(ctx, "install", "-r", abs)
			}
		default:
			_, err = a.adb(ctx, "install", "-r", abs)
		}
		if err != nil {
			return report, err
		}
		a.installed.RecordInstalled(a.Serial, a.Package, report.BuildID)
		report.Replaced = true
	}
	report.PID, err = a.LaunchApp(ctx, a.Package)
	report.DurationMS = time.Since(start).Milliseconds()
	return report, err
}

// ForwardAppBridge connects an opted-in debug app to a per-emulator
// loopback port. The provider owns this forward until teardown.
func (a *Adapter) ForwardAppBridge(ctx context.Context) (string, error) {
	a.bridgeMu.Lock()
	defer a.bridgeMu.Unlock()
	if !a.AutoInject || !packageName.MatchString(a.Package) {
		return "", errors.New("debug bridge requires an opted-in package")
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if _, err := a.adb(ctx, "wait-for-device"); err != nil {
		return "", err
	}
	out, err := a.adb(ctx, "forward", "tcp:0", "tcp:"+strconv.Itoa(inject.DefaultBridgePort))
	if err != nil {
		return "", err
	}
	port, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 16)
	if err != nil || port == 0 {
		return "", errors.New("invalid bridge forward port")
	}
	a.bridgePort = strconv.FormatUint(port, 10)
	return "http://127.0.0.1:" + a.bridgePort, nil
}

func (a *Adapter) CloseAppBridge(ctx context.Context) error {
	a.bridgeMu.Lock()
	defer a.bridgeMu.Unlock()
	if a.bridgePort == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_, err := a.adb(ctx, "forward", "--remove", "tcp:"+a.bridgePort)
	a.bridgePort = ""
	return err
}

func (a *Adapter) launcherComponent(ctx context.Context, pkg string) string {
	out, err := a.adb(ctx, "shell", "cmd", "package", "resolve-activity", "--brief", "-c", "android.intent.category.LAUNCHER", pkg)
	if err != nil {
		return ""
	}
	var component string
	for line := range strings.Lines(string(out)) {
		if strings.Contains(line, "/") {
			component = strings.TrimSpace(line)
		}
	}
	owner, class, _ := strings.Cut(component, "/")
	if owner != pkg || !activityClass.MatchString(class) {
		return ""
	}
	return component
}

func (a *Adapter) LaunchApp(ctx context.Context, pkg string) (int, error) {
	if !packageName.MatchString(pkg) {
		return 0, errors.New("invalid package")
	}
	args := []string{"shell", "am", "start", "-W"}
	if component := a.launcherComponent(ctx, pkg); component != "" {
		args = append(args, "-n", component)
	} else {
		args = append(args, "-a", "android.intent.action.MAIN", "-c", "android.intent.category.LAUNCHER", "-p", pkg)
	}
	if a.AutoInject && pkg == a.Package {
		cfg := inject.AndroidInjectConfig{Package: pkg}
		args = append(args, cfg.AmStartExtras()...)
	}
	out, err := a.adb(ctx, args...)
	if err != nil {
		return 0, err
	}
	// am can report a failed start on stdout with a zero exit status.
	for line := range strings.Lines(string(out)) {
		if msg := strings.TrimSpace(line); strings.HasPrefix(msg, "Error:") {
			return 0, fmt.Errorf("am start: %s", msg)
		}
	}

	// On a cold launch pidof can lag behind am start -W.
	pid, err := a.pid(ctx, pkg)
	for attempt := 1; err != nil && attempt < 10; attempt++ {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		pid, err = a.pid(ctx, pkg)
	}
	return pid, err
}

func (a *Adapter) pid(ctx context.Context, pkg string) (int, error) {
	if !packageName.MatchString(pkg) {
		return 0, errors.New("invalid package")
	}
	data, err := a.adb(ctx, "shell", "pidof", "-s", pkg)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(data)))
}

func (a *Adapter) StopApp(ctx context.Context, pkg string) error {
	if !packageName.MatchString(pkg) {
		return errors.New("invalid package")
	}
	_, err := a.adb(ctx, "shell", "am", "force-stop", pkg)
	return err
}

func (a *Adapter) ClearApp(ctx context.Context) error {
	if !packageName.MatchString(a.Package) {
		return errors.New("invalid package")
	}
	_, err := a.adb(ctx, "shell", "pm", "clear", a.Package)
	return err
}

func (a *Adapter) ProcessGroup(ctx context.Context, pkg string) (*p.ProcessGroupStatus, error) {
	pid, err := a.pid(ctx, pkg)
	if err != nil {
		return nil, err
	}
	return &p.ProcessGroupStatus{AppID: pkg, Members: []p.ProcessMember{{Role: "main", Name: pkg, PID: pid, Running: true}}}, nil
}

func (a *Adapter) StateRoots(ctx context.Context, pkg string) ([]adapters.StateRootInfo, error) {
	if !packageName.MatchString(pkg) {
		return nil, errors.New("invalid package")
	}
	data, err := a.adb(ctx, "shell", "run-as", pkg, "pwd")
	if err != nil {
		return nil, err
	}
	return []adapters.StateRootInfo{{Alias: "@sandbox", RealPath: strings.TrimSpace(string(data)), Status: p.CapAvailable, Access: "ro"}}, nil
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }

// QuerySQLiteReadOnly uses SQLite online backup inside the debug sandbox.
// Only the completed snapshot crosses the transport. SQL never enters a shell.
func (a *Adapter) QuerySQLiteReadOnly(ctx context.Context, root, db, sql string) ([]map[string]any, error) {
	if err := ValidateEmulatorSerial(a.Serial); err != nil {
		return nil, err
	}
	name := strings.TrimPrefix(db, "databases/")
	sql = strings.TrimSuffix(strings.TrimSpace(sql), ";")
	if root != "@sandbox" || !packageName.MatchString(a.Package) || !dbName.MatchString(name) || !strings.HasPrefix(strings.ToLower(sql), "select ") || strings.Contains(sql, ";") {
		return nil, errors.New("expected @sandbox database and one SELECT")
	}
	tmp := "cache/clivm-" + rand.Text() + ".db"
	script := fmt.Sprintf("set -e; umask 077; trap 'rm %s' EXIT; sqlite3 -readonly databases/%s '.backup %s'; cat %s", tmp, name, tmp, tmp)
	// exec-out already quotes each argument for the remote shell.
	data, err := a.adb(ctx, "exec-out", "run-as", a.Package, "sh", "-c", script)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(data, []byte("SQLite format 3\x00")) {
		return nil, errors.New("SQLite backup unavailable, check run-as and guest sqlite3")
	}
	dir, err := os.MkdirTemp("", "clivm-backup-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "snapshot.db")
	if err := os.WriteFile(path, data, 0600); err != nil {
		return nil, err
	}
	uri := (&url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "immutable=1"}).String()
	raw, err := exec.CommandContext(ctx, "sqlite3", "-init", os.DevNull, "-safe", "-readonly", "-json", uri, sql).Output()
	if err != nil {
		return nil, err
	}
	var rows []map[string]any
	if len(raw) > 0 {
		err = json.Unmarshal(raw, &rows)
	}
	return rows, err
}

func (a *Adapter) BindSession(sessionID string) {
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	a.SessionID = sessionID
}

func (a *Adapter) CaptureFrame(ctx context.Context, epoch uint64) (*p.FramePacket, error) {
	a.sessionMu.Lock()
	sessionID := a.SessionID
	a.sessionMu.Unlock()
	data, err := a.adb(ctx, "exec-out", "screencap", "-p")
	if err != nil {
		return nil, err
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	return &p.FramePacket{SessionID: sessionID, Epoch: epoch, FrameID: a.frames.Add(1), Data: data, Format: "png", Width: cfg.Width, Height: cfg.Height, Scale: 1, Captured: time.Now()}, nil
}

func (a *Adapter) DrainOSEvents(ctx context.Context, epoch, since uint64) ([]p.ObservedEvent, uint64, error) {
	return nil, since, errors.ErrUnsupported
}

func (a *Adapter) BootStatus(ctx context.Context) (bool, error) {
	data, err := a.adb(ctx, "shell", "getprop", "sys.boot_completed")
	return strings.TrimSpace(string(data)) == "1", err
}

func (a *Adapter) PackageReady(ctx context.Context) (bool, error) {
	data, err := a.adb(ctx, "shell", "pm", "path", "android")
	return strings.HasPrefix(strings.TrimSpace(string(data)), "package:/"), err
}

// BootID identifies the running kernel. It is new after every boot and stays
// the same in a guest that goes on from its saved memory.
func (a *Adapter) BootID(ctx context.Context) (string, error) {
	data, err := a.adb(ctx, "shell", "cat", "/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(data))
	if len(id) != 36 {
		return "", fmt.Errorf("unexpected boot ID %q", id)
	}
	return id, nil
}

func (a *Adapter) Shutdown(ctx context.Context) error {
	_, err := a.adb(ctx, "emu", "kill")
	return err
}

// ClockSkew returns the guest clock's offset from the host in milliseconds,
// outside the uncertainty of the adb round trip.
func (a *Adapter) ClockSkew(ctx context.Context) (int64, error) {
	skew, _, _, err := adapters.MeasureClockSkew(ctx, func(ctx context.Context, format string) ([]byte, error) {
		return a.adb(ctx, "shell", "date", format)
	})
	return skew, err
}

// SetClock sets the guest's clock to the host's. The shell user may do that
// since Android 9.
func (a *Adapter) SetClock(ctx context.Context) error {
	_, err := a.adb(ctx, "shell", "cmd", "alarm", "set-time", strconv.FormatInt(time.Now().UnixMilli(), 10))
	return err
}

func (a *Adapter) Power(ctx context.Context, run bool) error {
	cmd := "stop"
	if run {
		cmd = "start"
	}
	_, err := a.adb(ctx, "emu", "avd", cmd)
	return err
}

// SaveWarmSnapshot uses the emulator console through the same scoped transport.
func (a *Adapter) SaveWarmSnapshot(ctx context.Context, name string) error {
	if !dbName.MatchString(name) {
		return errors.New("invalid snapshot name")
	}
	out, err := a.adb(ctx, "emu", "avd", "snapshot", "save", name)
	if err != nil {
		return err
	}
	if strings.HasPrefix(strings.TrimSpace(string(out)), "KO") {
		return fmt.Errorf("snapshot save failed: %s", out)
	}
	return nil
}
