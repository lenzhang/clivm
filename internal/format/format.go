// Package format renders compact agent observations or lossless JSON.
package format

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	p "clivm/internal/protocol"
)

// A byte ceiling is conservative even for byte-level tokenizers and
// non-ASCII labels. Reserve a byte for the CLI's final newline.
const limit = 499

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n -= 3; n > 0 && !utf8.RuneStart(s[n]); n-- {
	}
	return s[:n] + "…"
}

func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

func modal(m *p.SystemModal) string {
	if m == nil {
		return ""
	}
	return clip(fmt.Sprintf("[%s %s] %s", m.Status, strconv.Quote(clip(m.Title, 48)), clean(m.Message)), 100) + "\n"
}

// Compact bounds a list of human-readable lines to the CLI token budget.
func Compact(lines ...string) string {
	var b strings.Builder
	for i, line := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(clean(line))
		if b.Len() > limit {
			break
		}
	}
	return clip(b.String(), limit)
}

// Render preserves the wire schema in JSON mode.
func Render(v any, asJSON bool) (string, error) {
	if !asJSON {
		switch x := v.(type) {
		case p.SessionInfo:
			return sessionDetail(x), nil
		case []p.SessionInfo:
			if len(x) == 0 {
				return "(none)", nil
			}
			var lines []string
			for _, s := range x {
				lines = append(lines, sessionDetail(s))
			}
			return strings.Join(lines, "\n"), nil
		case p.DeployResponse:
			line := fmt.Sprintf("%s build=%s pid=%d replaced=%t %dms", x.AppID, x.BuildID, x.PID, x.Replaced, x.DurationMS)
			s := x.Session
			s.AppStatus, s.AppCheck = x.AppStatus, x.AppCheck
			s.ArtifactSHA256, s.ArtifactSource = x.ArtifactSHA256, x.ArtifactSource
			return clean(line) + "\n" + sessionDetail(s), nil
		case p.ActionResult:
			return Action(x), nil
		case p.UISnapshot:
			return UI(x), nil
		case p.ScreenshotResponse:
			lines := []string{fmt.Sprintf("PNG %dx%d %s marks=%d", x.Width, x.Height, x.SavedPath, len(x.Marks))}
			for _, m := range x.Marks {
				lines = append(lines, fmt.Sprintf("#%d %s %s %q %s", m.Index, m.Ref, m.Role, m.Name, m.TestID))
			}
			return Compact(lines...), nil
		case p.RecordStartResponse:
			return fmt.Sprintf("Recording at %d fps", x.FPS), nil
		case p.RecordStopResponse:
			lines := []string{fmt.Sprintf("%d frames (%d unique) %dx%d %dms %d bytes", x.Frames, x.UniqueFrames, x.Width, x.Height, x.DurationMS, x.Bytes)}
			if x.MP4Path != "" {
				lines = append(lines, "MP4 "+x.MP4Path)
			} else {
				lines = append(lines, "MP4 unavailable")
			}
			if x.StripPath != "" {
				lines = append(lines, "Strip "+x.StripPath)
			}
			return Compact(lines...), nil
		case p.NetStatusResponse:
			lines := []string{"Proxy " + x.NetProxyURL, "Gateway " + x.NetGatewayURL, fmt.Sprintf("profile=%s mocks=%d recording=%t replaying=%t", x.Profile, x.Mocks, x.Recording, x.Replaying)}
			if x.RuleID != "" {
				lines = append(lines, "Added "+x.RuleID)
			}
			if x.CassettePath != "" {
				lines = append(lines, x.CassettePath)
			}
			return Compact(lines...), nil
		case p.NetTracesResponse:
			lines := []string{fmt.Sprintf("Traces=%d cursor=%d", len(x.Traces), x.Cursor)}
			for _, tr := range x.Traces {
				lines = append(lines, fmt.Sprintf("%d %s %s %d %dms %s %s", tr.Seq, tr.Method, tr.URL, tr.Status, tr.DurationMS, tr.RuleID, tr.Error))
			}
			return Compact(lines...), nil
		case p.ShareReproResponse:
			if x.Steps == 0 {
				return "Recording cleared", nil
			}
			return Compact(fmt.Sprintf("Replay %d steps %s", x.Steps, x.SavedPath)), nil
		case p.WarmSnapshotResponse:
			return Compact(fmt.Sprintf("Saved %s snapshot %s %s", x.Provider, x.Name, x.TemplateDir)), nil
		case p.BatchResult:
			header := fmt.Sprintf("BATCH %d/%d epoch=%d", x.Completed, x.Total, x.Epoch)
			if x.AbortedAt > 0 {
				header += fmt.Sprintf(" aborted_at=%d", x.AbortedAt)
			}
			if len(x.StepResults) == 0 {
				return header, nil
			}
			selected := len(x.StepResults) - 1
			for i, r := range x.StepResults {
				if Failed(r) {
					selected = i
					break
				}
			}
			header += fmt.Sprintf(" step=%d", selected+1)
			if selected < len(x.Sessions) {
				header += " on=" + x.Sessions[selected]
			}
			return clip(header+"\n"+Action(x.StepResults[selected]), limit), nil
		}
	}
	data, err := json.Marshal(v)
	return string(data), err
}

