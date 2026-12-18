package format

import (
	"cmp"
	"fmt"
	"strings"
	"time"

	p "clivm/internal/protocol"
)

func sessionDetail(s p.SessionInfo) string {
	line := fmt.Sprintf("%s %s %s %s epoch=%d owner=%s rev=%d cursor=%d", s.Identity.SessionID, s.Target, s.Provider, s.Phase, s.Identity.Epoch, s.ControlOwner, s.UIRevision, s.EventCursor)
	if s.Snapshot != "" {
		line += " snapshot=" + s.Snapshot
	}
	line += fmt.Sprintf(" WORKSPACE=%s EXPIRES=%s", cmp.Or(s.WorkspaceDir, "-"), expiry(s))
	app := fmt.Sprintf("APP_STATUS=%s APP=%s pid=%d", cmp.Or(s.AppStatus, p.AppStatusUnknown), cmp.Or(s.AppID, "-"), s.AppPID)
	if s.AppBuildID != "" {
		app += " build=" + s.AppBuildID
	}
	lines := []string{clean(line), clean(app)}
	if s.ArtifactSHA256 != "" || s.ArtifactSource != "" {
		lines = append(lines, clean(fmt.Sprintf("ARTIFACT=%s SOURCE=%s", s.ArtifactSHA256, s.ArtifactSource)))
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
		if c.CrashSummary != "" {
			lines = append(lines, "CRASH="+clean(c.CrashSummary))
		}
		if c.LastScreenshotPath != "" {
			lines = append(lines, "SCREENSHOT="+clean(c.LastScreenshotPath))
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
