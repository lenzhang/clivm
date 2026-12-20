package android

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOutputLogBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "emulator.log")
	l, err := newOutputLog(path)
	if err != nil {
		t.Fatal(err)
	}
	line := bytes.Repeat([]byte("x"), 1023)
	line = append(line, '\n')
	for range 1536 {
		if n, err := l.Write(line); err != nil || n != len(line) {
			t.Fatal(n, err)
		}
	}
	for i := range 30 {
		fmt.Fprintf(l, "line %d\n", i)
	}
	if _, err = l.Write([]byte("FATAL | last words\n")); err != nil {
		t.Fatal(err)
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	// Output after Close only reaches the in-memory tail.
	if _, err = l.Write([]byte("after close\n")); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() > maxLogBytes+100 || info.Size() < maxLogBytes {
		t.Fatal(info, err)
	}
	tail := l.tail()
	lines := strings.Split(tail, "\n")
	if len(lines) != maxTailLines || lines[0] != "    line 12" || !strings.HasSuffix(tail, "    FATAL | last words\n    after close") {
		t.Fatal(tail)
	}
	// One huge line is cut to the in-memory bound.
	l.Write(bytes.Repeat([]byte("y"), 3*maxTailBytes))
	if tail = l.tail(); len(tail) != 4+maxTailBytes || strings.Contains(tail, "\n") {
		t.Fatal(len(tail))
	}
}

func TestExitStatusZero(t *testing.T) {
	l, err := newOutputLog(filepath.Join(t.TempDir(), "emulator.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	e := &emulator{out: l, done: make(chan struct{})}
	close(e.done)
	if err := e.exitError(); err == nil || !strings.HasPrefix(err.Error(), "emulator exited with status 0") || strings.Contains(err.Error(), "\n    ") {
		t.Fatal(err)
	}
	l.Write([]byte("emulator: -help-all\n"))
	e.err = errors.New("signal: killed")
	if err := e.exitError(); err == nil || !errors.Is(err, e.err) || !strings.HasSuffix(err.Error(), "emulator.log\n    emulator: -help-all") {
		t.Fatal(err)
	}
}
