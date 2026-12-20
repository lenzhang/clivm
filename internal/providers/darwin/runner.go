package darwin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"clivm/internal/adapters/apple"
)

// GuestHelperPort is the vsock port the guest helper serves HTTP on.
const GuestHelperPort = 7733

// Bundle files, as clivm-vz-runner install writes them.
const (
	BundleDisk     = "Disk.img"
	BundleAux      = "Aux.img"
	BundleModel    = "HardwareModel.bin"
	BundleIdentity = "MachineIdentifier.bin"
	// BundleMAC holds the network MAC address the bundle last ran with. A
	// saved state restores only into the same configuration, MAC included.
	BundleMAC = "MACAddress"
)

// IsVZBundle reports whether dir holds a powered-off VZ macOS machine.
func IsVZBundle(dir string) bool {
	for _, name := range []string{BundleDisk, BundleAux, BundleModel, BundleIdentity} {
		if st, err := os.Stat(filepath.Join(dir, name)); err != nil || !st.Mode().IsRegular() {
			return false
		}
	}
	return true
}

// Provisioning creates the first user on a macOS 27 guest's first boot,
// so it never shows Setup Assistant.
type Provisioning struct {
	User, FullName, Password string
	AutoLogin, RemoteLogin   bool
}

// ProcessRunner runs one clivm-vz-runner process for each VM. The runner
// holds the Virtualization.framework entitlement; clivmd does not.
type ProcessRunner struct {
	Binary    string
	CPUs      int
	MemoryMiB int
	// Display is WIDTHxHEIGHT[@PPI]. Points equal pixels below 150 PPI.
	Display string
	// FreshIdentity gives every cold start its own machine identifier.
	FreshIdentity bool
	// StartTimeout bounds how long the runner may take to report running.
	StartTimeout time.Duration
	// LogDir keeps runner.log. The default is the bundle's parent, the
	// instance directory.
	LogDir string

	mu    sync.Mutex
	procs map[string]*runnerProcess
}

var (
	_ VZRestoreRunner  = (*ProcessRunner)(nil)
	_ VZSnapshotRunner = (*ProcessRunner)(nil)
	_ VZPauser         = (*ProcessRunner)(nil)
)

type runnerProcess struct {
	cmd     *exec.Cmd
	sockets string
	control string
	guest   string
	mac     string
	done    chan struct{}
	err     error
	stderr  *tail
}

// NewProcessRunner returns a runner with the defaults clivmd uses, read
// from CLIVM_VZ_CPUS, CLIVM_VZ_MEMORY_MIB and CLIVM_VZ_DISPLAY.
func NewProcessRunner(binary string) *ProcessRunner {
	r := &ProcessRunner{Binary: binary, CPUs: 4, MemoryMiB: 8192, Display: "1440x900@80", FreshIdentity: true, StartTimeout: 2 * time.Minute}
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("CLIVM_VZ_CPUS"))); err == nil && n > 0 {
		r.CPUs = n
	}
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("CLIVM_VZ_MEMORY_MIB"))); err == nil && n >= 4096 {
		r.MemoryMiB = n
	}
	if d := strings.TrimSpace(os.Getenv("CLIVM_VZ_DISPLAY")); d != "" {
		r.Display = d
	}
	return r
}

func (r *ProcessRunner) Start(ctx context.Context, id, bundle string) (apple.GuestBridge, error) {
	return r.StartWithOptions(ctx, id, bundle, VZStartOptions{})
}

func (r *ProcessRunner) StartWithOptions(ctx context.Context, id, bundle string, opts VZStartOptions) (apple.GuestBridge, error) {
	r.mu.Lock()
	if r.procs == nil {
		r.procs = make(map[string]*runnerProcess)
	}
	if r.procs[id] != nil {
		r.mu.Unlock()
		return apple.GuestBridge{}, fmt.Errorf("apple-vz: %s is already running", id)
	}
	// Reserve the ID while starting.
	r.procs[id] = &runnerProcess{done: make(chan struct{})}
	r.mu.Unlock()
	p, err := r.start(ctx, bundle, opts)
	r.mu.Lock()
	if err != nil {
		delete(r.procs, id)
	} else {
		r.procs[id] = p
	}
	r.mu.Unlock()
	if err != nil {
		return apple.GuestBridge{}, err
	}
	guest := p.guest
	return apple.GuestBridge{Dial: func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", guest)
	}}, nil
}

