package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"clivm/internal/bootstrap"
	"clivm/internal/client"
	p "clivm/internal/protocol"
	"clivm/internal/providers/vphone"
)

// settle is how long a guest runs before its memory is saved. Windows works
// through its start jobs in the first minute, which every session would
// otherwise repeat. Android's services report a hang after 20 seconds. iOS is
// busy for the first half minute.
var settle = map[p.TargetOS]time.Duration{p.TargetWindows: time.Minute, p.TargetHarmonyOS: 20 * time.Second, p.TargetAndroid: 40 * time.Second, p.TargetIOS: time.Minute}

// fastProvider names the provider for a target whose usual one has no fast
// start: the iOS Simulator.
var fastProvider = map[p.TargetOS]string{p.TargetIOS: vphone.Name}

// fastStart boots the target's template once, saves the running guest as a
// snapshot and has clivm up start from it.
func (c *command) fastStart(target p.TargetOS, on, dryRun bool) (r bootstrap.SetupReport, err error) {
	r = bootstrap.SetupReport{Target: target, DryRun: dryRun}
	wait, ok := settle[target]
	if !ok {
		return r, errors.New("--fast-start requires --target windows, harmonyos, android or ios")
	}
	cfg, err := bootstrap.LoadHostConfig()
	if err != nil {
		return r, err
	}
	old := *cfg.FastStart(target)
	client.UseLaunchd = cfg.InteractiveDaemon
	d, ctx := client.New(), c.ctx
	// use has clivm up start from the snapshot name, or boot if it is empty.
	use := func(name string) error {
		cfg, err := bootstrap.LoadHostConfig()
		if err != nil {
			return err
		}
		*cfg.FastStart(target) = name
		return bootstrap.SaveHostConfig(cfg)
	}
	remove := func(name string) {
		var gone *client.HTTPError
		err := d.DeleteSnapshot(ctx, name)
		switch {
		case err == nil:
			r.Steps = append(r.Steps, "Deleted snapshot "+name)
		case !errors.As(err, &gone) || gone.Code != "snapshot_not_found":
			r.Steps = append(r.Steps, fmt.Sprintf("Could not delete snapshot %s: %v", name, err))
		}
	}
	if !on {
		if old == "" {
			r.Steps = append(r.Steps, "Fast start is off")
			return r, nil
		}
		if dryRun {
			r.Steps = append(r.Steps, "Turn fast start off and delete snapshot "+old)
			return r, nil
		}
		if err := use(""); err != nil {
			return r, err
		}
		r.Steps = append(r.Steps, "Turned fast start off. Every clivm up boots the template again")
		remove(old)
		return r, nil
	}
	name := "fast-start-" + string(target) + "-" + time.Now().Format("20060102-150405")
	if dryRun {
		r.Steps = append(r.Steps, "Boot the template, save the running guest as snapshot "+name+" and start clivm up from it")
		return r, nil
	}
	up := func(req p.UpRequest) (s p.SessionInfo, took time.Duration, err error) {
		req.Target, req.Provider, req.LeaseTTLSeconds = target, fastProvider[target], 900
		start := time.Now()
		s, err = d.Up(ctx, req)
		return s, time.Since(start), err
	}
	down := func(id string) error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, err := d.Down(ctx, id)
		return err
	}
	guest, cold, err := up(p.UpRequest{Cold: true})
	if err != nil {
		return r, fmt.Errorf("boot the template: %w", err)
	}
	snap, err := func() (p.SnapshotInfo, error) {
		select {
		case <-ctx.Done():
			return p.SnapshotInfo{}, ctx.Err()
		case <-time.After(wait):
		}
		return d.SaveSnapshot(ctx, guest.Identity.SessionID, p.SnapshotSaveRequest{Name: name, Description: "Freshly booted guest for clivm up (clivm setup --fast-start)"})
	}()
	if err = errors.Join(err, down(guest.Identity.SessionID)); err != nil {
		if snap.Name != "" {
			remove(name)
		}
		return r, err
	}
	if snap.Metadata["memory"] != "saved" {
		remove(name)
		return r, fmt.Errorf("%s did not save the guest's memory, so a start from it is no faster. See the log of clivmd", snap.Provider)
	}
	r.Steps = append(r.Steps, fmt.Sprintf("Booted the template in %.1f s and saved the guest as snapshot %s", cold.Seconds(), name))
	if err = use(name); err != nil {
		remove(name)
		return r, err
	}
	guest, warm, err := up(p.UpRequest{})
	if err == nil {
		err = down(guest.Identity.SessionID)
		if guest.Snapshot != name || guest.Start != p.StartContinued {
			err = errors.Join(err, errors.New(cmp.Or(guest.StartNote, "clivmd did not use the snapshot. See its log")))
		}
	}
	if err != nil {
		err = errors.Join(fmt.Errorf("start from the snapshot: %w", err), use(old))
		remove(name)
		return r, err
	}
	what := "clivm up --target " + string(target)
	if provider := fastProvider[target]; provider != "" {
		what += " --provider " + provider
	}
	r.Steps = append(r.Steps, fmt.Sprintf("%s now continues this guest: %.1f s. --cold boots the template", what, warm.Seconds()))
	if old != "" {
		remove(old)
	}
	return r, nil
}