func Failed(r p.ActionResult) bool {
	return r.Execution.Status != p.ExecApplied || r.Assertion.Status == p.AssertFailed || r.Assertion.Status == p.AssertInconclusive
}

func Action(r p.ActionResult) string {
	var lines []string
	add := func(label, value string, n int) {
		if value != "" {
			lines = append(lines, label+" "+clip(clean(value), n))
		}
	}
	if r.UpdatedSubtree != nil && r.UpdatedSubtree.SystemModal != nil {
		lines = append(lines, strings.TrimSuffix(modal(r.UpdatedSubtree.SystemModal), "\n"))
	}
	e, s, a, o := r.Execution, r.Settle, r.Assertion, r.Observation
	add("ACTION", fmt.Sprintf("%s epoch=%d", r.Identity.ActionID, r.Identity.Epoch), 60)
	result := fmt.Sprintf("%s %dms", e.Status, e.DurationMS)
	if e.InputMethod != "" {
		result += " " + string(e.InputMethod)
	}
	if e.Deduplicated {
		result += " dedup"
	}
	add("RESULT", result, 60)
	settle := fmt.Sprintf("%s %dms", s.Status, s.DurationMS)
	if len(s.Pending) > 0 {
		settle += " pending=" + strings.Join(s.Pending, ",")
	}
	add("SETTLE", settle, 56)
	assertion := string(a.Status)
	if a.Expected != "" || a.Actual != "" {
		assertion += fmt.Sprintf(" want=%q got=%q", a.Expected, a.Actual)
	}
	if a.Reason != "" {
		assertion += " " + a.Reason
	}
	add("ASSERT", assertion, 76)
	summaries := map[string]string{"ERRORS": e.Error, "UI": strings.Join(o.UIDiff, "; ")}
	for _, ev := range o.Events {
		key := strings.ToUpper(ev.Category)
		if ev.Severity == "error" || ev.Severity == "fatal" || ev.Category == "crash" {
			key = "ERRORS"
		}
		if summaries[key] == "" {
			summaries[key] = strings.TrimSpace(string(ev.Attribution) + " " + ev.Summary)
			if ev.EvidenceRef != "" {
				summaries[key] += " " + ev.EvidenceRef
			}
		}
	}
	add("ERRORS", summaries["ERRORS"], 68)
	var coverage []string
	for _, k := range slices.Sorted(maps.Keys(o.Coverage)) {
		coverage = append(coverage, k+"="+o.Coverage[k])
	}
	add("COVERAGE", fmt.Sprintf("cursor=%d dropped=%d %s", o.Cursor, o.DroppedEvents, strings.Join(coverage, " ")), 96)
	add("EVIDENCE", strings.Join(r.EvidenceRefs, ","), 52)
	for _, k := range []string{"UI", "NETWORK", "STATE", "PROC", "LOG"} {
		add(k, summaries[k], 64)
	}
	return clip(strings.TrimSpace(strings.Join(lines, "\n")), limit)
}

func node(n p.UINode) string {
	line := fmt.Sprintf("%s %s %q", clip(clean(n.Ref), 24), clip(clean(n.Role), 24), clip(n.Name, 80))
	if !n.Enabled {
		line += " [disabled]"
	}
	if n.Focused {
		line += " [focused]"
	}
	if n.Value != "" {
		line += " value=" + strconv.Quote(clip(n.Value, 40))
	}
	return clip(line, 180)
}

func UI(s p.UISnapshot) string {
	prefix := modal(s.SystemModal)
	header := func(returned int, truncated bool) string {
		return fmt.Sprintf("UI rev=%d nodes=%d/%d truncated=%t epoch=%d", s.Revision, returned, s.TotalNodes, truncated, s.Epoch)
	}
	var body strings.Builder
	truncated := s.Truncated
	remaining := limit - len(prefix) - len(header(max(s.ReturnedNodes, s.TotalNodes), false))
	appendLine := func(line string) bool {
		if len(line)+1 > remaining {
			truncated = true
			return false
		}
		body.WriteString("\n" + line)
		remaining -= len(line) + 1
		return true
	}
	if s.SystemModal != nil {
		for _, n := range s.SystemModal.Actions {
			if !appendLine(node(n)) {
				break
			}
		}
	}
	shown := 0
	var visit func([]p.UINode) bool
	visit = func(nodes []p.UINode) bool {
		for _, n := range nodes {
			if !appendLine(node(n)) {
				return false
			}
			shown++
			if !visit(n.Children) {
				return false
			}
		}
		return true
	}
	returned := s.ReturnedNodes
	if !visit(s.Nodes) || returned == 0 {
		returned = shown
	}
	for _, change := range s.Changes {
		if !appendLine(clip(clean(change), 100)) {
			break
		}
	}
	return clip(prefix+header(returned, truncated)+body.String(), limit)
}
