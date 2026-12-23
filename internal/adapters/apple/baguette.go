package apple

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	p "clivm/internal/protocol"
)

// Baguette reads and touches one Simulator through the baguette command
// (https://github.com/tddworks/baguette). It needs neither a window nor a
// test runner inside the guest, so every session can have its own.
//
// Its "scroll" message must not be used: it crashes backboardd of an iOS 27.2
// Simulator, which ends every app. Drags scroll as well.
type Baguette struct {
	Bin, UDID string

	turn chan struct{} // held by the call in progress
	proc *baguetteProc // guarded by turn

	mu     sync.Mutex
	screen baguetteScreen // as last reported
	last   struct {
		nodes []*wdaNode
		rev   uint64
		at    time.Time
	}
}

// BaguettePath finds the baguette command. The daemon may run with a short
// PATH, so it also looks where Homebrew installs.
func BaguettePath() string {
	if path := strings.TrimSpace(os.Getenv("CLIVM_BAGUETTE")); path != "" {
		path, _ = exec.LookPath(path)
		return path
	}
	for _, name := range []string{"baguette", "/opt/homebrew/bin/baguette", "/usr/local/bin/baguette"} {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	return ""
}

func NewBaguette(bin, udid string) *Baguette {
	return &Baguette{Bin: bin, UDID: udid, turn: make(chan struct{}, 1)}
}

// simulatorOnly keeps baguette away from everything but Simulators. Whenever
// it starts, it would also list Android devices with adb and the emulator
// command, and iPhones with devicectl, to look up the UDID. CLIVM must not
// touch those. In a launchd job the emulator command also hangs until
// baguette gives up on it after 15 seconds.
const simulatorOnly = `(version 1)(allow default)(deny process-exec* (regex #"/(adb|emulator|fastboot|devicectl)$"))`

// command prepares one run of baguette for one Simulator.
func (b *Baguette) command(name string, args ...string) *exec.Cmd {
	args = append([]string{b.Bin, name, "--udid", b.UDID}, args...)
	if runtime.GOOS == "darwin" {
		args = append([]string{"/usr/bin/sandbox-exec", "-p", simulatorOnly}, args...)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.WaitDelay = time.Second
	return cmd
}

const (
	baguetteTimeout = 20 * time.Second
	maxBaguetteLine = 32 << 20
)

// baguetteProc is a running "baguette input". It takes one JSON message per
// line and answers each with one line, in order.
type baguetteProc struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	lines  chan []byte // closed when the process ends
	stderr tail
}

// tail keeps the end of what a process printed.
type tail struct {
	mu   sync.Mutex
	data []byte
}

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.data = append(t.data, b...)
	t.data = t.data[max(0, len(t.data)-400):]
	return len(b), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(bytes.TrimSpace(t.data))
}

func (b *Baguette) start() (*baguetteProc, error) {
	c := &baguetteProc{cmd: b.command("input"), lines: make(chan []byte, 1)}
	c.cmd.Stderr = &c.stderr
	in, err := c.cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := c.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = c.cmd.Start(); err != nil {
		return nil, fmt.Errorf("baguette: %w", err)
	}
	c.in = in
	go func() {
		defer close(c.lines)
		s := bufio.NewScanner(out)
		s.Buffer(nil, maxBaguetteLine)
		for s.Scan() {
			c.lines <- bytes.Clone(s.Bytes())
		}
		c.cmd.Process.Kill()
		c.cmd.Wait()
	}()
	return c, nil
}

// stop ends the process. It lets go of anything still pressed.
func (c *baguetteProc) stop() {
	c.in.Close()
	kill := time.AfterFunc(2*time.Second, func() { c.cmd.Process.Kill() })
	defer kill.Stop()
	for range c.lines {
	}
}

type baguetteReply struct {
	OK    bool
	Error string
	Tree  *axNode
}

