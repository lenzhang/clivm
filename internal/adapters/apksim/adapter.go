package apksim

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"image/png"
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
	"clivm/internal/adapters/android"
	"clivm/internal/hotdeploy"
	p "clivm/internal/protocol"
	"clivm/internal/storage"
)

// App is the process of one session.
type App interface {
	// Launch ends a process that still runs and returns when the new one
	// has drawn its first frame.
	Launch(ctx context.Context, apk string) error
	Stop(ctx context.Context) error
	// Clear stops the app and removes its data.
	Clear(ctx context.Context) error
	Command(ctx context.Context, command string) (string, error)
	State() State
	// Dir is the session's own folder, which is also where the process runs.
	Dir() string
}

// State describes the latest process.
type State struct {
	Launches int // 0 before the first one
	PID      int
	Package  string
	DataDir  string
	Running  bool
	Code     int
	Reason   string // how it ended
	Crashed  bool   // it ended although nobody asked it to
}

type Adapter struct {
	App     App
	Package string

	gesture  adapters.Gesture
	frames   atomic.Uint64
	mu       sync.Mutex
	session  string
	apk      string
	reported int // the launch whose crash was reported
	seq      uint64
}

var _ adapters.DeviceAdapter = (*Adapter)(nil)

func (*Adapter) Name() string { return "apksim" }

func (*Adapter) Capabilities(context.Context) map[string]p.CapabilityDescriptor {
	missing := func(reason string) p.CapabilityDescriptor {
		return p.CapabilityDescriptor{Status: p.CapUnsupported, Reason: reason + " Use the Android emulator (--provider android-avd)"}
	}
	return map[string]p.CapabilityDescriptor{
		"capture.screenshot":  {Status: p.CapAvailable, Source: "apksim"},
		"ui.tree":             {Status: p.CapAvailable, Source: "apksim accessibility nodes"},
		"ui.interact":         {Status: p.CapPartial, Source: "apksim"},
		"state.sql":           {Status: p.CapAvailable, Source: "sqlite3 on this computer"},
		"android.webview":     missing("WebView pages stay blank."),
		"android.processes":   missing("All processes of the app run as one."),
		"android.gms":         missing("There are no Google Play services."),
		"android.version":     {Status: p.CapPartial, Reason: "The framework is Android 17's, whatever the app targets"},
		"android.permissions": missing("There is no system that kills, restricts or restarts the app."),
	}
}

var extensions = []string{".apk", ".apks", ".xapk", ".apkm"}

func (a *Adapter) DeployApp(ctx context.Context, path string, mode p.DeployMode) (adapters.DeployReport, error) {
	start := time.Now()
	report := adapters.DeployReport{AppID: a.Package}
	switch mode {
	case p.DeployUpgrade, "", p.DeployClean, p.DeployReinstall, p.DeployHot:
	default:
		return report, errors.ErrUnsupported
	}
	ext := strings.ToLower(filepath.Ext(path))
	if st, err := os.Stat(path); err != nil {
		return report, err
	} else if !st.Mode().IsRegular() || !slices.Contains(extensions, ext) {
		return report, errors.New("expected an APK file")
	}
	var err error
	if report.BuildID, _, err = hotdeploy.ComputeArtifactHash(path); err != nil {
		return report, err
	}
	// The process reads from its APK while it runs, and the next build may
	// overwrite that file.
	apk := filepath.Join(a.App.Dir(), "app-"+report.BuildID[:min(16, len(report.BuildID))]+ext)
	if _, err = os.Stat(apk); errors.Is(err, os.ErrNotExist) {
		_, err = storage.NewDriver().CloneFile(ctx, path, apk)
	}
	if err != nil {
		return report, err
	}
	if mode == p.DeployClean || mode == p.DeployReinstall {
		err = a.App.Clear(ctx)
	} else {
		err = a.App.Stop(ctx)
	}
	if err != nil {
		return report, err
	}
	a.mu.Lock()
	previous := a.apk
	a.apk = apk
	a.mu.Unlock()
	if previous != "" && previous != apk {
		os.Remove(previous)
	}
	report.Replaced = previous != apk
	report.PID, err = a.launch(ctx, apk)
	report.DurationMS = time.Since(start).Milliseconds()
	return report, err
}

func (a *Adapter) launch(ctx context.Context, apk string) (int, error) {
	if err := a.App.Launch(ctx, apk); err != nil {
		return 0, err
	}
	s := a.App.State()
	if a.Package != "" && s.Package != "" && a.Package != s.Package {
		return 0, errors.Join(fmt.Errorf("the APK holds %s, not %s", s.Package, a.Package), a.App.Stop(ctx))
	}
	return s.PID, nil
}

// LaunchApp starts the deployed APK, or leaves it alone if it runs.
func (a *Adapter) LaunchApp(ctx context.Context, appID string) (int, error) {
	if s := a.App.State(); s.Running {
		return s.PID, nil
	}
	a.mu.Lock()
	apk := a.apk
	a.mu.Unlock()
	if apk == "" {
		return 0, errors.New("no app is installed: apksim runs one APK per session, so pass --artifact APK or run clivm deploy")
	}
	return a.launch(ctx, apk)
}

