package harmony

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/protocol"
	provider "clivm/internal/providers/harmony"
)

type HarmonyAdapter struct {
	// gesture pairs a share viewer's press and release.
	gesture adapters.Gesture
	// FallbackFrame is set before use when the runtime exposes a framebuffer.
	FallbackFrame func(context.Context) ([]byte, error)
	// Live is set before use when the runtime has a display and touch panel
	// of its own.
	Live func(context.Context) (adapters.LiveSession, error)
	// SharedFrames is set before use to the name of the memory in which the
	// emulator may share its screen. If it does not, a share reads the screen
	// from hdc shells.
	SharedFrames    string
	stream          func(...string) (io.ReadCloser, error)
	run             func(context.Context, ...string) ([]byte, error)
	recipe          protocol.EnvironmentRecipe
	mu              sync.Mutex
	epoch, revision uint64
	hash            [32]byte
	// Never reissue an old handle after a window, tree or epoch change.
	refBase, refEnd uint64
	frame           atomic.Uint64
	// eventsMu guards the fault log dedupe state so a guest hidumper call
	// never blocks UI operations, which hold mu.
	eventsMu  sync.Mutex
	events    []protocol.ObservedEvent
	seen      map[[32]byte]bool
	seenOrder [][32]byte
	nextSeq   uint64
	// lastInstallErr is the parsed outcome of the newest DeployApp, so later
	// probes can say why a session that failed to install holds no app.
	// Only DeployApp writes it and only the daemon's serialized RPCs read.
	lastInstallErr error
}

var _ adapters.DeviceAdapter = (*HarmonyAdapter)(nil)
var identifier = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

var mainElement = regexp.MustCompile(`"mainElementName":\s*"([^"]+)"`)

func NewHarmonyAdapter(h provider.HDC, r protocol.EnvironmentRecipe) (*HarmonyAdapter, error) {
	if err := provider.ValidateTarget(h.Target); err != nil {
		return nil, err
	}
	if !identifier.MatchString(r.AppID) {
		return nil, errors.New("invalid bundle name")
	}
	return &HarmonyAdapter{run: h.Run, stream: h.Stream, recipe: r, seen: make(map[[32]byte]bool)}, nil
}

func (*HarmonyAdapter) Name() string { return "hdc-uitest" }
func (*HarmonyAdapter) Capabilities(context.Context) map[string]protocol.CapabilityDescriptor {
	return map[string]protocol.CapabilityDescriptor{
		"ui":     {Status: protocol.CapConditional, Source: "uitest dumpLayout"},
		"frame":  {Status: protocol.CapConditional, Source: "uitest screenCap"},
		"input":  {Status: protocol.CapPartial, Source: "uitest uiInput"},
		"state":  {Status: protocol.CapConditional, Requires: []string{"running debug bundle"}},
		"crash":  {Status: protocol.CapConditional, Source: "FaultLog"},
		"sqlite": {Status: protocol.CapConditional, Source: "sandbox sqlite3"},
	}
}

func (a *HarmonyAdapter) receive(ctx context.Context, args ...string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "clivm-recv-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	dst := filepath.Join(dir, "file")
	args = append(append([]string{"file", "recv"}, args...), dst)
	if _, err = a.run(ctx, args...); err != nil {
		return nil, err
	}
	return os.ReadFile(dst)
}

func (a *HarmonyAdapter) capture(ctx context.Context, cmd, ext string) ([]byte, error) {
	remote := fmt.Sprintf("/data/local/tmp/clivm-%d.%s", time.Now().UnixNano(), ext)
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		a.run(cleanup, "shell", "rm", "-f", remote)
	}()
	if _, err := a.run(ctx, "shell", "uitest", cmd, "-p", remote); err != nil {
		return nil, err
	}
	return a.receive(ctx, remote)
}

func (a *HarmonyAdapter) CaptureFrame(ctx context.Context, epoch uint64) (*protocol.FramePacket, error) {
	b, err := a.capture(ctx, "screenCap", "png")
	cfg, decodeErr := png.DecodeConfig(bytes.NewReader(b))
	if err == nil {
		err = decodeErr
	}
	if err != nil && a.FallbackFrame != nil && ctx.Err() == nil {
		var fallbackErr error
		b, fallbackErr = a.FallbackFrame(ctx)
		if fallbackErr == nil {
			cfg, fallbackErr = png.DecodeConfig(bytes.NewReader(b))
		}
		if fallbackErr != nil {
			return nil, errors.Join(err, fallbackErr)
		}
		err = nil
	}
	if err != nil {
		return nil, err
	}
	return &protocol.FramePacket{Epoch: epoch, FrameID: a.frame.Add(1), Format: "png", Width: cfg.Width, Height: cfg.Height, Scale: 1, Data: b, Captured: time.Now()}, nil
}

