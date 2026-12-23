package android

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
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

// snapshotRefused returns why the emulator boots although it was told to load a
// snapshot. It returns "" while nothing tells so.
func (l *outputLog) snapshotRefused() string {
	data, err := os.ReadFile(l.path)
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(data)) {
		if _, reason, ok := strings.Cut(line, "starting from scratch. Reason: "); ok {
			return strings.TrimSpace(reason)
		}
		if strings.Contains(line, "ignoring -snapshot option") {
			return "the emulator runs without snapshots (" + strings.TrimSpace(line[strings.Index(line, "ignoring"):]) + ")"
		}
	}
	return ""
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

// bootStep is the readiness check the restore barrier was waiting for.
type bootStep int

const (
	stepDevice   bootStep = iota // adb could not query the device
	stepBoot                     // sys.boot_completed is not 1 yet
	stepPackages                 // pm path android does not answer
)

// bootWait records the restore barrier's readiness probes.
type bootWait struct {
	step   bootStep
	probes int
	// lastErr is the last adb error since the probes reached step.
	lastErr error
}

// timeout explains which readiness step stalled. cause stays wrapped, so
// errors.Is(err, context.DeadlineExceeded) still holds.
func (w bootWait) timeout(serial string, emu *emulator, waited time.Duration, cause error) error {
	var b strings.Builder
	switch w.step {
	case stepDevice:
		fmt.Fprintf(&b, "\n  stalled at: adb could not query %s", serial)
	case stepBoot:
		b.WriteString("\n  stalled at: sys.boot_completed is not 1, Android is still booting")
	case stepPackages:
		b.WriteString("\n  stalled at: boot completed but the package manager does not answer pm path android")
	}
	if w.lastErr != nil {
		fmt.Fprintf(&b, "\n  last error: %v", w.lastErr)
	}
	emu.describe(&b)
	switch w.step {
	case stepDevice:
		b.WriteString("\n  hint: the emulator never came online for adb. Look for acceleration or graphics errors in the emulator log, and check with clivm doctor --target android that adb comes from the same SDK as the emulator")
	case stepBoot:
		b.WriteString("\n  hint: a cold boot with software rendering can take minutes on a slow host. Boot a warm snapshot (CLIVM_ANDROID_SNAPSHOT) or try another renderer, such as CLIVM_ANDROID_GPU=host")
	case stepPackages:
		fmt.Fprintf(&b, "\n  hint: system_server may be restarting. Check adb -s %s logcat -b crash", serial)
	}
	return fmt.Errorf("%s not ready after %s (%d probes): %w%s", serial, waited.Round(100*time.Millisecond), w.probes, cause, b.String())
}
