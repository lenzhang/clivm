package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"clivm/internal/client"
	"clivm/internal/format"
	"clivm/internal/onboard"
	p "clivm/internal/protocol"
	"clivm/internal/template"
)

func sessionLine(s p.SessionInfo) string {
	line := fmt.Sprintf("%s %s %s %s epoch=%d owner=%s rev=%d cursor=%d", s.Identity.SessionID, s.Target, s.Provider, s.Phase, s.Identity.Epoch, s.ControlOwner, s.UIRevision, s.EventCursor)
	if s.Snapshot != "" {
		line += " snapshot=" + s.Snapshot
	}
	return line
}

func snapshotLine(s p.SnapshotInfo) string {
	line := fmt.Sprintf("%s %s %s %d bytes %s", s.Name, s.Target, s.Provider, s.SizeBytes, s.CreatedAt.Format("2006-01-02T15:04:05Z07:00"))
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
	case p.SessionInfo:
		return sessionLine(x), nil
	case []p.SessionInfo:
		for _, s := range x {
			lines = append(lines, sessionLine(s))
		}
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
	case p.DeployResponse:
		return fmt.Sprintf("%s build=%s pid=%d replaced=%t %dms", x.AppID, x.BuildID, x.PID, x.Replaced, x.DurationMS), nil
	case client.StateRootsResponse:
		for _, r := range x.Roots {
			lines = append(lines, fmt.Sprintf("%s %s %s %s %s", r.Alias, r.Status, r.Access, r.RealPath, r.Reason))
		}
	case p.ShareLease:
		lines = append(lines, fmt.Sprintf("SHARE %s expires=%s", x.Mode, x.ExpiresAt.Format("2006-01-02T15:04:05Z07:00")), x.LANURL)
		if x.RelayShareURL != "" {
			lines = append(lines, x.RelayShareURL)
		}
	case map[string]string:
		return x["preview_url"], nil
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