func (a *HarmonyAdapter) OpenLive(ctx context.Context) (adapters.LiveSession, error) {
	if a.Live != nil {
		return a.Live(ctx)
	}
	if s, err := a.openShared(ctx); err == nil || ctx.Err() != nil {
		return s, err
	}
	return openShellScreen(ctx, a.stream, a.run)
}

func (a *HarmonyAdapter) inspect(ctx context.Context, epoch uint64) (*protocol.UISnapshot, error) {
	b, err := a.capture(ctx, "dumpLayout", "json")
	if err != nil {
		return nil, err
	}
	hash := sha256.Sum256(b)
	rev, base := a.revision, a.refBase
	if hash != a.hash || epoch != a.epoch {
		rev++
		base = a.refEnd
	}
	s, err := parseLayout(b, epoch, rev, base)
	if err != nil {
		return nil, err
	}
	a.epoch = epoch
	a.hash = hash
	a.revision = rev
	a.refBase = base
	a.refEnd = base + uint64(s.ReturnedNodes)
	return s, nil
}

func (a *HarmonyAdapter) InspectUI(ctx context.Context, epoch uint64, q protocol.UIQuery) (*protocol.UISnapshot, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, err := a.inspect(ctx, epoch)
	if err != nil {
		return nil, err
	}
	filter(s, q)
	return s, nil
}

// hdc shell rejoins arguments before sending them to the guest shell.
func quote(text string) string { return "'" + strings.ReplaceAll(text, "'", "'\"'\"'") + "'" }
func inputArgs(r protocol.ActionRequest) ([]string, error) {
	args := []string{"shell", "uitest", "uiInput"}
	pos := func(pt *protocol.Rect) bool { return pt != nil && pt.X >= 0 && pt.Y >= 0 }
	switch r.Kind {
	case protocol.ActionTap:
		if pos(r.From) {
			return append(args, "click", strconv.Itoa(r.From.X), strconv.Itoa(r.From.Y)), nil
		}
	case protocol.ActionType:
		if strings.ContainsAny(r.Text, "\x00\r\n") {
			break
		}
		if pos(r.From) {
			return append(args, "inputText", strconv.Itoa(r.From.X), strconv.Itoa(r.From.Y), quote(r.Text)), nil
		}
		if r.From == nil {
			return append(args, "text", quote(r.Text)), nil
		}
	case protocol.ActionSwipe:
		if pos(r.From) && pos(r.To) {
			return append(args, "swipe", strconv.Itoa(r.From.X), strconv.Itoa(r.From.Y), strconv.Itoa(r.To.X), strconv.Itoa(r.To.Y)), nil
		}
	case protocol.ActionKey:
		if identifier.MatchString(r.Key) {
			return append(args, "keyEvent", r.Key), nil
		}
	}
	return nil, errors.New("invalid or unsupported uitest action")
}

func (a *HarmonyAdapter) PerformAction(ctx context.Context, epoch uint64, r protocol.ActionRequest) (rep protocol.ExecutionReport, err error) {
	start := time.Now()
	rep.Status = protocol.ExecFailed
	rep.InputMethod = protocol.InputPhysical
	defer func() {
		rep.DurationMS = time.Since(start).Milliseconds()
		if err != nil {
			rep.Error = err.Error()
		}
	}()
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.Epoch != 0 && r.Epoch != epoch {
		rep.Status = protocol.ExecStaleRef
		return rep, nil
	}
	if r.Target != (protocol.Selector{}) {
		rev := a.revision
		s, e := a.inspect(ctx, epoch)
		if e != nil {
			return rep, e
		}
		nodes := s.Nodes
		if r.Target.Within != nil {
			scope := selectNodes(nodes, *r.Target.Within)
			if len(scope) != 1 {
				rep.Status = protocol.ExecAmbiguousTarget
				return rep, nil
			}
			nodes = scope[0].Children
		}
		matches := selectNodes(nodes, r.Target)
		if len(matches) == 0 || ((r.Target.Ref != "" || r.Target.Within != nil) && rev != s.Revision) {
			rep.Status = protocol.ExecStaleRef
			return rep, nil
		}
		if len(matches) > 1 {
			rep.Status = protocol.ExecAmbiguousTarget
			return rep, nil
		}
		n := matches[0]
		b := n.Bounds
		if !n.Enabled || b.W <= 0 || b.H <= 0 {
			rep.Status = protocol.ExecBlocked
			return rep, nil
		}
		r.From = &protocol.Rect{X: b.X + b.W/2, Y: b.Y + b.H/2}
	}
	args, e := inputArgs(r)
	if e != nil {
		return rep, e
	}
	if _, e = a.run(ctx, args...); e != nil {
		rep.Status = protocol.ExecOutcomeUnknown
		return rep, e
	}
	rep.Status = protocol.ExecApplied
	return rep, nil
}