// call sends one message and waits for its answer. again allows a second
// attempt for a message that changes nothing in the guest.
func (b *Baguette) call(ctx context.Context, again bool, msg map[string]any) (*baguetteReply, error) {
	data, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, baguetteTimeout)
	defer cancel()
	select {
	case b.turn <- struct{}{}:
		defer func() { <-b.turn }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	for {
		reused := b.proc != nil
		if !reused {
			if b.proc, err = b.start(); err != nil {
				b.proc = nil
				return nil, err
			}
		}
		line, sent, err := b.proc.exchange(ctx, data)
		if err == nil {
			// baguette says so once, before its first answer.
			if msg["type"] != "describe_ui" && strings.Contains(b.proc.stderr.String(), "Device Hub has attached") {
				return nil, errors.New("Xcode's Device Hub has taken over the input of this Simulator, so touches have no effect: close Device Hub and run clivm reset device")
			}
			var r baguetteReply
			if err = json.Unmarshal(line, &r); err != nil {
				return nil, fmt.Errorf("baguette %v: unexpected answer %.120q", msg["type"], line)
			}
			if !r.OK {
				return nil, fmt.Errorf("baguette %v: %s", msg["type"], cmp.Or(r.Error, "failed"))
			}
			return &r, nil
		}
		b.proc = nil
		// A process from before a restart of the Simulator is of no more use.
		if ctx.Err() != nil || !reused || sent && !again {
			return nil, fmt.Errorf("baguette %v: %w", msg["type"], err)
		}
	}
}

// exchange reports whether the process may have received the message.
// After an error the process has ended.
func (c *baguetteProc) exchange(ctx context.Context, data []byte) (line []byte, sent bool, err error) {
	defer context.AfterFunc(ctx, func() { c.cmd.Process.Kill() })()
	if _, err = c.in.Write(append(data, '\n')); err == nil {
		var ok bool
		if line, ok = <-c.lines; ok {
			return line, true, nil
		}
		sent = true
	}
	c.stop()
	if ctx.Err() != nil {
		return nil, sent, ctx.Err()
	}
	return nil, sent, fmt.Errorf("process ended: %s", cmp.Or(c.stderr.String(), "no message"))
}

// Close ends the process, for example before the Simulator shuts down. The
// next call starts another.
func (b *Baguette) Close() {
	if b == nil {
		return
	}
	b.turn <- struct{}{}
	defer func() { <-b.turn }()
	if b.proc != nil {
		b.proc.stop()
		b.proc = nil
	}
}

type axRect struct{ X, Y, Width, Height float64 }

func (r axRect) intersect(o axRect) axRect {
	x, y := max(r.X, o.X), max(r.Y, o.Y)
	return axRect{x, y, min(r.X+r.Width, o.X+o.Width) - x, min(r.Y+r.Height, o.Y+o.Height) - y}
}

func (r axRect) empty() bool { return r.Width < 1 || r.Height < 1 }

// axNode is an element of describe_ui, in points of the unrotated screen.
type axNode struct {
	Role, Subrole, Label, Title, Identifier, NodeID string
	Value                                           any
	Frame                                           axRect
	Enabled, Focused, Hidden                        bool
	Children                                        []*axNode
	Screen                                          *baguetteScreen // only at the root
}

type baguetteScreen struct {
	Width, Height float64 // in points
	Orientation   string
	Target        struct {
		PixelSize struct{ Width, Height int }
	}
}

func (s baguetteScreen) scale() float64 {
	if s.Width <= 0 {
		return 0
	}
	return float64(s.Target.PixelSize.Width) / s.Width
}

// process is the guest process that shows the element.
func (n *axNode) process() string {
	if part := strings.Split(n.NodeID, ":"); len(part) > 2 {
		return part[2]
	}
	return ""
}

// describe reads what is on the screen.
func (b *Baguette) describe(ctx context.Context) (*axNode, error) {
	r, err := b.call(ctx, true, map[string]any{"type": "describe_ui"})
	if err != nil {
		return nil, err
	}
	if r.Tree == nil || r.Tree.Screen == nil || r.Tree.Screen.scale() <= 0 {
		return nil, errors.New("baguette describe_ui: no screen in the answer, baguette 0.6 or newer is required")
	}
	b.mu.Lock()
	b.screen = *r.Tree.Screen
	b.mu.Unlock()
	return r.Tree, nil
}

