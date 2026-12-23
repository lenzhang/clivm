package format

import (
	"cmp"
	"fmt"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	p "clivm/internal/protocol"
)

func sessionDetail(s p.SessionInfo) string {
	line := fmt.Sprintf("%s %s %s %s epoch=%d owner=%s rev=%d cursor=%d", s.Identity.SessionID, s.Target, s.Provider, s.Phase, s.Identity.Epoch, s.ControlOwner, s.UIRevision, s.EventCursor)
	if s.Name != "" {
		line += " name=" + s.Name
	}
	if s.Start != "" {
		line += " start=" + string(s.Start)
	}
	if s.Snapshot != "" {
		line += " snapshot=" + s.Snapshot
	}
	line += fmt.Sprintf(" WORKSPACE=%s EXPIRES=%s", cmp.Or(s.WorkspaceDir, "-"), expiry(s))
	app := fmt.Sprintf("APP_STATUS=%s APP=%s pid=%d", cmp.Or(s.AppStatus, p.AppStatusUnknown), cmp.Or(s.AppID, "-"), s.AppPID)
	if s.AppBuildID != "" {
		app += " build=" + s.AppBuildID
	}
	lines := []string{clean(line), clean(app)}
	if s.StartNote != "" {
		lines = append(lines, "START_NOTE="+clean(s.StartNote))
	}
	if s.ArtifactSHA256 != "" || s.ArtifactSource != "" {
		lines = append(lines, clean(fmt.Sprintf("ARTIFACT=%s SOURCE=%s", s.ArtifactSHA256, s.ArtifactSource)))
	}
	if s.SavedRecording != "" {
		lines = append(lines, "SAVED_RECORDING="+clean(s.SavedRecording))
	}
	if c := s.AppCheck; c != nil {
		info := fmt.Sprintf("APP_CHECK STAGE=%s ALIVE=%t STABLE_MS=%d", c.Stage, c.Alive, c.StableMS)
		if c.ForegroundApp != "" {
			info += " FOREGROUND=" + c.ForegroundApp
		}
		if c.VisibleText != "" {
			info += fmt.Sprintf(" VISIBLE=%q", c.VisibleText)
		}
		lines = append(lines, clean(info))
		if c.FailureReason != "" {
			lines = append(lines, "FAILURE="+clean(c.FailureReason))
		}
		if c.CrashSummary != "" || s.AppStatus == p.AppStatusCrashedOnLaunch {
			lines = append(lines, "CRASH="+clean(cmp.Or(c.CrashSummary, "unavailable")))
		}
		if c.LastScreenshotPath != "" || c.FailureReason != "" {
			lines = append(lines, "SCREENSHOT="+clean(cmp.Or(c.LastScreenshotPath, "unavailable")))
		}
	}
	return strings.Join(lines, "\n")
}

func expiry(s p.SessionInfo) string {
	if s.ExpiresAt.IsZero() {
		return "-"
	}
	return s.ExpiresAt.Format(time.RFC3339)
}

// SessionTable keeps each workspace lease on one line, including its build.
func SessionTable(sessions []p.SessionInfo) string {
	if len(sessions) == 0 {
		return "(none)"
	}
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "SESSION\tTARGET\tPROVIDER\tPHASE\tAPP_STATUS\tAPP\tARTIFACT\tWORKSPACE\tEXPIRES\tNAME")
	for _, s := range sessions {
		digest := s.ArtifactSHA256
		if len(digest) == 64 {
			digest = digest[:12]
		}
		source := s.ArtifactSource
		if filepath.IsAbs(source) || filepath.Ext(source) != "" {
			source = filepath.Base(source)
		}
		artifact := cmp.Or(strings.TrimSpace(digest+" "+source), "-")
		row := []string{
			s.Identity.SessionID, string(s.Target), s.Provider, string(s.Phase),
			string(cmp.Or(s.AppStatus, p.AppStatusUnknown)), cmp.Or(s.AppID, "-"),
			artifact, cmp.Or(s.WorkspaceDir, "-"), expiry(s), cmp.Or(s.Name, "-"),
		}
		for i, cell := range row {
			row[i] = clean(cell)
		}
		fmt.Fprintln(w, strings.Join(row, "\t"))
	}
	w.Flush()
	return strings.TrimSuffix(b.String(), "\n")
}
