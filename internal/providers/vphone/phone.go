package vphone

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"clivm/internal/adapters/apple"
)

// phone is one machine in the library.
type phone struct {
	r      *Provider
	name   string
	device *apple.Phone

	// ops makes boots, stops and the end follow one another.
	ops     sync.Mutex
	removed bool

	mu   sync.Mutex
	proc *process
}

func (i *phone) dir() string    { return filepath.Join(i.r.library(), i.name) }
func (i *phone) socket() string { return filepath.Join(i.dir(), "vphone.sock") }

// process is a running "vphone-cli vm launch", which ends with its machine.
type process struct {
	cmd  *exec.Cmd
	out  tail
	done chan struct{} // closed when it has ended
}

func (i *phone) current() *process {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.proc
}

// boot starts the machine and waits for the daemon in its guest.
func (i *phone) boot(ctx context.Context) error {
	i.ops.Lock()
	defer i.ops.Unlock()
	if i.removed {
		return errors.New("the session has ended")
	}
	select {
	case i.r.boots <- struct{}{}:
		defer func() { <-i.r.boots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	ctx, cancel := context.WithTimeout(ctx, i.r.BootTimeout)
	defer cancel()
	proc := &process{cmd: i.r.command(context.Background(), "vm", "launch", i.name, "--headless"), done: make(chan struct{})}
	proc.cmd.Stdout, proc.cmd.Stderr = &proc.out, &proc.out
	ownGroup(proc.cmd)
	if err := proc.cmd.Start(); err != nil {
		return err
	}
	i.mu.Lock()
	i.proc = proc
	i.mu.Unlock()
	go func() {
		proc.cmd.Wait()
		close(proc.done)
	}()
	for {
		// The machine answers for its guest only once that has started.
		if apple.PhoneSocket(i.socket()).Send(ctx, map[string]any{"t": "ping"}, nil) == nil {
			return nil
		}
		var err error
		select {
		case <-proc.done:
			err = errors.New("the virtual iPhone ended while it started")
		case <-ctx.Done():
			err = fmt.Errorf("the virtual iPhone did not start: %w", ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
		if err == nil && proc.out.panicked() {
			err = errors.New("the kernel of the virtual iPhone panicked")
		}
		if err != nil {
			return errors.Join(fmt.Errorf("%w: %s", err, proc.out.last(600)), i.kill(context.WithoutCancel(ctx)))
		}
	}
}

// explain adds why the machine ended, if it has, to an error of its guest.
func (i *phone) explain(err error) error {
	proc := i.current()
	if err == nil || proc == nil {
		return err
	}
	select {
	case <-proc.done:
		return fmt.Errorf("the virtual iPhone has ended: %w: %s", err, proc.out.last(600))
	default:
		if proc.out.panicked() {
			return fmt.Errorf("the kernel of the virtual iPhone panicked: %w", err)
		}
		return err
	}
}

// shutdown ends the guest as its power switch would, so that its disk is
// complete.
func (i *phone) shutdown(ctx context.Context) error {
	i.ops.Lock()
	defer i.ops.Unlock()
	if i.removed {
		return errors.New("the session has ended")
	}
	if err := i.r.run(ctx, "vm", "stop", i.name); err != nil {
		return err
	}
	if proc := i.current(); proc != nil {
		select {
		case <-proc.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// kill ends the machine without its guest's consent. Hold ops.
func (i *phone) kill(ctx context.Context) error {
	proc := i.current()
	if proc == nil {
		return nil
	}
	select {
	case <-proc.done:
		return nil
	default:
	}
	// The machine is a child in a group of its own, and vphone-cli ends
	// with it.
	if err := killChildren(proc.cmd.Process.Pid); err == nil {
		select {
		case <-proc.done:
			return nil
		case <-time.After(3 * time.Second):
		}
	}
	err := i.r.run(ctx, "vm", "stop", i.name)
	select {
	case <-proc.done:
		return nil
	case <-time.After(5 * time.Second):
		return cmp.Or(err, errors.New("the virtual iPhone does not end"))
	}
}

// remove ends the machine and deletes it. Nothing in it is worth a clean
// shutdown.
func (i *phone) remove(ctx context.Context) error {
	i.ops.Lock()
	defer i.ops.Unlock()
	if i.removed {
		return nil
	}
	if _, err := os.Lstat(i.dir()); errors.Is(err, os.ErrNotExist) {
		i.removed = true
		return nil
	}
	if i.current() != nil {
		if err := i.kill(ctx); err != nil {
			return err
		}
	} else if _, err := os.Lstat(i.socket()); err == nil {
		// A machine that an earlier daemon has left may still run.
		if err := i.r.run(ctx, "vm", "stop", i.name); err != nil {
			return err
		}
	}
	if err := i.r.run(ctx, "vm", "delete", i.name, "--force"); err != nil {
		return err
	}
	i.removed = true
	return nil
}

// tail keeps the end of what a machine prints, which includes the log of its
// kernel.
type tail struct {
	mu    sync.Mutex
	data  []byte
	panic bool
}

const tailSize = 64 << 10

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	from := max(0, len(t.data)-16)
	t.data = append(t.data, b...)
	t.panic = t.panic || bytes.Contains(t.data[from:], []byte("panic(cpu "))
	if len(t.data) > 2*tailSize {
		t.data = append(t.data[:0], t.data[len(t.data)-tailSize:]...)
	}
	return len(b), nil
}

func (t *tail) panicked() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.panic
}

func (t *tail) last(n int) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.ToValidUTF8(string(bytes.TrimSpace(t.data[max(0, len(t.data)-n):])), "")
}
