package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"

	"clivm/internal/evidence"
	p "clivm/internal/protocol"
)

func validateStability(ms int) error {
	if ms < 0 || int64(ms) > int64((1<<63-1)/time.Millisecond) {
		return invalid("invalid stability duration")
	}
	return nil
}

func (s *session) launchAndVerify(ctx context.Context, req p.DeployRequest) error {
	// Some adapters install only. Others launch as part of deployment.
	s.info.AppStatus, s.info.AppCheck = p.AppStatusUnknown, nil
	if s.info.AppPID == 0 && s.info.AppID != "" {
		pid, err := s.device.LaunchApp(ctx, s.info.AppID)
		if err != nil {
			// The launch failure belongs in the session too, beside the
			// install facts the deploy already recorded.
			s.info.AppCheck = &p.AppHealthReport{Stage: "launch", FailureReason: err.Error(), CheckedAt: time.Now().UTC()}
			return err
		}
		s.info.AppPID = pid
	}
	s.verifyAppHealth(ctx, req.WaitStableMS, req.WaitForeground, req.WaitVisible)
	return ctx.Err()
}

const appPollInterval = 100 * time.Millisecond

func (s *session) verifyAppHealth(ctx context.Context, stableMS int, foreground, visible string) {
	start := time.Now()
	check := &p.AppHealthReport{Stage: "stability"}
	s.info.AppCheck = check
	defer func() {
		check.CheckedAt = time.Now().UTC()
		if ctx.Err() != nil {
			// A canceled deploy leaves its lease behind. An incomplete window
			// must not appear as a successful startup on a later ps.
			if s.info.AppStatus == p.AppStatusRunning {
				s.info.AppStatus = p.AppStatusUnknown
				check.Alive = false
				check.FailureReason = "startup verification interrupted"
			}
			return
		}
		if check.FailureReason != "" {
			check.LastScreenshotPath = s.launchScreenshot(ctx)
		}
	}()
	window := time.Duration(stableMS) * time.Millisecond
	for {
		// A slow probe may have sampled the process before the window ended.
		sampledAfter := time.Since(start)
		if !s.sampleProcess(ctx, check) || ctx.Err() != nil {
			return
		}
		if !check.Alive { // Unsupported process probe. Still honor explicit UI assertions.
			break
		}
		check.StableMS = sampledAfter.Milliseconds()
		if sampledAfter >= window {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(min(window-time.Since(start), appPollInterval)):
		}
	}
	if foreground != "" || visible != "" {
		if !s.waitForUI(ctx, check, foreground, visible, max(window, 3*time.Second)) {
			return
		}
	}
	if check.Alive {
		check.Stage = "ready"
	}
}

// Only a live main process is sufficient. A surviving renderer or service
// cannot establish that the launched application is still running.
func (s *session) sampleProcess(ctx context.Context, check *p.AppHealthReport) bool {
	group, err := s.device.ProcessGroup(ctx, s.info.AppID)
	if err != nil || group == nil {
		check.Alive = false
		s.info.AppStatus = p.AppStatusUnknown
		if errors.Is(err, errors.ErrUnsupported) {
			return true
		}
		check.Stage, check.FailureReason = "stability", "could not verify app process"
		return false
	}
	var main p.ProcessMember
	for _, m := range group.Members {
		if m.Role != "main" {
			continue
		}
		if m.Running && m.ExitClass == "" {
			check.Alive = true
			s.info.AppStatus = p.AppStatusRunning
			if m.PID > 0 {
				s.info.AppPID = m.PID
			}
			return true
		}
		main = m
	}
	check.Stage, check.Alive = "stability", false
	s.info.AppStatus, s.info.AppPID = p.AppStatusCrashedOnLaunch, 0
	if main.ExitClass == p.ExitNormal {
		s.info.AppStatus = p.AppStatusExited
	}
	check.FailureReason = "app process exited shortly after launch"
	if main.ExitClass != "" || main.ExitCode != 0 {
		check.FailureReason += fmt.Sprintf(" (class=%s code=%d)", main.ExitClass, main.ExitCode)
	}
	check.CrashSummary = s.crashSummary(ctx, group, main)
	return false
}

