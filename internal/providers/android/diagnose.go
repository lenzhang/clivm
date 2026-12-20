package android

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
)

const (
	// maxLogBytes caps emulator.log. Later output is only kept in memory.
	maxLogBytes = 1 << 20
	// maxTailBytes and maxTailLines bound the output quoted in errors.
	maxTailBytes = 4 << 10
	maxTailLines = 20
)

// outputLog writes the start of the emulator's stdout and stderr to a file
// in the instance directory and keeps the most recent output in memory, so
// an error can quote the last lines even after the file stops growing.
type outputLog struct {
	path    string
	mu      sync.Mutex
	f       *os.File
	written int64
	recent  []byte
}

func newOutputLog(path string) (*outputLog, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return nil, err
	}
	return &outputLog{path: path, f: f}, nil
}

// Write never fails, so the emulator never sees a broken pipe because of
// the log.
func (l *outputLog) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f != nil && l.written < maxLogBytes {
		chunk := b[:min(int64(len(b)), maxLogBytes-l.written)]
		n, _ := l.f.Write(chunk)
		l.written += int64(n)
		if l.written >= maxLogBytes {
			fmt.Fprintf(l.f, "\n[clivm: log truncated at %d bytes]\n", maxLogBytes)
		}
	}
	l.recent = append(l.recent, b...)
	if over := len(l.recent) - maxTailBytes; over > 0 {
		l.recent = append(l.recent[:0], l.recent[over:]...)
	}
	return len(b), nil
}

// tail returns the last lines of output, indented for a multi-line error.
func (l *outputLog) tail() string {
	l.mu.Lock()
	text := strings.ToValidUTF8(string(l.recent), "")
	l.mu.Unlock()
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) > maxTailLines {
		lines = lines[len(lines)-maxTailLines:]
	}
	text = strings.TrimSpace(strings.Join(lines, "\n"))
	if text == "" {
		return ""
	}
	return "    " + strings.ReplaceAll(text, "\n", "\n    ")
}

func (l *outputLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}

// emulator is one run of the emulator binary.
type emulator struct {
	cmd  *exec.Cmd
	out  *outputLog
	done chan struct{}
	// err is the cmd.Wait result. Read it only after done is closed.
	err error
}

// describe appends the emulator log location and its last lines.
func (e *emulator) describe(b *strings.Builder) {
	fmt.Fprintf(b, "\n  emulator log: %s", e.out.path)
	if tail := e.out.tail(); tail != "" {
		b.WriteString("\n" + tail)
	}
}

// exitError reports why the emulator stopped before the device was ready.
// The *exec.ExitError stays wrapped.
func (e *emulator) exitError() error {
	<-e.done
	var b strings.Builder
	e.describe(&b)
	if e.err != nil {
		return fmt.Errorf("emulator exited: %w%s", e.err, b.String())
	}
	return errors.New("emulator exited with status 0 before the device was ready" + b.String())
}
