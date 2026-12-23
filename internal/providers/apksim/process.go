package apksim

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	adapter "clivm/internal/adapters/apksim"
)

const (
	maxLog = 8 << 20
	// The first launch of all builds apksim's caches.
	launchTimeout = 2 * time.Minute
)

// instance is one session. It implements adapter.App.
type instance struct {
	binary, state, dir, token, slot string
	adapter                         *adapter.Adapter

	// ops makes launches, stops and the end follow one another.
	ops   sync.Mutex
	ended bool

	mu       sync.Mutex
	proc     *process
	launches int
}

func (i *instance) tokenFile() string { return filepath.Join(i.dir, "token") }
func (i *instance) Dir() string       { return i.dir }

func (i *instance) current() (*process, int) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.proc, i.launches
}

func (i *instance) State() adapter.State {
	proc, launches := i.current()
	if proc == nil {
		return adapter.State{}
	}
	return proc.state(launches)
}

func (i *instance) Launch(ctx context.Context, apk string) error {
	i.ops.Lock()
	defer i.ops.Unlock()
	if i.ended {
		return errors.New("the session has ended")
	}
	if err := i.stop(ctx, true); err != nil {
		return err
	}
	cmd := exec.Command(i.binary, "--no-defaults", "--headless", "--control", "auto",
		"--control-token-file", i.tokenFile(), "--data-slots", i.slot, apk)
	cmd.Dir = i.dir
	// Settings of the user's own apksim must not reach a session.
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "APKSIM_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	// A standby and the compilation of this APK would outlive the session.
	cmd.Env = append(cmd.Env, "APKSIM_HOME="+i.state, "APKSIM_OWNER=clivm", "APKSIM_NO_CORE=1", "APKSIM_STANDBY=0", "APKSIM_STANDBY_REFILL=0",
		"APKSIM_APK_AOT=0")
	ownGroup(cmd)
	proc, err := start(cmd, filepath.Join(i.dir, "apksim.log"))
	if err != nil {
		return err
	}
	i.mu.Lock()
	i.proc = proc
	i.launches++
	i.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, launchTimeout)
	defer cancel()
	select {
	case <-proc.drawn:
		return nil
	case <-proc.done:
		return proc.failure("the app ended before its first picture")
	case <-ctx.Done():
		return errors.Join(proc.failure("the app drew no picture"), ctx.Err(), i.stop(context.WithoutCancel(ctx), false))
	}
}

func (i *instance) Command(ctx context.Context, command string) (string, error) {
	proc, _ := i.current()
	if proc == nil {
		return "", errors.New("no app has been started")
	}
	s := proc.state(0)
	if !s.Running {
		return "", proc.failure("the app has ended")
	}
	proc.mu.Lock()
	port := proc.port
	proc.mu.Unlock()
	reply, err := adapter.Send(ctx, port, i.token, command)
	if err != nil && ctx.Err() == nil {
		// The end of the process says more than a lost connection.
		select {
		case <-proc.done:
			return "", proc.failure("the app has ended")
		case <-time.After(200 * time.Millisecond):
		}
	}
	return reply, err
}

func (i *instance) Stop(ctx context.Context) error {
	i.ops.Lock()
	defer i.ops.Unlock()
	return i.stop(ctx, true)
}

// stop asks the app to end, as closing its window would, and then insists. An
// app whose data goes away next is ended at once, as asking takes seconds.
func (i *instance) stop(ctx context.Context, ask bool) error {
	proc, _ := i.current()
	if proc == nil {
		return nil
	}
	proc.mu.Lock()
	proc.stopping = true
	port := proc.port
	proc.mu.Unlock()
	steps := []struct {
		do   func()
		wait time.Duration
	}{
		{func() {
			if port != 0 {
				ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				adapter.Send(ctx, port, i.token, "quit") // it ends the connection too
			}
		}, 3 * time.Second},
		{func() { signalGroup(proc.cmd, false) }, 3 * time.Second},
		{func() { signalGroup(proc.cmd, true) }, 5 * time.Second},
	}
	if !ask {
		steps = steps[2:]
	} else if port == 0 {
		steps = steps[1:]
	}
	for _, step := range steps {
		select {
		case <-proc.done:
		default:
			step.do()
			select {
			case <-proc.done:
			case <-time.After(step.wait):
				continue
			}
		}
		// The launcher is gone. Nothing of its group may stay.
		signalGroup(proc.cmd, true)
		return nil
	}
	return fmt.Errorf("apksim (pid %d) does not end", proc.cmd.Process.Pid)
}

func (i *instance) Clear(ctx context.Context) error {
	i.ops.Lock()
	defer i.ops.Unlock()
	if err := i.stop(ctx, false); err != nil {
		return err
	}
	return i.removeData()
}