func (a *HarmonyAdapter) InjectRemoteInput(ctx context.Context, e protocol.RemoteInputEvent) error {
	r := protocol.ActionRequest{Kind: protocol.ActionKind(e.Kind), Key: e.Key, Text: e.Text}
	switch e.Kind {
	case "pointer_up", "tap":
		// A share viewer sends a press and a release, not a tap.
		r.Kind, r.From = protocol.ActionTap, &protocol.Rect{X: e.X, Y: e.Y}
		if x, y, drag := a.gesture.Pointer(e); drag {
			r.Kind, r.From, r.To = protocol.ActionSwipe, &protocol.Rect{X: x, Y: y}, &protocol.Rect{X: e.X, Y: e.Y}
		}
	case "pointer_down":
		a.gesture.Pointer(e)
		return nil
	case "pointer_move":
		return nil
	case "wheel":
		r.Kind, r.From, r.To = protocol.ActionSwipe, &protocol.Rect{X: e.X, Y: e.Y}, &protocol.Rect{X: e.X - e.DeltaX, Y: e.Y - e.DeltaY}
	case "text":
		r.Kind = protocol.ActionType
	case "key":
	default:
		return errors.ErrUnsupported
	}
	args, err := inputArgs(r)
	if err != nil {
		return err
	}
	_, err = a.run(ctx, args...)
	return err
}

func (a *HarmonyAdapter) DeployApp(ctx context.Context, artifact string, mode protocol.DeployMode) (adapters.DeployReport, error) {
	start := time.Now()
	// The HAP names the bundle the session must follow. Read it before the
	// install so a missing or corrupt manifest simply leaves the caller's id.
	bundle := HapBundleName(artifact)
	switch mode {
	case protocol.DeployUpgrade, protocol.DeployHot, protocol.DeployReinstall:
	case protocol.DeployClean:
		if _, err := a.run(ctx, "shell", "bm", "clean", "-n", a.recipe.AppID, "-d"); err != nil {
			return adapters.DeployReport{}, err
		}
	default:
		return adapters.DeployReport{}, errors.ErrUnsupported
	}
	out, err := a.run(ctx, "install", "-r", artifact)
	err = parseInstallResult(out, err)
	a.lastInstallErr = err
	rep := adapters.DeployReport{AppID: a.recipe.AppID, Replaced: err == nil, DurationMS: time.Since(start).Milliseconds()}
	// A successful deploy hands the session the bundle the artifact declares,
	// so launch, proc and stop agree with what was installed.
	if err == nil && bundle != "" {
		a.recipe.AppID = bundle
		rep.AppID = bundle
	}
	return rep, err
}

