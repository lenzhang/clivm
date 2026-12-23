package apple

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
)

// Phone is a virtual iPhone of vphone-cli: the real iOS with an app built for
// iPhones. Everything goes through the daemon that vphone puts in the guest.
type Phone struct {
	Socket    PhoneSocket
	SessionID string

	gesture adapters.Gesture
	frames  atomic.Uint64

	mu     sync.Mutex
	app    string // bundle ID of the session's app
	screen phoneScreen
	held   phoneScreen // when the finger of a live touch went down
	hands  bool        // the guest has its touchscreen
	pid    int
	last   struct {
		nodes []*wdaNode
		rev   uint64
		at    time.Time
	}
	programs map[string]string // names of the apps' processes
	since    time.Time         // when this phone was first ready
	crashes  crashHistory
	read     map[string]phoneCrash // the reports read before, by path
}

// phoneScreen is the size in points as the app shows now, the pixels per
// point, and how far the app has turned from upright, in degrees.
type phoneScreen struct {
	Width, Height, Scale float64
	Orientation          int
}

func (s phoneScreen) turn(degrees int) phoneScreen {
	if (s.Orientation-degrees)%180 != 0 {
		s.Width, s.Height = s.Height, s.Width
	}
	s.Orientation = degrees
	return s
}

// touch returns a position as parts of the touchscreen, which does not turn
// with the app.
func (s phoneScreen) touch(x, y float64) (float64, float64) {
	x, y = min(max(x/s.Width, 0), 1), min(max(y/s.Height, 0), 1)
	switch s.Orientation {
	case 90:
		return y, 1 - x
	case 180:
		return 1 - x, 1 - y
	case 270:
		return 1 - y, x
	}
	return x, y
}

var (
	_ adapters.DeviceAdapter = (*Phone)(nil)
	_ adapters.OSEventPacer  = (*Phone)(nil)
)

// NewPhone returns the phone at the socket. A session that names no app gets
// the first one it deploys.
func NewPhone(socket PhoneSocket, app string) *Phone { return &Phone{Socket: socket, app: app} }

func (*Phone) Name() string { return "vphone" }

// App returns the bundle ID of the session's app, or "".
func (a *Phone) App() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.app
}

func (*Phone) Capabilities(context.Context) map[string]p.CapabilityDescriptor {
	missing := func(reason string) p.CapabilityDescriptor {
		return p.CapabilityDescriptor{Status: p.CapUnsupported, Reason: reason}
	}
	return map[string]p.CapabilityDescriptor{
		"capture.screenshot": {Status: p.CapAvailable, Source: "vphone"},
		"ui.tree":            {Status: p.CapAvailable, Source: "iOS accessibility"},
		"ui.interact":        {Status: p.CapAvailable, Source: "vphone"},
		"state.roots":        {Status: p.CapAvailable, Source: "vphone"},
		"state.sql":          {Status: p.CapAvailable, Source: "a copy of the database, read by sqlite3 on this computer"},
		"ios.signing":        missing("vphone signs the app again, so a wrong signature, profile or entitlement goes unnoticed. Check those on an iPhone"),
		"ios.services":       missing("There is no App Store, Apple Pay, push from Apple's servers or iCloud, and many background services are off"),
		"ios.hardware":       missing("There is no real camera, Face ID, NFC or mobile radio, and speed says nothing about an iPhone's"),
	}
}

