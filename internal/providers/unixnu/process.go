package unixnu

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// ProcessStarter starts a background process. The context bounds startup only.
type ProcessStarter interface {
	Start(ctx context.Context, dir, binary string, args []string) (Process, error)
}

type Process interface {
	Done() <-chan struct{} // closed after the process has been reaped
	Err() error            // exit error, called only after Done
	Stop() error           // wait for exit, including when already stopped
}

type execStarter struct{}

type child struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

func (execStarter) Start(ctx context.Context, dir, binary string, args []string) (Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	log, err := os.OpenFile(filepath.Join(dir, "runtime.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	cmd := exec.Command(binary, args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, log, log
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &child{cmd: cmd, done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

func (p *child) Done() <-chan struct{} { return p.done }
func (p *child) Err() error            { return p.err }

func (p *child) Stop() error {
	_ = p.cmd.Process.Signal(os.Interrupt)
	select {
	case <-p.done:
	case <-time.After(3 * time.Second):
		if err := p.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return err
		}
		<-p.done
	}
	return nil
}