// size returns the screen in points and pixels. It asks once.
func (b *Baguette) size(ctx context.Context) (baguetteScreen, error) {
	b.mu.Lock()
	s := b.screen
	b.mu.Unlock()
	if s.Width > 0 {
		return s, nil
	}
	root, err := b.describe(ctx)
	if err != nil {
		return s, err
	}
	return *root.Screen, nil
}

// statusBar is the height in points of the row with the clock and battery.
const statusBar = 62

var axRoles = map[string]string{
	"textfield": "textbox", "textarea": "textbox", "securetextfield": "textbox", "searchfield": "textbox",
	"scrollarea": "scrollview", "genericelement": "other", "group": "other",
}

func (n *axNode) role() string {
	if n.Subrole == "AXSwitch" {
		return "switch"
	}
	role := strings.ToLower(strings.TrimPrefix(n.Role, "AX"))
	return cmp.Or(axRoles[role], role)
}

// justRead is how old the elements may be that an action looks its target up
// in. The engine reads them right before the action, and reading them again
// would take longer than everything else.
const justRead = 200 * time.Millisecond

// recent returns the elements read just now, or reads them.
func (b *Baguette) recent(ctx context.Context, app string) ([]*wdaNode, uint64, error) {
	b.mu.Lock()
	last := b.last
	b.last.nodes = nil // the action changes them
	b.mu.Unlock()
	if last.nodes != nil && time.Since(last.at) < justRead {
		return last.nodes, last.rev, nil
	}
	return b.source(ctx, app)
}

// source returns the visible elements in the shape WebDriverAgent reports.
func (b *Baguette) source(ctx context.Context, app string) ([]*wdaNode, uint64, error) {
	root, err := b.describe(ctx)
	if err != nil {
		return nil, 0, err
	}
	var nodes []*wdaNode
	hash := fnv.New64a()
	var add func(*axNode, *wdaNode, axRect)
	add = func(e *axNode, parent *wdaNode, area axRect) {
		// The clock would change the revision of every app each minute.
		if e.Hidden || e.process() != root.process() && len(e.Children) == 0 && e.Role != "AXButton" && e.Frame.Y+e.Frame.Height <= statusBar {
			return
		}
		n := &wdaNode{parent: parent}
		n.Role, n.TestID, n.Name = e.role(), e.Identifier, cmp.Or(e.Label, e.Title, e.Identifier)
		if e.Value != nil {
			n.Value = fmt.Sprint(e.Value)
		}
		n.Enabled, n.Focused, n.WindowID = e.Enabled, e.Focused, app
		switch n.Role {
		case "button", "textbox", "switch", "checkbox", "cell", "link", "scrollview", "slider", "radiobutton", "popupbutton", "tab":
			n.Interactive = true
		}
		// Report the part that can be touched, not what is scrolled away.
		seen := e.Frame.intersect(area)
		next := parent
		if e != root && !seen.empty() && (n.Name != "" || n.Value != "" || n.Interactive) {
			if parent != nil {
				n.ParentItem = cmp.Or(parent.TestID, parent.Name, parent.Ref)
			}
			x, y := math.Round(seen.X), math.Round(seen.Y)
			n.Bounds = p.Rect{X: int(x), Y: int(y), W: int(math.Round(seen.X+seen.Width) - x), H: int(math.Round(seen.Y+seen.Height) - y)}
			n.Ref = "@e" + strconv.Itoa(len(nodes)+1)
			one := fnv.New64a()
			fmt.Fprint(one, n.UINode)
			n.SubtreeRevision = one.Sum64()
			fmt.Fprint(hash, n.SubtreeRevision)
			nodes, next = append(nodes, n), n
		}
		if n.Role == "scrollview" && !seen.empty() {
			area = seen
		}
		for _, child := range e.Children {
			add(child, next, area)
		}
	}
	add(root, nil, axRect{Width: root.Screen.Width, Height: root.Screen.Height})
	b.mu.Lock()
	b.last.nodes, b.last.rev, b.last.at = nodes, hash.Sum64(), time.Now()
	b.mu.Unlock()
	return nodes, hash.Sum64(), nil
}

