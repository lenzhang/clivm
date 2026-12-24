package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"clivm/internal/client"
	"clivm/internal/format"
	"clivm/internal/onboard"
	p "clivm/internal/protocol"
	"clivm/internal/share"
	"clivm/internal/template"
	"clivm/internal/upgrade"
)

func snapshotLine(s p.SnapshotInfo) string {
	line := fmt.Sprintf("%s %s %s %d bytes %s", s.Name, s.Target, s.Provider, s.SizeBytes, s.CreatedAt.Format("2006-01-02T15:04:05Z07:00"))
	if s.MemoryBytes > 0 {
		line += fmt.Sprintf(" memory=%.1fGB", float64(s.MemoryBytes)/1e9)
	}
	if s.AppID != "" {
		line += " app=" + s.AppID
	}
	if s.AppBuildID != "" {
		line += " build=" + s.AppBuildID
	}
	if s.ParentSnapshot != "" {
		line += " parent=" + s.ParentSnapshot
	}
	if s.Description != "" {
		line += fmt.Sprintf(" %q", s.Description)
	}
	return line
}

func render(v any, asJSON bool) (string, error) {
	if asJSON {
		return format.Render(v, true)
	}
	var lines []string
	switch x := v.(type) {
	case versionReport:
		lines = append(lines, "cli_version: "+x.CLIVersion, "commit: "+x.Commit, "goos: "+x.GOOS, "goarch: "+x.GOARCH)
		if x.DaemonVersion != nil {
			lines = append(lines, "daemon_version: "+cmp.Or(*x.DaemonVersion, "unknown"))
		}
		if x.DaemonMismatch {
			lines = append(lines, "daemon_mismatch: true", "Finish active sessions, then restart clivmd to use the installed version.")
		}
	case upgrade.Report:
		return renderUpgrade(x), nil
	case onboard.InitReport:
		return format.Compact(fmt.Sprintf("Wrote %s (%d profiles)", x.ConfigPath, len(x.Scan.Recipes)), strings.Join(x.Scan.Frameworks, ", ")), nil
	case []string:
		return format.Compact(x...), nil
	case []onboard.InstallTargetResult:
		for _, r := range x {
			lines = append(lines, fmt.Sprintf("%s changed=%t %s", r.Target, r.Changed, r.Path))
		}
		return format.Compact(lines...), nil
	case []template.TemplateManifest:
		if len(x) == 0 {
			return "(none)", nil
		}
		for _, m := range x {
			lines = append(lines, manifestLine(m))
		}
		return format.Compact(lines...), nil
	case template.TemplateManifest:
		lines = append(lines, manifestLine(x))
		if x.SourceKind != "" {
			lines = append(lines, fmt.Sprintf("Staged %s SHA-256 %s", x.SourcePath, x.SourceSHA256), x.FirstBoot)
		}
		for _, f := range x.Files {
			lines = append(lines, fmt.Sprintf("%s %d bytes %.12s", f.Path, f.Size, f.SHA256))
		}
		return format.Compact(lines...), nil
	case p.SnapshotInfo:
		lines = append(lines, snapshotLine(x))
		for _, f := range x.Files {
			lines = append(lines, fmt.Sprintf("  %s %d bytes %.12s", f.Path, f.SizeBytes, f.SHA256))
		}
	case []p.SnapshotInfo:
		for _, s := range x {
			lines = append(lines, snapshotLine(s))
		}
	case p.SnapshotExportResponse:
		return fmt.Sprintf("Exported %s to %s (%s, %d bytes)", x.Snapshot.Name, x.OutputPath, x.Format, x.Bytes), nil
	case []client.WorkspaceSession:
		sessions := make([]p.SessionInfo, len(x))
		for i, row := range x {
			sessions[i] = row.Session
			sessions[i].WorkspaceDir = cmp.Or(row.Session.WorkspaceDir, row.DaemonWorkspace, row.Socket)
		}
		return format.SessionTable(sessions), nil
	case p.CapabilityReport:
		lines = append(lines, fmt.Sprintf("%s %s %s %s", x.SessionID, x.Platform, x.Provider, x.Execution))
		for _, k := range slices.Sorted(maps.Keys(x.Capabilities)) {
			cap := x.Capabilities[k]
			line := k + " " + string(cap.Status)
			if len(cap.Requires) > 0 {
				line += " requires=" + strings.Join(cap.Requires, ",")
			}
			if cap.Reason != "" {
				line += " " + cap.Reason
			}
			lines = append(lines, line)
		}
	case p.EventsResponse:
		lines = append(lines, fmt.Sprintf("EVENTS epoch=%d cursor=%d", x.Epoch, x.Cursor))
		for _, e := range x.Events {
			lines = append(lines, fmt.Sprintf("%d %s %s %s %q %s", e.Seq, e.Category, e.Attribution, e.ActionID, e.Summary, e.EvidenceRef))
		}
	case client.StateRootsResponse:
		for _, r := range x.Roots {
			lines = append(lines, fmt.Sprintf("%s %s %s %s %s", r.Alias, r.Status, r.Access, r.RealPath, r.Reason))
		}
	case p.ShareLease:
		lines = append(lines, fmt.Sprintf("SHARE %s expires=%s", x.Mode, x.ExpiresAt.Format("2006-01-02T15:04:05Z07:00")), x.LANURL)
		if x.RelayShareURL != "" {
			lines = append(lines, x.RelayShareURL)
		} else if share.Loopback(x.LANURL) {
			lines = append(lines, "NOTE only this computer can open the link. clivm share --lan opens it to the local network, --relay to other networks")
		}
	case p.DownResponse:
		if x.SavedRecording != "" {
			return "OK. The recording was still running and is saved as " + x.SavedRecording, nil
		}
		return "OK", nil
	case json.RawMessage:
		if len(x) == 0 {
			return "OK", nil
		}
		return string(x), nil
	default:
		return format.Render(v, false)
	}
	if len(lines) == 0 {
		return "(none)", nil
	}
	return strings.Join(lines, "\n"), nil
}