func (r *ProcessRunner) start(ctx context.Context, bundle string, opts VZStartOptions) (*runnerProcess, error) {
	if r.Binary == "" {
		return nil, ErrNoVZRunner
	}
	if !IsVZBundle(bundle) {
		return nil, fmt.Errorf("apple-vz: %s is not a VZ macOS bundle (expected %s, %s, %s and %s)", bundle, BundleDisk, BundleAux, BundleModel, BundleIdentity)
	}
	if r.FreshIdentity && opts.RestoreStatePath == "" {
		if out, err := exec.CommandContext(ctx, r.Binary, "machine-id", "--out", filepath.Join(bundle, BundleIdentity)).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("apple-vz: new machine identifier: %v: %s", err, bytes.TrimSpace(out))
		}
	}
	// sockaddr_un.sun_path has only 104 bytes on Darwin.
	sockets, err := os.MkdirTemp("", "vz")
	if err != nil {
		return nil, err
	}
	p := &runnerProcess{sockets: sockets, control: filepath.Join(sockets, "c.sock"), guest: filepath.Join(sockets, "g.sock"),
		done: make(chan struct{}), stderr: &tail{limit: 16 << 10}}
	args := []string{"run", "--bundle", bundle, "--cpus", strconv.Itoa(r.CPUs), "--memory-mib", strconv.Itoa(r.MemoryMiB),
		"--control-sock", p.control, "--guest-sock", p.guest, "--guest-port", strconv.Itoa(GuestHelperPort)}
	if r.Display != "" {
		args = append(args, "--display", r.Display)
	}
	args = append(args, opts.Args()...)
	if opts.RestoreStatePath != "" {
		if mac, err := os.ReadFile(filepath.Join(bundle, BundleMAC)); err == nil && len(bytes.TrimSpace(mac)) > 0 {
			args = append(args, "--mac", string(bytes.TrimSpace(mac)))
		}
	}
	secret := filepath.Join(sockets, "password")
	if v := opts.Provision; v != nil {
		if err := os.WriteFile(secret, []byte(v.Password), 0600); err != nil {
			os.RemoveAll(sockets)
			return nil, err
		}
		args = append(args, "--provision-user", v.User, "--provision-full-name", firstNonEmpty(v.FullName, v.User),
			"--provision-password-file", secret, "--provision-autologin", strconv.FormatBool(v.AutoLogin),
			"--provision-ssh", strconv.FormatBool(v.RemoteLogin))
	}
	// The runner outlives this request: it stops with Stop, not ctx.
	cmd := exec.Command(r.Binary, args...)
	cmd.Stderr = p.stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		os.RemoveAll(sockets)
		return nil, err
	}
	// Keep the runner's own errors next to the bundle for diagnosis. The
	// file stays open until the runner exits.
	logDir := r.LogDir
	if logDir == "" {
		logDir = filepath.Dir(bundle)
	}
	_ = os.MkdirAll(logDir, 0700)
	logFile, _ := os.OpenFile(filepath.Join(logDir, "runner.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if logFile != nil {
		cmd.Stderr = io.MultiWriter(p.stderr, logFile)
	}
	if err := cmd.Start(); err != nil {
		if logFile != nil {
			logFile.Close()
		}
		os.RemoveAll(sockets)
		return nil, fmt.Errorf("apple-vz: start %s: %w", r.Binary, err)
	}
	p.cmd = cmd
	running := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			var event struct{ Event, MAC string }
			if json.Unmarshal(scanner.Bytes(), &event) == nil && event.Event == "running" {
				select {
				case running <- event.MAC:
				default:
				}
			}
		}
	}()
	go func() {
		p.err = cmd.Wait()
		if logFile != nil {
			logFile.Close()
		}
		close(p.done)
	}()
	timeout := r.StartTimeout
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case p.mac = <-running:
		// The runner has read the password by now.
		os.Remove(secret)
		if p.mac != "" {
			// A snapshot clones the bundle, and its restore needs this MAC.
			if err := os.WriteFile(filepath.Join(bundle, BundleMAC), []byte(p.mac+"\n"), 0600); err != nil {
				r.kill(p)
				return nil, fmt.Errorf("apple-vz: record the VM's MAC address: %w", err)
			}
		}
		return p, nil
	case <-p.done:
		os.RemoveAll(sockets)
		hint := ""
		if opts.RestoreStatePath != "" && strings.Contains(p.stderr.suffix(), "failed to restore") {
			// Another daemon may run the same snapshot.
			hint = "\n  " + snapshotOneCopy + ": end any session that runs this snapshot. If none does, save the snapshot again"
		}
		return nil, fmt.Errorf("apple-vz: clivm-vz-runner exited before the VM ran: %v%s%s", p.err, p.stderr.suffix(), hint)
	case <-ctx.Done():
		err = ctx.Err()
	case <-timer.C:
		err = fmt.Errorf("apple-vz: the VM did not start within %s", timeout)
	}
	r.kill(p)
	return nil, fmt.Errorf("%w%s", err, p.stderr.suffix())
}