func (a *Adapter) StopApp(ctx context.Context, _ string) error { return a.App.Stop(ctx) }

func (a *Adapter) ProcessGroup(_ context.Context, appID string) (*p.ProcessGroupStatus, error) {
	s := a.App.State()
	if s.Launches == 0 {
		return nil, errors.New("no app has been started")
	}
	m := p.ProcessMember{Role: "main", Name: appID, PID: s.PID, Running: s.Running}
	if !s.Running {
		m.ExitCode, m.ExitClass = s.Code, p.ExitNormal
		if s.Crashed {
			m.ExitClass = exitClass(s.Code)
		}
	}
	return &p.ProcessGroupStatus{AppID: appID, Members: []p.ProcessMember{m}}, nil
}

// exitClass reads the statuses listed in apksim's docs/exit-statuses.md.
func exitClass(code int) p.ExitClassification {
	switch code {
	case 0:
		return p.ExitNormal
	case 11:
		return p.ExitANR
	case 1, 10, 134:
		return p.ExitCrash
	}
	return p.ExitUnknown
}

func (a *Adapter) DrainOSEvents(_ context.Context, epoch, since uint64) ([]p.ObservedEvent, uint64, error) {
	s := a.App.State()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seq = max(a.seq, since)
	if !s.Crashed || s.Launches == a.reported {
		return nil, a.seq, nil
	}
	a.reported = s.Launches
	a.seq++
	return []p.ObservedEvent{{
		Seq: a.seq, Epoch: epoch, Timestamp: time.Now(), Category: "crash", Severity: "error",
		Attribution: p.AttrDirect, Summary: fmt.Sprintf("the app ended with status %d: %s", s.Code, s.Reason),
	}}, a.seq, nil
}

func (a *Adapter) InspectUI(ctx context.Context, epoch uint64, q p.UIQuery) (*p.UISnapshot, error) {
	reply, err := a.App.Command(ctx, "nodes tree")
	if err != nil {
		return nil, err
	}
	data, err := hierarchy(reply, a.App.State().Package)
	if err != nil {
		return nil, err
	}
	return android.ParseUI(data, epoch, q)
}

// hierarchy writes apksim's accessibility nodes as uiautomator would, so that
// refs, roles and filters are those of an Android emulator. Each record has
// its depth, class, resource ID, flags, bounds, text, description and hint.
func hierarchy(reply, pkg string) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("<hierarchy>")
	open := 0
	for record := range strings.SplitSeq(reply, "\x1e") {
		if strings.TrimSpace(record) == "" {
			continue
		}
		f := strings.Split(record, "\t")
		if len(f) < 7 {
			return nil, fmt.Errorf("unexpected apksim node %.80q", record)
		}
		depth, err := strconv.Atoi(f[0])
		if err != nil || depth < 0 || depth > open {
			return nil, fmt.Errorf("unexpected depth of apksim node %.80q", record)
		}
		for ; open > depth; open-- {
			b.WriteString("</node>")
		}
		text, desc := f[5], f[6]
		if strings.Contains(f[3], "p") {
			text = "" // a password
		}
		if desc == "" && len(f) > 7 {
			desc = f[7]
		}
		var left, top, right, bottom int
		if _, err := fmt.Sscanf(f[4], "%d,%d,%d,%d", &left, &top, &right, &bottom); err != nil {
			return nil, fmt.Errorf("unexpected bounds of apksim node %.80q", record)
		}
		b.WriteString("<node")
		for _, attr := range [][2]string{
			{"class", f[1]}, {"resource-id", f[2]}, {"package", pkg}, {"text", text}, {"content-desc", desc},
			{"bounds", fmt.Sprintf("[%d,%d][%d,%d]", left, top, right, bottom)},
		} {
			b.WriteString(" " + attr[0] + `="`)
			xml.EscapeText(&b, []byte(attr[1]))
			b.WriteString(`"`)
		}
		for flag, name := range map[string]string{"c": "clickable", "l": "long-clickable", "k": "checkable", "K": "checked", "s": "scrollable", "v": "visible-to-user"} {
			fmt.Fprintf(&b, ` %s="%t"`, name, strings.Contains(f[3], flag))
		}
		fmt.Fprintf(&b, ` enabled="%t">`, !strings.Contains(f[3], "d"))
		open++
	}
	for ; open > 0; open-- {
		b.WriteString("</node>")
	}
	b.WriteString("</hierarchy>")
	return b.Bytes(), nil
}

var keyName = regexp.MustCompile(`^[A-Z0-9_]+$`)

