package apple

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"clivm/internal/evidence"
	p "clivm/internal/protocol"
)

const crashWindow = 5 * time.Minute

type crashReport struct {
	key     [32]byte
	at      time.Time
	summary string
}

// crashHistory tells new reports from those that were seen before.
type crashHistory struct {
	mu   sync.Mutex
	seq  uint64
	seen map[[32]byte]time.Time
}

// events deduplicates reports and advances the cursor. The executor retains
// event history; only fingerprints for the overlapping report and log windows
// are kept, including across epoch changes.
func (h *crashHistory) events(reports []crashReport, epoch, since uint64) ([]p.ObservedEvent, uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	for key, expires := range h.seen {
		if now.After(expires) {
			delete(h.seen, key)
		}
	}
	h.seq = max(h.seq, since)
	var events []p.ObservedEvent
	for _, report := range reports {
		if _, seen := h.seen[report.key]; seen {
			continue
		}
		if h.seen == nil {
			h.seen = make(map[[32]byte]time.Time)
		}
		h.seen[report.key] = now.Add(crashWindow)
		h.seq++
		events = append(events, p.ObservedEvent{
			Seq: h.seq, Epoch: epoch, Timestamp: report.at,
			Category: "crash", Severity: "error", Attribution: p.AttrDirect,
			Summary: report.summary,
		})
	}
	return events, h.seq
}

func (s *Simulator) recentCrashes(ctx context.Context) []crashReport {
	pid := s.pid.Load()
	if ctx.Err() != nil || (s.AppID == "" && pid == 0) {
		return nil
	}
	dir := s.DiagnosticReportsDir
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		dir = filepath.Join(home, "Library", "Logs", "DiagnosticReports")
	}
	cutoff := time.Now().Add(-crashWindow)
	entries, _ := os.ReadDir(dir)
	var files []os.FileInfo
	for _, entry := range entries {
		if ctx.Err() != nil {
			return nil
		}
		ext := filepath.Ext(entry.Name())
		if ext != ".ips" && ext != ".crash" {
			continue
		}
		info, err := entry.Info()
		if err == nil && info.Mode().IsRegular() && !info.ModTime().Before(cutoff) {
			files = append(files, info)
		}
	}
	slices.SortStableFunc(files, func(a, b os.FileInfo) int {
		return b.ModTime().Compare(a.ModTime())
	})
	var reports []crashReport
	for _, file := range files[:min(len(files), 20)] {
		if ctx.Err() != nil {
			break
		}
		path := filepath.Join(dir, file.Name())
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		var summary string
		if filepath.Ext(path) == ".ips" {
			summary = ipsSummary(io.LimitReader(f, 4<<20), s.AppID, pid)
		} else {
			summary = textCrashSummary(io.LimitReader(f, 64<<10), s.AppID, pid)
		}
		f.Close()
		if summary = cleanCrashSummary(summary); summary != "" {
			reports = append(reports, crashReport{
				key: sha256.Sum256([]byte(file.Name() + "\x00" + summary)),
				at:  file.ModTime(), summary: summary,
			})
		}
	}
	// The launch health check reads the last event for its summary.
	slices.Reverse(reports)
	return reports
}

func ipsSummary(r io.Reader, app string, pid int64) string {
	summary, _ := readIPS(r, app, pid)
	return summary
}

// readIPS returns what a report says about the app or process, and the ID of
// the process that crashed.
func readIPS(r io.Reader, app string, pid int64) (string, int64) {
	var report struct {
		BundleID    string
		BundleInfo  struct{ CFBundleIdentifier string }
		PID         int64
		Exception   struct{ Type, Signal, Subtype, Message string }
		Termination struct {
			Namespace, Indicator string
			Code                 json.Number
			Reasons, Details     []string
		}
		FaultingThread *int
		ASI            any
	}
	// An IPS file can have a separate one-line JSON metadata object.
	dec := json.NewDecoder(r)
	if dec.Decode(&report) != nil {
		return "", 0
	}
	if err := dec.Decode(&report); err != nil && err != io.EOF {
		return "", 0
	}
	matchesApp := app != "" && (report.BundleID == app || report.BundleInfo.CFBundleIdentifier == app)
	matchesPID := pid > 0 && report.PID == pid
	if !matchesApp && !matchesPID {
		return "", 0
	}
	ex, term := report.Exception, report.Termination
	parts := []string{ex.Type, ex.Signal, ex.Subtype, ex.Message, term.Namespace, term.Code.String(), term.Indicator}
	if report.FaultingThread != nil {
		parts = append(parts, fmt.Sprintf("faulting thread %d", *report.FaultingThread))
	}
	parts = appendCrashMessages(parts, report.ASI)
	parts = append(parts, term.Reasons...)
	parts = append(parts, term.Details...)
	return strings.Join(parts, " "), report.PID
}