// Ready waits until the home screen shows, which is a few seconds after the
// guest's daemon answers.
func (a *Phone) Ready(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	var last error
	for {
		err := a.Socket.Call(ctx, "screen.unlock", map[string]any{"timeout_ms": 20000}, nil)
		if err == nil {
			_, err = a.size(ctx)
		}
		if err == nil {
			a.mu.Lock()
			if a.since.IsZero() {
				a.since = time.Now()
			}
			a.hands = false // the guest may have started again
			a.mu.Unlock()
			return nil
		}
		if ctx.Err() == nil {
			last = err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the virtual iPhone shows no home screen: %w", cmp.Or(last, ctx.Err()))
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// treeWait is how long to go on asking a guest that has no UI tree.
var treeWait = 10 * time.Second

// touchscreenWait is how long after the home screen the touchscreen may take.
var touchscreenWait = 30 * time.Second

// input makes a call that touches the screen or types. The guest connects its
// touchscreen a few seconds after it shows the home screen. Until then it
// takes such calls, but nothing arrives.
func (a *Phone) input(ctx context.Context, method string, params map[string]any) error {
	a.mu.Lock()
	ready := a.hands
	a.mu.Unlock()
	for start := time.Now(); !ready; {
		var devices struct {
			Available bool
			Services  []struct{ PrimaryUsagePage, PrimaryUsage int }
		}
		if err := a.Socket.Call(ctx, "device.input_devices", nil, &devices); err != nil {
			return err
		}
		ready = !devices.Available // this guest cannot tell
		for _, d := range devices.Services {
			ready = ready || d.PrimaryUsagePage == 13 && d.PrimaryUsage == 4
		}
		if ready {
			break
		}
		if time.Since(start) > touchscreenWait {
			return errors.New("the virtual iPhone has no touchscreen yet, so nothing was sent")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	a.mu.Lock()
	a.hands = true
	a.mu.Unlock()
	if method == "" {
		return a.Socket.Send(ctx, params, nil)
	}
	return a.Socket.Call(ctx, method, params, nil)
}

// ClockSkew returns the guest's clock minus this computer's, in milliseconds.
func (a *Phone) ClockSkew(ctx context.Context) (int64, error) {
	var clock struct{ Time float64 }
	before := time.Now()
	if err := a.Socket.Call(ctx, "time.clock", nil, &clock); err != nil {
		return 0, err
	}
	host := before.Add(time.Since(before) / 2)
	return int64(clock.Time*1000) - host.UnixMilli(), nil
}

// size returns the screen. What never changes it asks once.
func (a *Phone) size(ctx context.Context) (phoneScreen, error) {
	a.mu.Lock()
	s := a.screen
	a.mu.Unlock()
	if s.Scale > 0 {
		var now struct{ Degrees int } // null while no app shows
		err := a.Socket.Call(ctx, "display.orientation", nil, &now)
		return s.turn(now.Degrees), err
	}
	if err := a.Socket.Call(ctx, "device.screen", nil, &s); err != nil {
		return s, err
	}
	if s.Width <= 0 || s.Height <= 0 || s.Scale <= 0 {
		return s, fmt.Errorf("%w: %+v", errNoScreen, s)
	}
	a.mu.Lock()
	a.screen = s
	a.mu.Unlock()
	return s, nil
}

func (a *Phone) DeployApp(ctx context.Context, artifact string, mode p.DeployMode) (adapters.DeployReport, error) {
	start := time.Now()
	report := adapters.DeployReport{AppID: a.App()}
	switch mode {
	case p.DeployUpgrade, "", p.DeployHot, p.DeployClean, p.DeployReinstall:
	default:
		return report, errors.ErrUnsupported
	}
	b, err := openBuild(ctx, artifact)
	if err != nil {
		return report, err
	}
	defer b.Close()
	if app := a.App(); app != "" && app != b.AppID {
		return report, fmt.Errorf("expected bundle %s, got %s", app, b.AppID)
	}
	report.AppID, report.BuildID = b.AppID, b.BuildID
	if mode == p.DeployClean || mode == p.DeployReinstall {
		installed := true
		err := a.Socket.Call(ctx, "apps.info", map[string]any{"bundle_id": b.AppID}, nil)
		if notInstalled(err) {
			installed, err = false, nil
		}
		if err == nil && installed {
			err = a.Socket.Call(ctx, "apps.uninstall", map[string]any{"bundle_id": b.AppID, "force": true}, nil)
		}
		if err != nil {
			return report, err
		}
	}
	// The guest deletes the file after the installation.
	remote := fmt.Sprintf("/private/var/tmp/clivm-%d.ipa", time.Now().UnixNano())
	if err = a.push(ctx, b.IPA, remote); err != nil {
		return report, err
	}
	if err = a.Socket.Call(ctx, "apps.install", map[string]any{"path": remote}, nil); err != nil {
		return report, err
	}
	a.mu.Lock()
	a.app = b.AppID
	delete(a.programs, b.AppID)
	a.mu.Unlock()
	report.Replaced = true
	report.PID, err = a.LaunchApp(ctx, b.AppID)
	report.DurationMS = time.Since(start).Milliseconds()
	return report, err
}

func (a *Phone) push(ctx context.Context, local, remote string) error {
	local, err := filepath.Abs(local)
	if err != nil {
		return err
	}
	return a.Socket.Send(ctx, map[string]any{"t": "push", "local": local, "path": remote, "mode": "644"}, nil)
}

func notInstalled(err error) bool {
	var e *PhoneError
	return errors.As(err, &e) && strings.HasPrefix(e.Message, "app not found")
}

func (a *Phone) LaunchApp(ctx context.Context, app string) (int, error) {
	if app == "" {
		return 0, errors.New("missing app ID")
	}
	var reply struct{ PID int }
	start := time.Now()
	if err := a.Socket.Call(ctx, "apps.launch", map[string]any{"bundle_id": app}, &reply); err != nil {
		return 0, err
	}
	// The guest names no process if the app has crashed by the time it looks.
	// Just after a boot the report of a crash takes several seconds.
	for reply.PID <= 0 {
		found, err := a.crashesSince(ctx, app, start.Add(-time.Second))
		if err != nil {
			return 0, err
		}
		if len(found) > 0 {
			reply.PID = found[len(found)-1].pid
			break
		}
		if reply.PID, err = a.running(ctx, app); err != nil {
			return 0, err
		}
		if time.Since(start) > 20*time.Second {
			return 0, fmt.Errorf("%s did not start", app)
		}
		time.Sleep(200 * time.Millisecond)
	}
	a.mu.Lock()
	if app == a.app {
		a.pid = reply.PID
	}
	a.mu.Unlock()
	return reply.PID, nil
}

// StopApp also succeeds when the app is not running, such as after a crash.
func (a *Phone) StopApp(ctx context.Context, app string) error {
	return a.Socket.Call(ctx, "apps.terminate", map[string]any{"bundle_id": app}, nil)
}

// running returns the process ID of an app, or 0.
func (a *Phone) running(ctx context.Context, app string) (int, error) {
	a.mu.Lock()
	name := a.programs[app]
	a.mu.Unlock()
	if name == "" {
		var info struct{ Executable string }
		err := a.Socket.Call(ctx, "apps.info", map[string]any{"bundle_id": app}, &info)
		if err != nil || info.Executable == "" {
			if notInstalled(err) {
				err = nil
			}
			return 0, err
		}
		name = path.Base(info.Executable)
		a.mu.Lock()
		if a.programs == nil {
			a.programs = map[string]string{}
		}
		a.programs[app] = name
		a.mu.Unlock()
	}
	var list struct {
		Processes []struct {
			PID      int
			BundleID string `json:"bundle_id"`
		}
	}
	if err := a.Socket.Call(ctx, "processes.list", map[string]any{"filter": name}, &list); err != nil {
		return 0, err
	}
	for _, process := range list.Processes {
		if process.BundleID == app {
			return process.PID, nil
		}
	}
	return 0, nil
}

// AppRunning tells whether the app of the session runs.
func (a *Phone) AppRunning(ctx context.Context) bool {
	app := a.App()
	if app == "" {
		return false
	}
	pid, err := a.running(ctx, app)
	return err == nil && pid > 0
}

func (a *Phone) ProcessGroup(ctx context.Context, app string) (*p.ProcessGroupStatus, error) {
	a.mu.Lock()
	pid, own := a.pid, a.app
	a.mu.Unlock()
	if pid == 0 || app != own {
		return nil, errors.ErrUnsupported
	}
	now, err := a.running(ctx, app)
	if err != nil {
		return nil, err
	}
	return &p.ProcessGroupStatus{AppID: app, Members: []p.ProcessMember{{Name: app, Role: "main", PID: pid, Running: now == pid}}}, nil
}

func (a *Phone) CaptureFrame(ctx context.Context, epoch uint64) (*p.FramePacket, error) {
	shot, err := a.screenshot(ctx)
	if err != nil {
		return nil, err
	}
	return &p.FramePacket{Epoch: epoch, SessionID: a.SessionID, FrameID: a.frames.Add(1), Format: "jpeg", Width: shot.Width, Height: shot.Height, Scale: shot.Scale, Data: shot.Data, Captured: time.Now()}, nil
}

// phoneShot is a JPEG picture of the whole screen.
type phoneShot struct {
	Data          []byte
	Width, Height int
	Scale         float64 `json:"coordinate_scale"`
}

func (a *Phone) screenshot(ctx context.Context) (shot phoneShot, err error) {
	err = a.Socket.Call(ctx, "screen.screenshot", nil, &shot)
	if err == nil && (len(shot.Data) == 0 || shot.Width <= 0 || shot.Height <= 0 || shot.Scale <= 0) {
		err = errNoScreen
	}
	return shot, err
}

// phoneNode is an element of ui.tree. Frames are in points.
type phoneNode struct {
	Label, Identifier, Role string
	Value                   any
	Enabled                 *bool
	Traits                  uint64
	Frame                   axRect
}

// Bits of an element's traits that no other field tells.
const (
	traitDisabled = 0x100
	traitFocused  = 0x200000
	traitTextual  = 0x40000
	traitSwitch   = 1 << 53
)

func (a *Phone) source(ctx context.Context) ([]*wdaNode, uint64, error) {
	s, err := a.size(ctx)
	if err != nil {
		return nil, 0, err
	}
	var tree struct{ Elements []phoneNode }
	for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		err = a.Socket.Call(ctx, "ui.tree", nil, &tree)
		// There is no tree while one app gives way to another, and just after
		// a start on a busy Mac the app answers too late.
		var e *PhoneError
		if !errors.As(err, &e) || time.Since(start) > treeWait || ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		return nil, 0, err
	}
	nodes, rev := phoneNodes(tree.Elements, s, a.App())
	a.mu.Lock()
	a.last.nodes, a.last.rev, a.last.at = nodes, rev, time.Now()
	a.mu.Unlock()
	return nodes, rev, nil
}

func phoneNodes(elements []phoneNode, s phoneScreen, app string) ([]*wdaNode, uint64) {
	var nodes []*wdaNode
	hash := fnv.New64a()
	for _, e := range elements {
		seen := e.Frame.intersect(axRect{Width: s.Width, Height: s.Height})
		n := &wdaNode{}
		n.Role, n.TestID, n.Name = phoneRole(e), e.Identifier, cmp.Or(e.Label, e.Identifier)
		if e.Value != nil {
			n.Value = fmt.Sprint(e.Value)
		}
		if seen.empty() || n.Name == "" && n.Value == "" {
			continue
		}
		n.Enabled, n.Focused, n.WindowID = e.Traits&traitDisabled == 0, e.Traits&traitFocused != 0, app
		if e.Enabled != nil {
			n.Enabled = *e.Enabled
		}
		switch n.Role {
		case "button", "textbox", "switch", "cell", "link", "slider", "tab":
			n.Interactive = true
		}
		x, y := math.Round(seen.X), math.Round(seen.Y)
		n.Bounds = p.Rect{X: int(x), Y: int(y), W: int(math.Round(seen.X+seen.Width) - x), H: int(math.Round(seen.Y+seen.Height) - y)}
		n.Ref = "@e" + strconv.Itoa(len(nodes)+1)
		one := fnv.New64a()
		fmt.Fprint(one, n.UINode)
		n.SubtreeRevision = one.Sum64()
		fmt.Fprint(hash, n.SubtreeRevision)
		nodes = append(nodes, n)
	}
	return nodes, hash.Sum64()
}

func phoneRole(e phoneNode) string {
	role := strings.ToLower(strings.NewReplacer("_", "", " ", "").Replace(e.Role))
	switch {
	case e.Traits&traitTextual != 0, strings.Contains(role, "textfield"), strings.Contains(role, "searchfield"), role == "textarea", role == "textview":
		return "textbox"
	case role == "toggle", e.Traits&traitSwitch != 0:
		return "switch"
	case role == "text", role == "label":
		return "statictext"
	}
	return cmp.Or(role, "other")
}

func (a *Phone) InspectUI(ctx context.Context, epoch uint64, q p.UIQuery) (*p.UISnapshot, error) {
	nodes, rev, err := a.source(ctx)
	if err != nil {
		return nil, err
	}
	return snapshotOf(nodes, rev, a.App(), epoch, q), nil
}

// recent returns the elements read just now, or reads them. See
// Baguette.recent.
func (a *Phone) recent(ctx context.Context) ([]*wdaNode, uint64, error) {
	a.mu.Lock()
	last := a.last
	a.last.nodes = nil // the action changes them
	a.mu.Unlock()
	if last.nodes != nil && time.Since(last.at) < justRead {
		return last.nodes, last.rev, nil
	}
	return a.source(ctx)
}

func (a *Phone) PerformAction(ctx context.Context, epoch uint64, r p.ActionRequest) (p.ExecutionReport, error) {
	launch := func(ctx context.Context, app string) error {
		_, err := a.LaunchApp(ctx, cmp.Or(app, a.App()))
		return err
	}
	return perform(ctx, epoch, r, phoneInput{a}, p.InputPhysical, a.recent, launch)
}

func (a *Phone) InjectRemoteInput(ctx context.Context, ev p.RemoteInputEvent) error {
	s, err := a.size(ctx)
	if err != nil {
		return err
	}
	r, err := remoteAction(&a.gesture, ev, s.Scale)
	if err != nil || r == nil {
		return err
	}
	_, err = a.PerformAction(ctx, 0, *r)
	return err
}

// phoneTouch is a step of a touch, in points, after a pause.
type phoneTouch struct {
	phase   string
	x, y    float64
	delayMS int
}

// touches plays a touch. As parts of the screen, which is how the guest wants
// them, its steps arrive within a millisecond. For points it would look up
// the screen each time, which takes 60.
func (a *Phone) touches(ctx context.Context, steps ...phoneTouch) error {
	s, err := a.size(ctx)
	if err != nil {
		return err
	}
	events := make([]map[string]any, len(steps))
	for i, t := range steps {
		x, y := s.touch(t.x, t.y)
		events[i] = map[string]any{"phase": t.phase, "x": x, "y": y, "delay_ms": t.delayMS}
	}
	return a.input(ctx, "input.touch_sequence", map[string]any{"events": events})
}

// touch sends one step of a touch that a person makes. It looks at how the
// app has turned only when the finger goes down.
func (a *Phone) touch(ctx context.Context, phase string, x, y float64) error {
	a.mu.Lock()
	s := a.held
	a.mu.Unlock()
	if phase == "down" || s.Scale == 0 {
		var err error
		if s, err = a.size(ctx); err != nil {
			return err
		}
		a.mu.Lock()
		a.held = s
		a.mu.Unlock()
	}
	x, y = s.touch(x, y)
	return a.input(ctx, "input.touch", map[string]any{"phase": phase, "x": x, "y": y})
}

// phoneInput touches the guest, in points.
type phoneInput struct{ a *Phone }

// onScreen refuses a position that would end up at the edge of the screen,
// such as one in pixels of a screenshot.
func (a *Phone) onScreen(ctx context.Context, x, y float64) error {
	s, err := a.size(ctx)
	if err == nil && (x < 0 || y < 0 || x > s.Width || y > s.Height) {
		err = fmt.Errorf("%g,%g is not on the screen of %g x %g points. Positions are points, as in clivm ui, and a point is %g pixels of a screenshot", x, y, s.Width, s.Height, s.Scale)
	}
	return err
}

func (i phoneInput) tap(ctx context.Context, x, y float64) error {
	if err := i.a.onScreen(ctx, x, y); err != nil {
		return err
	}
	return i.a.touches(ctx, phoneTouch{"down", x, y, 0}, phoneTouch{"up", x, y, 50})
}

func (i phoneInput) drag(ctx context.Context, x1, y1, x2, y2 float64) error {
	if err := errors.Join(i.a.onScreen(ctx, x1, y1), i.a.onScreen(ctx, x2, y2)); err != nil {
		return err
	}
	return i.swipe(ctx, x1, y1, x2, y2, 0.35)
}

func (i phoneInput) swipe(ctx context.Context, x1, y1, x2, y2, seconds float64) error {
	return i.a.input(ctx, "input.swipe", map[string]any{"from": []float64{x1, y1}, "to": []float64{x2, y2}, "seconds": seconds})
}

func (i phoneInput) wheel(ctx context.Context, x, y, dx, dy float64) error {
	s, err := i.a.size(ctx)
	if err != nil {
		return err
	}
	inside := func(v, limit float64) float64 { return min(max(v, 1), limit-1) }
	x, y = inside(x, s.Width), inside(y, s.Height)
	x2, y2 := inside(x-dx, s.Width), inside(y-dy, s.Height)
	const steps = 12
	touches := []phoneTouch{{"down", x, y, 0}}
	for n := 1; n <= steps; n++ {
		part := float64(n) / steps
		touches = append(touches, phoneTouch{"move", x + (x2-x)*part, y + (y2-y)*part, 8})
	}
	return i.a.touches(ctx, append(touches, phoneTouch{"up", x2, y2, 8})...)
}

// typeText waits until a text field has the focus after a tap, then pastes,
// as keystrokes would go through the guest's keyboard.
func (i phoneInput) typeText(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	for range 3 {
		nodes, _, err := i.a.source(ctx)
		if err != nil {
			return err
		}
		focused := false
		for _, n := range nodes {
			focused = focused || n.Focused && n.Role == "textbox"
		}
		if focused {
			break
		}
	}
	return i.paste(ctx, text)
}

func (i phoneInput) paste(ctx context.Context, text string) error {
	return i.a.input(ctx, "input.paste", map[string]any{"text": text})
}

var phoneKeys = map[string]string{
	"enter": "return", "return": "return", "\r": "return", "\n": "return", "escape": "escape", "esc": "escape",
	"backspace": "delete", "delete": "delete", "tab": "tab", "\t": "tab", "space": "space",
	"arrowup": "up", "arrowdown": "down", "arrowleft": "left", "arrowright": "right",
	"up": "up", "down": "down", "left": "left", "right": "right",
}

func (i phoneInput) key(ctx context.Context, name string) error {
	switch low := strings.ToLower(name); low {
	case "":
		return errors.New("missing key")
	case "back":
		// iOS goes back when a finger moves in from the left edge.
		s, err := i.a.size(ctx)
		if err != nil {
			return err
		}
		return i.swipe(ctx, 1, s.Height/2, s.Width*0.8, s.Height/2, 0.25)
	case "home":
		return i.a.input(ctx, "", map[string]any{"t": "key", "name": "home", "screen": false})
	default:
		if key := phoneKeys[low]; key != "" {
			return i.a.input(ctx, "input.key", map[string]any{"name": key})
		}
		if len([]rune(name)) == 1 {
			return i.paste(ctx, name)
		}
		return fmt.Errorf("key %q: %w", name, errors.ErrUnsupported)
	}
}

// dataDir is the app's data container in the guest.
func (a *Phone) dataDir(ctx context.Context, app string) (string, error) {
	var reply struct {
		Path string `json:"data_path"`
	}
	if err := a.Socket.Call(ctx, "apps.data_dir", map[string]any{"bundle_id": app}, &reply); err != nil {
		return "", err
	}
	if path.Dir(path.Clean(reply.Path)) != "/private/var/mobile/Containers/Data/Application" {
		return "", fmt.Errorf("unexpected data container %q", reply.Path)
	}
	return path.Clean(reply.Path), nil
}

func (a *Phone) StateRoots(ctx context.Context, app string) ([]adapters.StateRootInfo, error) {
	dir, err := a.dataDir(ctx, app)
	if err != nil {
		return nil, err
	}
	return []adapters.StateRootInfo{{Alias: "@sandbox", Status: p.CapAvailable, Access: "ro", RealPath: dir}}, nil
}

// QuerySQLiteReadOnly copies the database and its journals out of the guest.
func (a *Phone) QuerySQLiteReadOnly(ctx context.Context, root, db, sql string) ([]map[string]any, error) {
	sql = strings.TrimSuffix(strings.TrimSpace(sql), ";")
	low := strings.ToLower(sql)
	if root != "" && root != "@sandbox" || strings.Contains(sql, ";") || !strings.HasPrefix(low, "select ") && !strings.HasPrefix(low, "with ") {
		return nil, errors.New("expected @sandbox database and one SELECT")
	}
	if !filepath.IsLocal(db) {
		return nil, errors.New("expected a database path inside the sandbox")
	}
	dir, err := a.dataDir(ctx, a.App())
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "clivm-vphone-db-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	local := filepath.Join(tmp, "copy.sqlite")
	for _, suffix := range []string{"", "-wal", "-journal"} {
		err := a.Socket.Send(ctx, map[string]any{"t": "pull", "path": path.Join(dir, filepath.ToSlash(db)) + suffix, "local": local + suffix}, nil)
		if err != nil && suffix == "" {
			return nil, err
		}
	}
	return adapters.QuerySQLite(ctx, local, sql)
}

// ClearData empties the app's data container, which stays in place.
func (a *Phone) ClearData(ctx context.Context) error {
	dir, err := a.dataDir(ctx, a.App())
	if err != nil {
		return err
	}
	for _, name := range []string{"Documents", "Library", "tmp", "SystemData"} {
		var list struct {
			Entries []struct{ Name string }
		}
		folder := path.Join(dir, name)
		if err := a.Socket.Call(ctx, "files.list", map[string]any{"path": folder, "limit": 1000}, &list); err != nil {
			var e *PhoneError
			if errors.As(err, &e) && strings.Contains(e.Message, "no such file") {
				continue
			}
			return err
		}
		for _, e := range list.Entries {
			if e.Name == "" || e.Name != path.Base(e.Name) || e.Name == ".." || e.Name == "." {
				return fmt.Errorf("unexpected file %q in the app's data", e.Name)
			}
			if err := a.Socket.Call(ctx, "files.remove", map[string]any{"path": path.Join(folder, e.Name), "recursive": true}, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// OSEventDrainInterval paces the search for crash reports.
func (*Phone) OSEventDrainInterval() time.Duration { return 2 * time.Second }

// DrainOSEvents reads the crash reports of the app that are new.
func (a *Phone) DrainOSEvents(ctx context.Context, epoch, since uint64) ([]p.ObservedEvent, uint64, error) {
	oldest := time.Now().Add(-crashWindow)
	a.mu.Lock()
	app := a.app
	if a.since.After(oldest) {
		oldest = a.since // the rest came with the snapshot
	}
	a.mu.Unlock()
	if app == "" {
		return nil, since, nil
	}
	found, err := a.crashesSince(ctx, app, oldest)
	if err != nil {
		return nil, since, err
	}
	var reports []crashReport
	for _, c := range found {
		reports = append(reports, c.crashReport)
	}
	events, cursor := a.crashes.events(reports, epoch, since)
	return events, cursor, nil
}

type phoneCrash struct {
	crashReport
	pid int
}

// crashesSince returns the crashes of an app, the newest last. It reads each
// report once.
func (a *Phone) crashesSince(ctx context.Context, app string, oldest time.Time) ([]phoneCrash, error) {
	var list struct {
		Crashes []struct {
			Path  string
			MTime float64
		}
	}
	if err := a.Socket.Call(ctx, "logs.crashes", map[string]any{"bundle_id": app, "limit": 20}, &list); err != nil {
		return nil, err
	}
	var found []phoneCrash
	for _, c := range slices.Backward(list.Crashes) {
		at := time.UnixMilli(int64(c.MTime * 1000))
		if at.Before(oldest) {
			continue
		}
		a.mu.Lock()
		crash, known := a.read[c.Path]
		a.mu.Unlock()
		if !known {
			var report struct{ Content string }
			if err := a.Socket.Call(ctx, "logs.crash", map[string]any{"path": c.Path}, &report); err != nil {
				return nil, err
			}
			summary, pid := readIPS(strings.NewReader(report.Content), app, 0)
			crash = phoneCrash{crashReport{key: sha256.Sum256([]byte(c.Path)), at: at, summary: cleanCrashSummary(summary)}, int(pid)}
			a.mu.Lock()
			if a.read == nil {
				a.read = map[string]phoneCrash{}
			}
			a.read[c.Path] = crash
			a.mu.Unlock()
		}
		if crash.summary != "" {
			found = append(found, crash)
		}
	}
	return found, nil
}