func (a *Adapter) PerformAction(ctx context.Context, epoch uint64, r p.ActionRequest) (p.ExecutionReport, error) {
	start := time.Now()
	report := p.ExecutionReport{Status: p.ExecFailed, InputMethod: p.InputPhysical}
	if r.Epoch != 0 && r.Epoch != epoch {
		report.Status = p.ExecStaleRef
		return report, nil
	}
	from := r.From
	if android.HasTarget(r.Target) {
		s, err := a.InspectUI(ctx, epoch, p.UIQuery{})
		if err != nil {
			return report, err
		}
		center, status := android.Locate(s, r.Target)
		if center == nil {
			report.Status = status
			return report, nil
		}
		if from == nil || r.Kind != p.ActionSwipe && r.Kind != p.ActionScroll {
			from = center
		}
	}
	var err error
	send := func(format string, args ...any) {
		if err == nil {
			_, err = a.App.Command(ctx, fmt.Sprintf(format, args...))
		}
	}
	switch {
	case r.Kind == p.ActionTap && from != nil:
		send("tap %d %d", from.X, from.Y)
	case r.Kind == p.ActionType:
		if from != nil {
			send("tap %d %d", from.X, from.Y)
			select {
			case <-time.After(120 * time.Millisecond):
			case <-ctx.Done():
				err = errors.Join(err, ctx.Err())
			}
		}
		send("type %s", r.Text)
	case (r.Kind == p.ActionSwipe || r.Kind == p.ActionScroll) && from != nil && r.To != nil:
		send("swipe %d %d %d %d 350", from.X, from.Y, r.To.X, r.To.Y)
	case r.Kind == p.ActionKey:
		switch key := strings.TrimPrefix(strings.ToUpper(r.Key), "KEYCODE_"); {
		case key == "BACK" || key == "ESCAPE" || key == "4":
			send("back")
		case key == "DELETE" || key == "BACKSPACE":
			send("key DEL")
		case keyName.MatchString(key):
			send("key %s", key)
		default:
			return report, fmt.Errorf("invalid key %q", r.Key)
		}
	default:
		return report, errors.ErrUnsupported
	}
	report.DurationMS = time.Since(start).Milliseconds()
	if err != nil {
		report.Error = err.Error()
		return report, err
	}
	report.Status = p.ExecApplied
	return report, nil
}

func (a *Adapter) InjectRemoteInput(ctx context.Context, ev p.RemoteInputEvent) error {
	r, err := android.RemoteAction(&a.gesture, ev)
	if err != nil || r == nil {
		return err
	}
	_, err = a.PerformAction(ctx, 0, *r)
	return err
}

func (a *Adapter) BindSession(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.session = id
}

// blank is the screen while no app runs, as there is no system to show one.
var blank = sync.OnceValue(func() []byte {
	var b bytes.Buffer
	png.Encode(&b, image.NewGray(image.Rect(0, 0, 822, 1782)))
	return b.Bytes()
})

func (a *Adapter) CaptureFrame(ctx context.Context, epoch uint64) (*p.FramePacket, error) {
	id := a.frames.Add(1)
	data := blank()
	if a.App.State().Running {
		// The name is relative to the folder that the process runs in, whose
		// path may have spaces.
		name := "shot-" + strconv.FormatUint(id, 10) + ".png"
		path := filepath.Join(a.App.Dir(), name)
		defer os.Remove(path)
		if _, err := a.App.Command(ctx, "shot "+name); err != nil {
			return nil, err
		}
		var err error
		if data, err = os.ReadFile(path); err != nil {
			return nil, err
		}
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return &p.FramePacket{SessionID: a.session, Epoch: epoch, FrameID: id, Data: data, Format: "png", Width: cfg.Width, Height: cfg.Height, Scale: 1, Captured: time.Now()}, nil
}

func (a *Adapter) StateRoots(context.Context, string) ([]adapters.StateRootInfo, error) {
	dir := a.App.State().DataDir
	if dir == "" {
		return nil, errors.New("no app has been started")
	}
	return []adapters.StateRootInfo{{Alias: "@sandbox", RealPath: dir, Status: p.CapAvailable, Access: "ro"}}, nil
}

// QuerySQLiteReadOnly reads the live database, as SQLite's locks also hold
// between processes.
func (a *Adapter) QuerySQLiteReadOnly(ctx context.Context, root, db, sql string) ([]map[string]any, error) {
	sql = strings.TrimSuffix(strings.TrimSpace(sql), ";")
	if root != "@sandbox" || !strings.HasPrefix(strings.ToLower(sql), "select ") || strings.Contains(sql, ";") {
		return nil, errors.New("expected @sandbox database and one SELECT")
	}
	dir := a.App.State().DataDir
	if dir == "" {
		return nil, errors.New("no app has been started")
	}
	if !strings.Contains(db, "/") {
		db = "databases/" + db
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
	out, err := exec.CommandContext(ctx, "sqlite3", "-init", os.DevNull, "-safe", "-readonly", "-json", uri, sql).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			err = fmt.Errorf("sqlite3: %.300s", bytes.TrimSpace(exit.Stderr))
		}
		return nil, err
	}
	var rows []map[string]any
	if len(out) > 0 {
		err = json.Unmarshal(out, &rows)
	}
	return rows, err
}
