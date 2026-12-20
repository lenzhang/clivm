package upgrade

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"clivm/internal/client"
	"clivm/internal/onboard"
	"clivm/skills"
)

func (r *Report) refreshSkills(stage string) {
	home, err := os.UserHomeDir()
	if err != nil {
		r.Warnings = append(r.Warnings, err.Error())
		return
	}
	var targets []string
	for _, agent := range onboard.SkillTargets(false) {
		dir := "." + agent
		if agent == "agy" {
			dir = filepath.Join(".gemini", "config")
		}
		path := filepath.Join(home, dir, "skills", "clivm", "SKILL.md")
		if st, err := os.Lstat(path); err == nil && st.Mode().IsRegular() {
			targets = append(targets, agent)
		}
	}
	if len(targets) == 0 {
		return
	}
	// Older releases contain only executables. Use the embedded bundle for those.
	var src fs.FS = skills.FS
	if _, err := os.Stat(filepath.Join(stage, "SKILL.md")); err == nil {
		src = os.DirFS(stage)
	}
	results, err := onboard.InstallSkills(src, onboard.InstallOptions{Targets: targets, HomeDir: home, Version: r.TargetVersion})
	for _, result := range results {
		if result.Err == nil {
			r.RefreshedSkills = append(r.RefreshedSkills, result.Target)
		}
	}
	if err != nil {
		r.Warnings = append(r.Warnings, "refresh skills: "+err.Error())
	}
}

// RestartIdleDaemons sends SIGTERM to each local clivmd without sessions, so
// that the next daemon command starts it again with the installed binary and
// the saved host configuration, which clivmd reads only when it starts.
// Daemons with sessions keep running and are listed in BusyDaemons.
func RestartIdleDaemons(ctx context.Context) Report {
	var r Report
	r.restartDaemons(ctx)
	return r
}

func (r *Report) restartDaemons(ctx context.Context) {
	daemons, err := client.DiscoverDaemons(ctx)
	if err != nil {
		r.Warnings = append(r.Warnings, "discover daemons: "+err.Error())
		return
	}
	for _, d := range daemons {
		if err := r.stopIdle(ctx, d, terminate); err != nil {
			r.Warnings = append(r.Warnings, fmt.Sprintf("%s: %v. Restart clivmd manually after finishing sessions.", d.Socket, err))
		}
	}
}

func (r *Report) stopIdle(ctx context.Context, d client.DaemonRecord, signal func(int) error) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	before, err := os.Lstat(d.Socket)
	if err != nil {
		return err
	}
	sessions, err := client.NewForSocket(d.Socket).Sessions(ctx)
	if err != nil {
		return err
	}
	if sessions == nil {
		return fmt.Errorf("missing session list")
	}
	if len(sessions) > 0 {
		r.BusyDaemons = append(r.BusyDaemons, BusyDaemon{d.Socket, len(sessions)})
		return nil
	}
	if d.PID <= 0 || d.PID == os.Getpid() {
		return fmt.Errorf("no valid daemon PID")
	}
	// clivmd binds the socket before registering its PID. A newer socket
	// can belong to a replacement daemon with a stale registry entry.
	if !d.StartedAt.IsZero() && before.ModTime().After(d.StartedAt) {
		return fmt.Errorf("daemon socket is newer than its PID record")
	}
	after, err := os.Lstat(d.Socket)
	if err != nil || after.Mode()&os.ModeSocket == 0 || !os.SameFile(before, after) {
		return fmt.Errorf("daemon socket replaced or missing")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := signal(d.PID); err != nil {
		return err
	}
	r.RestartedDaemons = append(r.RestartedDaemons, d.Socket)
	return nil
}

func terminate(pid int) error {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	defer proc.Release()
	return proc.Signal(syscall.SIGTERM)
}