func manifestLine(m template.TemplateManifest) string {
	return fmt.Sprintf("%s %s/%s %s files=%d warm=%t", m.Name, m.Target, m.Arch, m.Provider, len(m.Files), m.WarmSnapshot != nil)
}

func renderUpgrade(r upgrade.Report) string {
	var lines []string
	switch {
	case r.Installed:
		lines = append(lines, fmt.Sprintf("Installed CLIVM %s in %s (previously %s).", r.TargetVersion, r.DestDir, r.CurrentVersion))
	case r.UpgradeAvailable:
		lines = append(lines, fmt.Sprintf("Upgrade available: %s -> %s", r.CurrentVersion, r.TargetVersion))
	case r.CurrentVersion != r.TargetVersion:
		lines = append(lines, fmt.Sprintf("Installed %s is newer than %s.", r.CurrentVersion, r.TargetVersion))
	default:
		lines = append(lines, fmt.Sprintf("CLIVM %s is up to date.", r.CurrentVersion))
	}
	if len(r.RefreshedSkills) > 0 {
		lines = append(lines, "Refreshed skills for "+strings.Join(r.RefreshedSkills, ", ")+".")
	}
	lines = append(lines, restartLines(r, "the new version")...)
	for _, warning := range r.Warnings {
		lines = append(lines, "Warning: "+warning)
	}
	return strings.Join(lines, "\n")
}

// restartLines reports the daemons that RestartIdleDaemons stopped or kept.
// what names what a restarted daemon picks up.
func restartLines(r upgrade.Report, what string) []string {
	var lines []string
	for _, socket := range r.RestartedDaemons {
		lines = append(lines, fmt.Sprintf("Sent SIGTERM to idle clivmd at %s. The next daemon command will start it with %s.", socket, what))
	}
	for _, busy := range r.BusyDaemons {
		lines = append(lines, fmt.Sprintf("Kept clivmd running at %s (%d active sessions). Finish or stop those sessions, then restart clivmd to use %s.", busy.Socket, busy.Sessions, what))
	}
	return lines
}