func (a *HarmonyAdapter) LaunchApp(ctx context.Context, id string) (int, error) {
	if id != a.recipe.AppID {
		return 0, errors.New("unexpected bundle")
	}
	var err error
	for _, ability := range a.abilities(ctx, id) {
		var out []byte
		out, err = a.run(ctx, "shell", "aa", "start", "-a", ability, "-b", id)
		// hdc reports success for a command that failed in the guest.
		if err == nil && !bytes.Contains(out, []byte("start ability successfully")) {
			err = fmt.Errorf("aa start -a %s -b %s: %s", ability, id, firstLines(out, 2))
		}
		// 10104001: the specified ability does not exist. Try the next name.
		if err == nil || !bytes.Contains(out, []byte("10104001")) {
			break
		}
	}
	if err != nil {
		return 0, err
	}
	// The process appears shortly after aa start returns.
	for deadline := time.Now().Add(3 * time.Second); ; {
		p, err := a.ProcessGroup(ctx, id)
		if err != nil {
			return 0, err
		}
		if len(p.Members) > 0 {
			return p.Members[0].PID, nil
		}
		if time.Now().After(deadline) {
			return 0, errors.New("missing app PID")
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// abilities lists names for the ability the launcher starts. bm dump gives
// it as mainElementName. Stage model apps name it alone, such as
// EntryAbility, the DevEco default. Older apps prefix the bundle, as in
// com.ohos.calculator.CalculatorAbility, and aa start takes CalculatorAbility.
func (a *HarmonyAdapter) abilities(ctx context.Context, bundle string) []string {
	var names []string
	out, err := a.run(ctx, "shell", "bm", "dump", "-n", bundle)
	if m := mainElement.FindSubmatch(out); err == nil && m != nil && identifier.Match(m[1]) {
		names = append(names, string(m[1]))
		if i := bytes.LastIndexByte(m[1], '.'); i >= 0 {
			names = append(names, string(m[1][i+1:]))
		}
	}
	if !slices.Contains(names, "EntryAbility") {
		names = append(names, "EntryAbility")
	}
	return names
}

func firstLines(b []byte, n int) string {
	lines := strings.SplitN(strings.TrimSpace(string(b)), "\n", n+1)
	return strings.Join(lines[:min(n, len(lines))], " ")
}

func (a *HarmonyAdapter) StopApp(ctx context.Context, id string) error {
	if id != a.recipe.AppID {
		return errors.New("unexpected bundle")
	}
	_, err := a.run(ctx, "shell", "aa", "force-stop", id)
	return err
}

func (a *HarmonyAdapter) ProcessGroup(ctx context.Context, id string) (*protocol.ProcessGroupStatus, error) {
	if id != a.recipe.AppID {
		// An empty session asks about "" and deserves the real reason: nothing
		// is installed, and the last install error says why.
		if id == "" {
			msg := "no app is deployed in this session"
			if a.lastInstallErr != nil {
				msg += "; last install: " + a.lastInstallErr.Error()
			}
			return nil, errors.New(msg)
		}
		return nil, errors.New("unexpected bundle")
	}
	b, err := a.run(ctx, "shell", "pidof", id)
	if err != nil {
		return nil, err
	}
	p := &protocol.ProcessGroupStatus{AppID: id}
	for _, field := range strings.Fields(string(b)) {
		pid, err := strconv.Atoi(field)
		if err != nil || pid <= 0 {
			return nil, errors.New("invalid pidof response")
		}
		p.Members = append(p.Members, protocol.ProcessMember{Role: "main", Name: id, PID: pid, Running: true})
	}
	return p, nil
}

func (a *HarmonyAdapter) StateRoots(ctx context.Context, id string) ([]adapters.StateRootInfo, error) {
	if id != a.recipe.AppID {
		return nil, errors.New("unexpected bundle")
	}
	return []adapters.StateRootInfo{{Alias: "@sandbox", Access: "ro", RealPath: "/", Status: protocol.CapConditional, Reason: "requires running debug bundle"}}, nil
}

func (a *HarmonyAdapter) ReadSandbox(ctx context.Context, rel string) ([]byte, error) {
	if !filepath.IsLocal(rel) || path.Clean(rel) != rel || rel == "." || strings.ContainsAny(rel, "\\\x00") {
		return nil, errors.New("invalid sandbox path")
	}
	return a.receive(ctx, "-b", a.recipe.AppID, "/"+rel)
}

var readQuery = regexp.MustCompile(`(?i)^(select|with|pragma)\b`)

func (a *HarmonyAdapter) QuerySQLiteReadOnly(ctx context.Context, root, db, query string) ([]map[string]any, error) {
	if (root != "" && root != "@sandbox") || !filepath.IsLocal(db) || path.Clean(db) != db {
		return nil, errors.New("expected a relative @sandbox database path")
	}
	for _, part := range strings.Split(db, "/") {
		if !identifier.MatchString(part) {
			return nil, errors.New("invalid database path")
		}
	}
	query = strings.TrimSuffix(strings.TrimSpace(query), ";")
	if !readQuery.MatchString(query) || strings.ContainsAny(query, ";\x00") {
		return nil, errors.New("expected one read-only SELECT, WITH or PRAGMA")
	}
	dir, err := os.MkdirTemp("", "clivm-rdb-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	local := filepath.Join(dir, "snapshot.db")
	base := path.Join("/data/app/el2/100/database", a.recipe.AppID)
	for _, source := range [][]string{
		{path.Join(base, "entry/rdb", db)},
		{path.Join(base, db)},
		{"-b", a.recipe.AppID, "/" + db},
	} {
		recv := func(suffix string) error {
			args := append([]string{"file", "recv"}, source...)
			args[len(args)-1] += suffix
			_, err := a.run(ctx, append(args, local+suffix)...)
			if err != nil {
				os.Remove(local + suffix)
				return err
			}
			st, err := os.Lstat(local + suffix)
			if err == nil && !st.Mode().IsRegular() {
				return errors.New("invalid database file")
			}
			return err
		}
		if err = recv(""); err != nil {
			continue
		}
		// Sidecars are optional. Keep them adjacent so SQLite sees uncheckpointed rows.
		_ = recv("-wal")
		_ = recv("-shm")
		break
	}
	if err != nil {
		return nil, fmt.Errorf("receive sandbox database: %w", err)
	}
	// Disable startup scripts and CLI extensions. SQL never reaches a shell.
	raw, err := exec.CommandContext(ctx, "sqlite3", "-init", os.DevNull, "-safe", "-readonly", "-json", local, query).Output()
	if err != nil {
		return nil, fmt.Errorf("query sandbox database: %w", err)
	}
	rows := []map[string]any{}
	if len(bytes.TrimSpace(raw)) != 0 {
		err = json.Unmarshal(raw, &rows)
	}
	return rows, err
}