// touch adds the screen size, which every positional message carries.
func (b *Baguette) touch(ctx context.Context, msg map[string]any) error {
	s, err := b.size(ctx)
	if err != nil {
		return err
	}
	msg["width"], msg["height"] = s.Width, s.Height
	_, err = b.call(ctx, false, msg)
	return err
}

func (b *Baguette) tap(ctx context.Context, x, y float64) error {
	return b.touch(ctx, map[string]any{"type": "tap", "x": x, "y": y})
}

func (b *Baguette) drag(ctx context.Context, x1, y1, x2, y2 float64) error {
	return b.touch(ctx, map[string]any{"type": "swipe", "startX": x1, "startY": y1, "endX": x2, "endY": y2, "duration": 0.35})
}

// wheel drags the content by a mouse wheel's deltas, which point the other
// way, and stays on the screen.
func (b *Baguette) wheel(ctx context.Context, x, y, dx, dy float64) error {
	s, err := b.size(ctx)
	if err != nil {
		return err
	}
	inside := func(v, limit float64) float64 { return min(max(v, 1), limit-1) }
	return b.touch(ctx, map[string]any{"type": "swipe", "startX": inside(x, s.Width), "startY": inside(y, s.Height),
		"endX": inside(x-dx, s.Width), "endY": inside(y-dy, s.Height), "duration": 0.15})
}

// paste enters text through the guest's clipboard. Keystrokes would go
// through its keyboard, and a Chinese one changes even plain ASCII.
func (b *Baguette) paste(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	_, err := b.call(ctx, false, map[string]any{"type": "paste", "text": text})
	return err
}

// typeText waits until a text field has the focus after a tap, then pastes.
// Some views take text without saying so, hence the limit.
func (b *Baguette) typeText(ctx context.Context, text string) error {
	for range 3 {
		root, err := b.describe(ctx)
		if err != nil {
			return err
		}
		if root.focusedField() {
			break
		}
	}
	return b.paste(ctx, text)
}

func (n *axNode) focusedField() bool {
	if n.Focused && n.role() == "textbox" {
		return true
	}
	for _, c := range n.Children {
		if c.focusedField() {
			return true
		}
	}
	return false
}

var baguetteKeys = map[string]string{
	"enter": "Enter", "return": "Enter", "\r": "Enter", "\n": "Enter", "escape": "Escape", "esc": "Escape",
	"backspace": "Backspace", "tab": "Tab", "\t": "Tab", "space": "Space",
	"arrowup": "ArrowUp", "arrowdown": "ArrowDown", "arrowleft": "ArrowLeft", "arrowright": "ArrowRight",
	"up": "ArrowUp", "down": "ArrowDown", "left": "ArrowLeft", "right": "ArrowRight",
}

func (b *Baguette) key(ctx context.Context, name string) error {
	switch low := strings.ToLower(name); low {
	case "":
		return errors.New("missing key")
	case "back":
		// iOS goes back when a finger moves in from the left edge.
		s, err := b.size(ctx)
		if err != nil {
			return err
		}
		return b.touch(ctx, map[string]any{"type": "swipe", "startX": 1, "startY": s.Height / 2, "endX": s.Width * 0.8, "endY": s.Height / 2, "duration": 0.25})
	case "home":
		_, err := b.call(ctx, false, map[string]any{"type": "button", "button": "home"})
		return err
	default:
		if code := baguetteKeys[low]; code != "" {
			_, err := b.call(ctx, false, map[string]any{"type": "key", "code": code, "duration": 0.02})
			return err
		}
		if len([]rune(name)) == 1 {
			return b.paste(ctx, name)
		}
		return fmt.Errorf("key %q: %w", name, errors.ErrUnsupported)
	}
}