// ASI normally groups message arrays by image. Accept individual messages
// too, without including image paths or allowing a non-string to hide a crash.
func appendCrashMessages(parts []string, value any) []string {
	switch v := value.(type) {
	case string:
		parts = append(parts, v)
	case []any:
		for _, message := range v {
			parts = appendCrashMessages(parts, message)
		}
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			parts = appendCrashMessages(parts, v[key])
		}
	}
	return parts
}

func textCrashSummary(r io.Reader, app string, pid int64) string {
	data, err := io.ReadAll(r)
	if err != nil {
		return ""
	}
	var parts []string
	var matched, inASI bool
	pidText := strconv.FormatInt(pid, 10)
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Thread ") || strings.HasPrefix(line, "Binary Images:") || strings.HasPrefix(line, "Last Exception Backtrace:") {
			break
		}
		if line == "" {
			inASI = false
			continue
		}
		key, value, _ := strings.Cut(line, ":")
		value = strings.TrimSpace(value)
		switch key {
		case "Process":
			matched = matched || (pid > 0 && strings.HasSuffix(value, "["+pidText+"]"))
		case "PID":
			matched = matched || (pid > 0 && value == pidText)
		case "Identifier":
			matched = matched || (app != "" && value == app)
		case "Exception Type", "Exception Codes", "Termination Reason", "Termination Description", "Crashed Thread", "Triggered by Thread":
			parts = append(parts, line)
		case "Application Specific Information":
			inASI = true
			parts = append(parts, value)
		default:
			if inASI {
				parts = append(parts, line)
			}
		}
	}
	if !matched {
		return ""
	}
	return strings.Join(parts, " ")
}

// A signal exit is logged before ReportCrash writes the report, such as
// "Process exited: <RBSProcessExitContext| ... domain:signal(2) code:SIGABRT(6)>>".
var crashSignal = regexp.MustCompile(`(?i)fatal|crash|exception|keychain|abort|terminated|errSec|Process exited: <RBSProcessExitContext\|.*domain:signal\(`)

// A stop through simctl terminate, as in a hot deploy or a reset, logs
// "terminated" and a Force Quit exception code. RunningBoard logs the
// "terminated process" line for every exit, so it does not indicate a crash.
var hostStop = regexp.MustCompile(`Termination requested by simulator host|code:force-quit\(|Removing assertions for terminated process|\(clientTerminated\)`)

func (s *Simulator) scanCrashLogs(ctx context.Context) ([]crashReport, bool) {
	logCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	predicate := fmt.Sprintf("eventMessage CONTAINS[c] %q OR processImagePath CONTAINS[c] %q", s.AppID, s.AppID)
	out, err := s.Run.Simctl(logCtx, "spawn", s.UDID, "log", "show", "--last", "30s", "--style", "compact", "--predicate", predicate)
	if err != nil {
		return nil, false
	}
	var reports []crashReport
	for line := range strings.Lines(string(out)) {
		line = strings.TrimSpace(line)
		if crashSignal.MatchString(line) && !hostStop.MatchString(line) {
			reports = append(reports, crashReport{
				key: sha256.Sum256([]byte(line)), at: time.Now(), summary: cleanCrashSummary(line),
			})
		}
	}
	return reports, true
}

func cleanCrashSummary(text string) string {
	fields := strings.FieldsFunc(text, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) })
	summary := []rune(string(evidence.Redact([]byte(strings.Join(fields, " ")))))
	return string(summary[:min(len(summary), 500)])
}