func (r *ProcessRunner) kill(p *runnerProcess) {
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
		<-p.done
	}
	os.RemoveAll(p.sockets)
}

func (r *ProcessRunner) process(id string) (*runnerProcess, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.procs[id]
	if p == nil || p.cmd == nil {
		return nil, fmt.Errorf("apple-vz: %s is not running", id)
	}
	select {
	case <-p.done:
		return nil, fmt.Errorf("apple-vz: the runner for %s exited: %v%s", id, p.err, p.stderr.suffix())
	default:
	}
	return p, nil
}

// RunnerReply is one reply on the runner's control socket.
type RunnerReply struct {
	OK     bool   `json:"ok"`
	State  string `json:"state"`
	Error  string `json:"error"`
	MAC    string `json:"mac"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

func (r *ProcessRunner) control(ctx context.Context, id string, request map[string]string) (RunnerReply, error) {
	var reply RunnerReply
	p, err := r.process(id)
	if err != nil {
		return reply, err
	}
	if _, ok := ctx.Deadline(); !ok {
		// A runner that stops answering must not hang the session.
		limit := 30 * time.Second
		switch request["command"] {
		case "save-state":
			limit = 10 * time.Minute
		case "stop", "pause", "resume":
			limit = 2 * time.Minute
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, limit)
		defer cancel()
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", p.control)
	if err != nil {
		return reply, fmt.Errorf("apple-vz: control socket: %w", err)
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()
	line, _ := json.Marshal(request)
	if _, err := conn.Write(append(line, '\n')); err != nil {
		return reply, err
	}
	data, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		if ctx.Err() != nil {
			return reply, ctx.Err()
		}
		return reply, fmt.Errorf("apple-vz: no reply to %s: %w", request["command"], err)
	}
	if err := json.Unmarshal(data, &reply); err != nil {
		return reply, err
	}
	if !reply.OK {
		return reply, fmt.Errorf("apple-vz: %s: %s", request["command"], reply.Error)
	}
	return reply, nil
}

// Status returns the VM state and its network MAC address.
func (r *ProcessRunner) Status(ctx context.Context, id string) (RunnerReply, error) {
	return r.control(ctx, id, map[string]string{"command": "status"})
}

func (r *ProcessRunner) Pause(ctx context.Context, id string) error {
	_, err := r.control(ctx, id, map[string]string{"command": "pause"})
	return err
}

func (r *ProcessRunner) Resume(ctx context.Context, id string) error {
	_, err := r.control(ctx, id, map[string]string{"command": "resume"})
	return err
}

// SaveSnapshot pauses the VM and saves its memory. It stays paused.
func (r *ProcessRunner) SaveSnapshot(ctx context.Context, id, statePath string) error {
	_, err := r.control(ctx, id, map[string]string{"command": "save-state", "path": statePath})
	return err
}

// Stop powers the VM off and waits for its runner to exit.
func (r *ProcessRunner) Stop(ctx context.Context, id string) error {
	r.mu.Lock()
	p := r.procs[id]
	r.mu.Unlock()
	if p == nil || p.cmd == nil {
		return nil
	}
	return r.finish(ctx, id, p, map[string]string{"command": "stop"}, 20*time.Second)
}

// Shutdown asks the guest to shut down, as its power button would, and
// waits up to limit for the VM to stop before forcing it.
func (r *ProcessRunner) Shutdown(ctx context.Context, id string, limit time.Duration) error {
	r.mu.Lock()
	p := r.procs[id]
	r.mu.Unlock()
	if p == nil || p.cmd == nil {
		return nil
	}
	return r.finish(ctx, id, p, map[string]string{"command": "request-stop"}, limit)
}

// Wait returns when the VM stops by itself, for example after the guest
// shut down.
func (r *ProcessRunner) Wait(ctx context.Context, id string) error {
	r.mu.Lock()
	p := r.procs[id]
	r.mu.Unlock()
	if p == nil || p.cmd == nil {
		return nil
	}
	select {
	case <-p.done:
		r.forget(id, p)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *ProcessRunner) finish(ctx context.Context, id string, p *runnerProcess, request map[string]string, limit time.Duration) error {
	if request != nil {
		_, _ = r.control(ctx, id, request)
	}
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-p.done:
	case <-timer.C:
		r.kill(p)
	case <-ctx.Done():
		r.kill(p)
	}
	r.forget(id, p)
	return nil
}

func (r *ProcessRunner) forget(id string, p *runnerProcess) {
	os.RemoveAll(p.sockets)
	r.mu.Lock()
	if r.procs[id] == p {
		delete(r.procs, id)
	}
	r.mu.Unlock()
}

// MAC returns the VM's network MAC address.
func (r *ProcessRunner) MAC(id string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p := r.procs[id]; p != nil {
		return p.mac
	}
	return ""
}

// tail keeps the last bytes a process wrote.
type tail struct {
	mu    sync.Mutex
	limit int
	buf   []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.limit {
		t.buf = t.buf[len(t.buf)-t.limit:]
	}
	return len(p), nil
}

func (t *tail) suffix() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	text := strings.TrimSpace(string(t.buf))
	var reply struct{ Error string }
	if json.Unmarshal([]byte(text), &reply) == nil && reply.Error != "" {
		text = reply.Error
	}
	if text == "" {
		return ""
	}
	return "\n  runner: " + text
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// RunnerProtocol is the clivm-vz-runner command protocol this CLIVM uses.
const RunnerProtocol = 2

// CheckRunner asks clivm-vz-runner for its protocol and whether it holds
// the virtualization entitlement, without which no VM starts.
func CheckRunner(ctx context.Context, binary string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, binary, "version").Output()
	var v struct {
		Protocol    int  `json:"protocol"`
		Entitlement bool `json:"virtualization_entitlement"`
	}
	if err != nil || json.Unmarshal(out, &v) != nil || v.Protocol < RunnerProtocol {
		return fmt.Errorf("apple-vz: %s is older than this CLIVM. Rebuild it with clivm setup --target macos", binary)
	}
	if !v.Entitlement {
		return fmt.Errorf("apple-vz: %s is not signed with com.apple.security.virtualization. Rebuild it with clivm setup --target macos", binary)
	}
	return nil
}
