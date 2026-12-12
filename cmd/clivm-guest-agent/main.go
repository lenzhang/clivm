// clivm-guest-agent runs the embedded verification app on an isolated guest network.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"clivm/apps/verify-lab/guest-ui"
)

type object = map[string]any

type state struct {
	Name      string `json:"name"`
	Submitted string `json:"submitted"`
	Count     int    `json:"submit_count"`
}

type app struct {
	mu                     sync.Mutex
	lab                    *guestui.Lab
	rec                    recorder
	fbSize                 image.Point
	fb                     *framebuffer
	path, hostname, kernel string
	started                time.Time
	state                  state
	running, focused       bool
	settlingUntil, frozen  time.Time
	frame                  uint64
	logs                   []string
}

func systemFile(path string) string {
	b, _ := os.ReadFile(path)
	return strings.TrimSpace(string(b))
}

// The original demo constructor remains for embedded clients. The CLI always
// supplies a resolved Verify Lab profile.
func newApp(path string, profile ...string) (*app, error) {
	host, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	a := &app{path: path, started: time.Now(), hostname: host, kernel: systemFile("/proc/sys/kernel/osrelease"), running: true}
	if a.kernel == "" {
		a.kernel = runtime.GOOS
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	if len(profile) > 0 {
		var saved guestui.State
		if err == nil {
			if err = json.Unmarshal(b, &saved); err != nil {
				return nil, err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		lab, e := guestui.New(profile[0], saved)
		if e != nil {
			return nil, e
		}
		a.lab = &lab
		if errors.Is(err, os.ErrNotExist) {
			err = a.persist(saved)
		}
		return a, err
	}
	if errors.Is(err, os.ErrNotExist) {
		err = a.save(state{})
	} else if err == nil {
		err = json.Unmarshal(b, &a.state)
	}
	return a, err
}

// Publish only a complete, synced record. Never fall back to memory on a failed write.
func (a *app) save(next state) error {
	if err := a.persist(next); err != nil {
		return err
	}
	a.state = next
	return nil
}

func (a *app) persist(next any) error {
	dir := filepath.Dir(a.path)
	f, err := os.CreateTemp(dir, ".state-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(next)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), a.path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (a *app) clock() time.Time {
	if !a.frozen.IsZero() {
		return a.frozen
	}
	return time.Now().UTC()
}

func (a *app) status() string {
	switch {
	case !a.running:
		return "Stopped"
	case time.Now().Before(a.settlingUntil):
		return "Saving..."
	case a.state.Count > 0:
		return "Submitted: " + a.state.Submitted
	default:
		return "Ready"
	}
}

type rect struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}
type node struct {
	Ref         string `json:"ref"`
	ID          string `json:"test_id"`
	Role        string `json:"role"`
	Name        string `json:"name"`
	Value       string `json:"value"`
	Bounds      rect   `json:"bounds"`
	Enabled     bool   `json:"enabled"`
	Interactive bool   `json:"interactive"`
	Focused     bool   `json:"focused"`
}

func (a *app) nodes() []node {
	if !a.running {
		return []node{}
	}
	if a.lab != nil {
		var out []node
		for i, n := range a.lab.Nodes() {
			b := n.Bounds
			out = append(out, node{fmt.Sprintf("@e%d", i+2), n.ID, n.Role, n.Label, n.Value, rect{b.Min.X, b.Min.Y, b.Dx(), b.Dy()}, true, n.Role != "text", n.Focused})
		}
		return out
	}
	title := fmt.Sprintf("%s / %s / %s %s / submissions %d", a.hostname, a.kernel, a.mount(), a.path, a.state.Count)
	// AX assigns @e1 to the window and then numbers its children in order.
	return []node{
		{"@e2", "title", "text", title, "", rect{32, 18, 736, 65}, true, false, false},
		{"@e3", "name_input", "textbox", "Name", a.state.Name, rect{40, 150, 720, 64}, true, true, a.focused},
		{"@e4", "submit_btn", "button", "Submit", "", rect{40, 236, 212, 60}, true, true, false},
		{"@e5", "reset_btn", "button", "Reset", "", rect{268, 236, 180, 60}, true, true, false},
		{"@e6", "status_label", "text", a.status(), strconv.Itoa(a.state.Count), rect{40, 324, 720, 64}, true, false, false},
		{"@e7", "clock_label", "text", "Clock", a.clock().Format(time.RFC3339), rect{40, 420, 720, 32}, true, false, false},
	}
}

func (a *app) tree() object {
	children := []object{}
	for _, n := range a.nodes() {
		b := n.Bounds
		if a.lab != nil {
			n.Name += " [" + n.ID + "]"
		}
		children = append(children, object{"role": n.Role, "title": n.Name, "value": n.Value, "enabled": n.Interactive, "focused": n.Focused,
			"position": object{"x": b.X, "y": b.Y}, "size": object{"width": b.W, "height": b.H}, "test_id": n.ID})
	}
	title, size := a.window()
	return object{"role": "window", "title": title, "size": object{"width": size.X, "height": size.Y}, "children": children}
}

type selector struct {
	Ref, Name, Role string
	ID              string `json:"test_id"`
}

type action struct {
	Kind, Text, Key string
	From, To        *rect
	X, Y            int
	Target          selector
	DeltaY          int `json:"delta_y"`
}

func (a *app) target(r action) string {
	for _, n := range a.nodes() {
		if !n.Interactive {
			continue
		}
		if p := r.From; p != nil {
			b := n.Bounds
			if p.X >= b.X && p.X < b.X+b.W && p.Y >= b.Y && p.Y < b.Y+b.H {
				return n.ID
			}
		} else if t := r.Target; t != (selector{}) &&
			(t.Ref == "" || t.Ref == n.Ref) && (t.ID == "" || t.ID == n.ID) && (t.Name == "" || t.Name == n.Name || t.Name == n.Name+" ["+n.ID+"]") && (t.Role == "" || t.Role == n.Role) {
			return n.ID
		}
	}
	return ""
}

func (a *app) input(r action) error {
	if r.Kind == "launch" || r.Kind == "launch_app" || r.Kind == "install_app" {
		a.running = true
		return nil
	}
	if !a.running {
		return errors.New("app stopped")
	}
	if a.lab != nil {
		return a.labInput(r)
	}
	target := a.target(r)
	switch r.Kind {
	case "tap", "pointer_up":
		switch target {
		case "submit_btn":
			next := a.state
			next.Count++
			next.Submitted = next.Name
			if err := a.save(next); err != nil {
				return err
			}
			a.settlingUntil = time.Now().Add(80 * time.Millisecond)
		case "reset_btn":
			return a.input(action{Kind: "reset_app"})
		case "":
			if r.From == nil {
				return errors.New("unknown widget")
			}
		}
		a.focused = target == "name_input"
	case "reset_app":
		if err := a.save(state{}); err != nil {
			return err
		}
		a.focused = false
		a.settlingUntil = time.Time{}
	case "type", "text":
		if target != "name_input" && (r.From != nil || r.Target != (selector{})) {
			return errors.New("expected name_input")
		}
		if len(a.state.Name)+len(r.Text) > 512 {
			return errors.New("input too long")
		}
		a.focused = true
		a.state.Name += r.Text
	case "key":
		switch strings.ToLower(r.Key) {
		case "enter", "return":
			return a.input(action{Kind: "tap", Target: selector{ID: "submit_btn"}})
		case "backspace", "delete":
			name := []rune(a.state.Name)
			if len(name) > 0 {
				a.state.Name = string(name[:len(name)-1])
			}
		case "escape", "back":
			a.focused = false
		case "tab":
			a.focused = !a.focused
		default:
			if len([]rune(r.Key)) != 1 {
				return errors.New("unknown key")
			}
			return a.input(action{Kind: "text", Text: r.Key})
		}
	case "back":
		a.focused = false
	case "swipe", "scroll":
		if r.From == nil || r.To == nil {
			return errors.New("missing gesture coordinates")
		}
		a.focused = false
	case "pointer_down":
		a.focused = target == "name_input"
	case "pointer_move", "wheel": // The form fits in one viewport.
	default:
		return errors.New("unknown action")
	}
	return nil
}

// Report the kernel's actual mount for the configured state directory.
func (a *app) mount() string {
	for _, line := range strings.Split(systemFile("/proc/mounts"), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[1] == filepath.Dir(a.path) {
			return fields[0] + " " + fields[2]
		}
	}
	return ""
}

func (a *app) probe() object {
	uptime := time.Since(a.started).Milliseconds()
	if fields := strings.Fields(systemFile("/proc/uptime")); len(fields) > 0 {
		if s, err := strconv.ParseFloat(fields[0], 64); err == nil {
			uptime = int64(s * 1000)
		}
	}
	first := a.render()
	second := a.render()
	return object{"ok": true, "unix_ms": time.Now().UnixMilli(), "uptime_ms": uptime, "hostname": a.hostname,
		"kernel": a.kernel, "uname": runtime.GOOS + " " + a.kernel + " " + runtime.GOARCH, "boot_id": systemFile("/proc/sys/kernel/random/boot_id"),
		"graphics_ok": !bytes.Equal(first.Pix, second.Pix), "fb_width": a.fbSize.X, "fb_height": a.fbSize.Y, "frame_id": a.frame, "state_path": a.path, "state_mount": a.mount()}
}

type params struct {
	AppID                                    string `json:"app_id"`
	Window, Relative, Mode, Operation, Query string
	Action, Remote                           *action
	Since, Epoch                             uint64
	FreezeAt                                 time.Time `json:"freeze_at"`
	AdvanceMS                                int64     `json:"advance_ms"`
}

var unsupported = errors.New("unsupported method")

func (a *app) call(method string, raw []byte, epoch, since uint64) (any, error) {
	var p params
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
	}
	if p.Epoch != 0 {
		epoch = p.Epoch
	}
	if p.Since != 0 {
		since = p.Since
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	title, size := a.window()
	pid := os.Getpid()
	if a.lab != nil {
		pid = 4242
	}
	switch method {
	case "ping":
		return object{"ok": true}, nil
	case "capabilities":
		return object{"capabilities": object{"clock": object{"status": "available", "scope": "application"}}}, nil
	case "probe", "health":
		return a.probe(), nil
	case "barrier":
		probe := a.probe()
		return object{"channel_ok": true, "network_reset_ok": true, "graphics_canary_ok": probe["graphics_ok"], "unix_ms": probe["unix_ms"]}, nil
	case "uia", "ui_tree", "snapshot":
		nodes := a.nodes()
		return object{"focused_window": title, "nodes": nodes, "epoch": epoch, "total_nodes": len(nodes), "returned_nodes": len(nodes)}, nil
	case "tree":
		return a.tree(), nil
	case "process", "proc":
		if p.AppID == "" {
			p.AppID = "clivm.demo"
		}
		return object{"app_id": p.AppID, "members": []object{{"role": "main", "name": "clivm-guest-agent", "pid": pid, "running": a.running}}}, nil
	case "launch", "launch_app", "deploy", "install_app":
		if p.Mode == "clean" || p.Mode == "reinstall" || method == "install_app" {
			if err := a.reset(); err != nil {
				return nil, err
			}
			a.settlingUntil = time.Time{}
		}
		a.running = true
		return object{"app_id": p.AppID, "pid": pid, "build_id": "embedded", "replaced": p.Mode != ""}, nil
	case "stop":
		a.running = false
		a.focused = false
		if a.lab != nil {
			a.lab.Focused = false
			a.lab.Modal = false
		}
		return object{"ok": true}, nil
	case "root":
		return filepath.Dir(a.path), nil
	case "state/roots":
		return []object{{"alias": "@demo", "status": "available", "access": "ro", "real_path": filepath.Dir(a.path)}}, nil
	case "state/sql", "sql.query":
		rows, err := a.query(p.Query)
		if method == "sql.query" {
			return object{"rows": rows}, err
		}
		return rows, err
	case "state", "read":
		if method == "read" && p.Relative != filepath.Base(a.path) {
			return nil, errors.New("only the demo record is readable")
		}
		b, err := os.ReadFile(a.path)
		if method == "read" {
			return b, err
		}
		return json.RawMessage(b), err
	case "wer":
		return []object{}, nil
	case "events", "events.drain":
		return object{"events": []object{}, "cursor": since}, nil
	case "logs":
		return object{"logs": append([]string{}, a.logs...)}, nil
	case "clock", "clock.freeze", "clock.advance":
		if method != "clock" {
			p.Operation = strings.TrimPrefix(method, "clock.")
		}
		switch p.Operation {
		case "freeze":
			if p.FreezeAt.IsZero() {
				p.FreezeAt = a.clock()
			}
			a.frozen = p.FreezeAt.UTC()
		case "advance":
			if p.AdvanceMS < 0 || p.AdvanceMS > int64((1<<63-1)/time.Millisecond) {
				return nil, errors.New("invalid advance_ms")
			}
			next := a.clock().Add(time.Duration(p.AdvanceMS) * time.Millisecond)
			if next.Year() > 9999 {
				return nil, errors.New("clock overflow")
			}
			a.frozen = next
		case "resume":
			a.frozen = time.Time{}
		case "", "get":
		default:
			return nil, errors.New("unknown clock operation")
		}
		return object{"scope": "application", "current_time": a.clock()}, nil
	case "frame", "dxgi", "screenshot":
		b, err := a.png()
		if method != "frame" || err != nil {
			return b, err
		}
		return object{"format": "png", "width": size.X, "height": size.Y, "data": b, "epoch": epoch, "frame_id": a.frame, "scale": 1, "captured": time.Now().UTC()}, nil
	case "act", "input", "remote", "tap", "type", "back", "swipe", "scroll", "key", "reset_app":
		var r action
		switch {
		case p.Action != nil:
			r = *p.Action
		case p.Remote != nil:
			r = *p.Remote
		case len(raw) > 0:
			if err := json.Unmarshal(raw, &r); err != nil {
				return nil, err
			}
		}
		if method != "act" && method != "input" && method != "remote" {
			r.Kind = method
		}
		if p.Window != "" && p.Window != title {
			return nil, errors.New("wrong window")
		}
		if r.From == nil && (p.Remote != nil || method == "remote" || method == "input" && p.Action == nil && r.Target == (selector{}) || r.X != 0 || r.Y != 0) {
			if r.Kind == "tap" || strings.HasPrefix(r.Kind, "pointer_") {
				r.From = &rect{X: r.X, Y: r.Y}
			}
		}
		if err := a.input(r); err != nil {
			return nil, err
		}
		a.frame++
		a.logs = append(a.logs, time.Now().UTC().Format(time.RFC3339Nano)+" "+r.Kind)
		if len(a.logs) > 64 {
			a.logs = a.logs[1:]
		}
		return object{"status": "applied", "input_method": "accessibility"}, nil
	default:
		return nil, unsupported
	}
}

const maxRequest = 1 << 20

func (a *app) rpc(raw []byte) object {
	var q struct {
		JSONRPC, Method string
		ID, Params      json.RawMessage
	}
	err := json.Unmarshal(raw, &q)
	reply := object{"jsonrpc": "2.0", "id": q.ID}
	if err != nil || q.JSONRPC != "2.0" || q.Method == "" {
		reply["error"] = object{"code": -32600, "message": "invalid request"}
		return reply
	}
	result, err := a.call(q.Method, q.Params, 0, 0)
	if err != nil {
		code := -32602
		if errors.Is(err, unsupported) {
			code = -32601
		}
		reply["error"] = object{"code": code, "message": err.Error()}
	} else {
		reply["result"] = result
	}
	return reply
}

// Both clients use one request per connection. Peek inside the per-connection
// goroutine so a slow client cannot stall Accept or consume another VM's probe.
func (a *app) handle(c net.Conn) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	reader := bufio.NewReader(io.LimitReader(c, maxRequest+1))
	first, err := reader.Peek(1)
	if err != nil {
		return
	}
	if first[0] == '{' {
		line, err := reader.ReadBytes('\n')
		if err == nil && len(line) <= maxRequest {
			json.NewEncoder(c).Encode(a.rpc(line))
		}
		return
	}
	req, err := http.ReadRequest(reader)
	if err != nil {
		return
	}
	defer req.Body.Close()
	raw, err := io.ReadAll(req.Body)
	if err != nil || len(raw) > maxRequest {
		return
	}
	method := strings.TrimPrefix(req.URL.Path, "/")
	query := req.URL.Query()
	epoch, _ := strconv.ParseUint(query.Get("epoch"), 10, 64)
	since, _ := strconv.ParseUint(query.Get("since"), 10, 64)
	status := 200
	var result any
	if req.Method == "GET" && method == "record/tar" {
		c.SetWriteDeadline(time.Now().Add(2 * time.Minute))
		a.rec.stream(c)
		return
	}
	switch req.Method {
	case http.MethodGet:
		switch method {
		case "health", "probe", "tree", "ui_tree", "snapshot", "frame", "screenshot", "logs", "events", "state", "state/roots", "clock", "proc":
			// GET requests never execute operations from a request body.
			raw, _ = json.Marshal(object{"app_id": query.Get("app_id")})
			result, err = a.call(method, raw, epoch, since)
		default:
			status = http.StatusMethodNotAllowed
		}
	case http.MethodPost:
		if method == "record/start" || method == "record/stop" {
			result, err = a.rec.control(method == "record/start")
		} else if method == "rpc" || method == "__clivm/rpc" {
			result = a.rpc(raw)
		} else {
			result, err = a.call(method, raw, epoch, since)
		}
	default:
		status = http.StatusMethodNotAllowed
	}
	if err != nil {
		status = 400
		if errors.Is(err, unsupported) {
			status = 404
		}
		result = object{"error": err.Error()}
	}
	data, isPNG := result.([]byte)
	mime := "application/json"
	if isPNG && method == "screenshot" {
		mime = "image/png"
	} else {
		data, err = json.Marshal(result)
		if err != nil {
			return
		}
	}
	resp := http.Response{ProtoMajor: 1, ProtoMinor: 1, StatusCode: status, Close: true, Header: http.Header{"Content-Type": {mime}},
		Body: io.NopCloser(bytes.NewReader(data)), ContentLength: int64(len(data))}
	resp.Write(c)
}

func (a *app) serve(l net.Listener) error {
	if a.lab != nil {
		stop := make(chan struct{})
		defer close(stop)
		go a.display(stop)
	}
	for {
		c, err := l.Accept()
		if err != nil {
			return err
		}
		go a.handle(c)
	}
}

func main() {
	addr := os.Getenv("CLIVM_GUEST_LISTEN")
	if addr == "" {
		addr = ":7733"
	}
	listen := flag.String("listen", addr, "guest control address")
	path := flag.String("state", "/var/lib/clivm-demo/state.json", "writable demo record")
	profile := flag.String("profile", guestProfile(os.Getenv("CLIVM_GUEST_PROFILE"), systemFile("/proc/cmdline")), "desktop or mobile")
	flag.Parse()
	a, err := newApp(*path, *profile)
	if err != nil {
		log.Fatal(err)
	}
	if runtime.GOOS == "linux" {
		if fb, e := openFramebuffer(); e == nil {
			a.fb, a.fbSize = fb, fb.size
			log.Printf("framebuffer %v, %d bpp", fb.size, fb.bpp)
		} else {
			log.Printf("no framebuffer: %v", e)
		}
	}
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("CLIVM_GUEST_READY", l.Addr(), a.hostname, a.path, "uptime", systemFile("/proc/uptime"))
	log.Fatal(a.serve(l))
}
