package evidence

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

type StackStatus string

const (
	Pending        StackStatus = "pending"
	Symbolicated   StackStatus = "symbolicated"
	Unsymbolicated StackStatus = "unsymbolicated"
)

type StackSummary struct {
	Stack     StackStatus `json:"stack"`
	TopFrames []string    `json:"top_frames"`
}

// Symbolicate sends pending immediately and one final summary. Callers may
// abandon the channel without blocking the worker.
func Symbolicate(ctx context.Context, raw, symbols string) <-chan StackSummary {
	ch := make(chan StackSummary, 2)
	ch <- StackSummary{Stack: Pending}
	go func() {
		defer close(ch)
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		frames := parseFrames(raw)
		result := StackSummary{Stack: Unsymbolicated}
		for _, f := range frames {
			result.TopFrames = append(result.TopFrames, f.text)
		}
		if runtime.GOOS == "darwin" && symbols != "" && ctx.Err() == nil {
			if binary := symbolFile(symbols); binary != "" {
				resolve(ctx, binary, frames, &result)
			}
		}
		ch <- result
	}()
	return ch
}

func symbolFile(path string) string {
	st, err := os.Stat(path)
	if err != nil {
		return ""
	}
	if st.Mode().IsRegular() {
		return path
	}
	dir := filepath.Join(path, "Contents", "Resources", "DWARF")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() {
			return filepath.Join(dir, entry.Name())
		}
	}
	return ""
}

type frame struct{ text, module, address, load string }

var (
	appleFrame    = regexp.MustCompile(`^(?:[0-9]+\s+)?(?:(.+?)\s+)?(0x[0-9a-fA-F]+)\b(?:\s+(0x[0-9a-fA-F]+)\s+\+.*|\s+.*)?$`)
	framePrefix   = regexp.MustCompile(`^(?:#?\d+\s+|at |Caused by: |.*\(.*\)$)`)
	crashedThread = regexp.MustCompile(`(?im)^thread \d+ crashed[^\n]*\n`)
)

func parseFrames(raw string) []frame {
	if match := crashedThread.FindStringIndex(raw); match != nil {
		raw = raw[match[1]:]
	}
	var frames, fallback []frame
	for line := range strings.SplitSeq(raw, "\n") {
		text := strings.Join(strings.Fields(line), " ")
		if text == "" || strings.HasPrefix(text, "Thread ") {
			if len(frames) > 0 {
				break
			}
			continue
		}
		f := frame{text: text}
		if m := appleFrame.FindStringSubmatch(text); m != nil {
			f.module, f.address, f.load = m[1], m[2], m[3]
		} else if !framePrefix.MatchString(text) {
			if len(fallback) < 8 {
				fallback = append(fallback, f)
			}
			continue
		}
		frames = append(frames, f)
		if len(frames) == 8 {
			break
		}
	}
	if len(frames) == 0 {
		return fallback
	}
	return frames
}

func resolve(ctx context.Context, binary string, frames []frame, result *StackSummary) {
	var addresses []string
	var indices []int
	var load string
	for i, f := range frames {
		if f.address == "" || f.module != "" && filepath.Base(binary) != f.module {
			continue
		}
		if f.load != "" {
			load = f.load
		}
		addresses = append(addresses, f.address)
		indices = append(indices, i)
	}
	if len(addresses) == 0 {
		return
	}
	args := []string{"-o", binary}
	if load != "" {
		args = append(args, "-l", load)
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/atos", append(args, addresses...)...)
	cmd.WaitDelay = 100 * time.Millisecond
	out, err := cmd.Output()
	if err != nil {
		return
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != len(indices) {
		return
	}
	for i, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "0x") || strings.HasPrefix(line, "???") {
			continue
		}
		result.TopFrames[indices[i]] = line
		result.Stack = Symbolicated
	}
}