// removeData removes what apps kept in this session's slot, and only that.
func (i *instance) removeData() error {
	dirs, err := filepath.Glob(filepath.Join(globQuote(i.state), "cache", "data", "*", i.slot+"-*"))
	for _, dir := range dirs {
		err = errors.Join(err, os.RemoveAll(dir))
	}
	return err
}

func globQuote(s string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(s)
}

func (i *instance) destroy(ctx context.Context) error {
	// End a launch that is still waiting, so that this does not wait for it.
	if proc, _ := i.current(); proc != nil {
		select {
		case <-proc.drawn:
		default:
			signalGroup(proc.cmd, false)
		}
	}
	i.ops.Lock()
	defer i.ops.Unlock()
	i.ended = true
	if err := i.stop(ctx, false); err != nil {
		return err
	}
	return errors.Join(i.removeData(), os.RemoveAll(i.dir))
}

// process is one run of apksim. It learns about it from the log.
type process struct {
	cmd   *exec.Cmd
	drawn chan struct{} // closed with the first frame
	done  chan struct{} // closed with the end

	mu       sync.Mutex
	log      *os.File
	written  int
	partial  []byte
	recent   []string // the last lines, for errors
	port     int
	pid      int
	pkg      string
	data     string
	reason   string
	stopping bool
	code     int
}

func start(cmd *exec.Cmd, log string) (*process, error) {
	f, err := os.OpenFile(log, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return nil, err
	}
	proc := &process{cmd: cmd, log: f, drawn: make(chan struct{}), done: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = proc, proc
	// A helper that inherits the pipe must not hold up Wait.
	cmd.WaitDelay = 2 * time.Second
	if err = cmd.Start(); err != nil {
		f.Close()
		return nil, fmt.Errorf("start apksim: %w", err)
	}
	proc.mu.Lock()
	if proc.pid == 0 {
		proc.pid = cmd.Process.Pid
	}
	proc.mu.Unlock()
	go func() {
		cmd.Wait()
		proc.mu.Lock()
		proc.code = cmd.ProcessState.ExitCode()
		f.Close()
		proc.mu.Unlock()
		close(proc.done)
	}()
	return proc, nil
}

var (
	portLine = regexp.MustCompile(`^\[apksim\] control port (\d+)$`)
	slotLine = regexp.MustCompile(`^\[apksim\] data slot (/.+/([A-Za-z0-9_.]+)/c[0-9a-f]{15}-\d+) pid (\d+)$`)
	exitLine = regexp.MustCompile(`^\[apksim\] exit \d+: (.*)$`)
)

// Write receives the output of the process.
func (r *process) Write(data []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if room := maxLog - r.written; room > 0 {
		n, _ := r.log.Write(data[:min(len(data), room)])
		r.written += n
	}
	r.partial = append(r.partial, data...)
	for {
		line, rest, ok := bytes.Cut(r.partial, []byte("\n"))
		if !ok {
			break
		}
		r.line(strings.TrimRight(string(line), "\r"))
		r.partial = rest
	}
	if len(r.partial) > 64<<10 {
		r.partial = nil // no line of apksim's
	}
	return len(data), nil
}

func (r *process) line(line string) {
	if m := portLine.FindStringSubmatch(line); m != nil {
		r.port, _ = strconv.Atoi(m[1])
	} else if m := slotLine.FindStringSubmatch(line); m != nil {
		r.data, r.pkg = m[1], m[2]
		r.pid, _ = strconv.Atoi(m[3])
	} else if m := exitLine.FindStringSubmatch(line); m != nil {
		r.reason = m[1]
	} else if strings.HasPrefix(line, "[apksim] first-frame ") {
		select {
		case <-r.drawn:
		default:
			close(r.drawn)
		}
	}
	// Stack frames push the message they belong to out of sight.
	if s := strings.TrimSpace(line); s != "" && !strings.HasPrefix(s, "at ") && r.reason == "" {
		if r.recent = append(r.recent, fmt.Sprintf("%.300s", s)); len(r.recent) > 12 {
			r.recent = r.recent[1:]
		}
	}
}

func (r *process) state(launches int) adapter.State {
	s := adapter.State{Launches: launches}
	select {
	case <-r.done:
	default:
		s.Running = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s.PID, s.Package, s.DataDir, s.Code, s.Reason = r.pid, r.pkg, r.data, r.code, r.reason
	s.Crashed = !s.Running && !r.stopping && r.code != 0
	return s
}

func (r *process) failure(what string) error {
	s := r.state(0)
	r.mu.Lock()
	defer r.mu.Unlock()
	if !s.Running {
		what += fmt.Sprintf(" (status %d)", s.Code)
	}
	if s.Reason != "" {
		what += ": " + s.Reason
	}
	if len(r.recent) > 0 {
		what += "\nlast output of apksim:\n" + strings.Join(r.recent, "\n")
	}
	return errors.New(what)
}