func (s *session) waitForUI(ctx context.Context, check *p.AppHealthReport, foreground, visible string, timeout time.Duration) bool {
	probe, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Polling must not leave internal handles bound for subsequent actions.
	defer s.exec.InvalidateUI()
	check.Stage = "visible"
	if foreground != "" {
		check.Stage = "foreground"
	}
	for {
		ui, err := s.exec.InspectUI(probe, p.UIQuery{Scope: "focused"})
		if err == nil {
			check.ForegroundApp = ui.FocusedWindow
			switch {
			case foreground != "" && ui.FocusedWindow != foreground && !strings.HasPrefix(ui.FocusedWindow, foreground+"/"):
				check.Stage = "foreground"
			case visible != "" && !hasVisibleText(ui, visible):
				check.Stage = "visible"
			default:
				check.VisibleText = visible
				return true
			}
		}
		if errors.Is(err, errors.ErrUnsupported) {
			check.FailureReason = "UI inspection unsupported"
			return false
		}
		select {
		case <-probe.Done():
			if check.Stage == "foreground" {
				check.FailureReason = fmt.Sprintf("expected foreground app %q", foreground)
			} else {
				check.FailureReason = fmt.Sprintf("expected visible text %q", visible)
			}
			return false
		case <-time.After(appPollInterval):
			if check.Alive && probe.Err() == nil && !s.sampleProcess(probe, check) {
				return false
			}
		}
	}
}

func hasVisibleText(ui *p.UISnapshot, text string) bool {
	if m := ui.SystemModal; m != nil && (strings.Contains(m.Title, text) || strings.Contains(m.Message, text) || visibleText(m.Actions, text)) {
		return true
	}
	return visibleText(ui.Nodes, text)
}

func visibleText(nodes []p.UINode, text string) bool {
	for _, node := range nodes {
		if strings.Contains(node.Name, text) || strings.Contains(node.Value, text) || visibleText(node.Children, text) {
			return true
		}
	}
	return false
}

var (
	crashSignal = regexp.MustCompile(`(?i)crash|fatal|exception|keychain`)
	secretField = regexp.MustCompile(`(?i)(\b[\w-]*(?:secret|token|api[_-]?key|password|authorization)\b["']?\s*[:=]\s*)("(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s&;,}]+)`)
)

func (s *session) crashSummary(ctx context.Context, group *p.ProcessGroupStatus, main p.ProcessMember) string {
	probe, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	// Drain through the executor so the same OS events remain available to
	// 'clivm events', with their normal cursor and epoch checks.
	events := s.exec.Events(probe, s.info.EventCursor).Events
	var parts []string
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		message := strings.TrimSpace(e.Summary + " " + e.Reason)
		if message != "" && crashSignal.MatchString(e.Category+" "+e.Severity+" "+message) {
			parts = append(parts, message)
			break
		}
	}
	parts = append(parts, group.IPCNotes...)
	if main.ExitClass != "" {
		parts = append(parts, string(main.ExitClass))
	}
	summary := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.Join(parts, " | "))
	summary = secretField.ReplaceAllString(string(evidence.Redact([]byte(summary))), "${1}***")
	runes := []rune(strings.TrimSpace(summary))
	return string(runes[:min(len(runes), 500)])
}

func (s *session) launchScreenshot(ctx context.Context) string {
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	shot, err := s.screenshot(probe, false)
	if err != nil {
		return ""
	}
	f, err := os.CreateTemp("", "clivm-launch-diag-"+s.info.Identity.SessionID+"-*.png")
	if err != nil {
		return ""
	}
	_, err = f.Write(shot.Data)
	if closeErr := f.Close(); err != nil || closeErr != nil {
		_ = os.Remove(f.Name())
		return ""
	}
	s.launchScreenshots = append(s.launchScreenshots, f.Name())
	return f.Name()
}
