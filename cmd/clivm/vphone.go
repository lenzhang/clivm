package main

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"clivm/internal/bootstrap"
	p "clivm/internal/protocol"
	"clivm/internal/providers/vphone"
	"clivm/internal/storage"
	"clivm/internal/upgrade"
)

// defaultPhoneVersion is the iOS that CLIVM was tested with on vphone.
const defaultPhoneVersion = "27.2"

// phoneOptions are the flags of clivm setup --target ios --vphone.
type phoneOptions struct {
	tool     string
	firmware vphone.Firmware
}

// Installing the firmware takes this much for a while, and more if Apple's
// files have to be downloaded first.
const (
	phoneBuildBytes    = 40 << 30
	phoneDownloadBytes = 14 << 30
)

// setupPhone builds the virtual iPhone that sessions with --provider vphone
// are copies of.
func (c *command) setupPhone(o phoneOptions, dir string, dryRun bool) (r bootstrap.SetupReport, err error) {
	r = bootstrap.SetupReport{Target: p.TargetIOS, DryRun: dryRun}
	o.firmware.Version = cmp.Or(o.firmware.Version, defaultPhoneVersion)
	cfg, err := bootstrap.LoadHostConfig()
	if err != nil {
		return r, err
	}
	bin, err := bootstrap.VPhoneBinary(o.tool)
	if err != nil {
		return r, err
	}
	if dir != "" {
		if dir, err = filepath.Abs(dir); err != nil {
			return r, err
		}
	}
	effective := cfg.Effective()
	effective.VPhoneBin, effective.VPhoneDir = bin, cmp.Or(dir, effective.VPhoneDir)
	phones := vphone.New(bootstrap.VPhoneConfig(effective))
	r.Steps = append(r.Steps, "vphone-cli "+bin, "Virtual iPhones in "+phones.Dir)
	need, what := uint64(phoneBuildBytes), "Install the IPSWs on a virtual iPhone"
	if o.firmware.IPhoneIPSW == "" {
		need += phoneDownloadBytes
		what = "Download iOS " + o.firmware.Version + " from Apple and install it on a virtual iPhone"
	}
	if dryRun {
		r.Steps = append(r.Steps, what+", which sessions are copies of")
		return r, nil
	}
	if err = phones.Preflight(c.ctx); err != nil {
		return r, err
	}
	if free, ok := storage.FreeBytes(phones.Dir); ok && free < need && len(phones.Templates()) == 0 {
		return r, fmt.Errorf("%s has %d GiB free, and the installation needs about %d GiB for a while", phones.Dir, free>>30, need>>30)
	}
	say := func(line string) { fmt.Fprintf(os.Stderr, "%s  %s\n", time.Now().Format("15:04:05"), line) }
	id, err := phones.BuildTemplate(c.ctx, o.firmware, say)
	if err != nil {
		return r, err
	}
	// Another setup may have changed the rest in the meantime.
	if cfg, err = bootstrap.LoadHostConfig(); err != nil {
		return r, err
	}
	cfg.VPhoneBin, cfg.VPhoneDir, cfg.VPhoneTemplate = bin, phones.Dir, id
	if err = bootstrap.SaveHostConfig(cfg); err != nil {
		return r, err
	}
	r.Saved = true
	r.Steps = append(r.Steps, "Template "+id, fmt.Sprintf("Up to %d of its copies run at once on this Mac", phones.Limit()),
		"Start one with clivm up --target ios --provider vphone --artifact APP.ipa",
		"clivm setup --target ios --fast-start has them start within seconds")
	restart := upgrade.RestartIdleDaemons(c.ctx)
	r.Steps = append(r.Steps, restartLines(restart, "the saved configuration")...)
	for _, warning := range restart.Warnings {
		r.Steps = append(r.Steps, "Warning: "+warning)
	}
	return r, nil
}

func (o phoneOptions) check(target p.TargetOS) error {
	if o.tool == "" {
		return errors.New("--iphone-ipsw, --cloudos-ipsw and --ios-version require --vphone")
	}
	if target != p.TargetIOS {
		return errors.New("--vphone requires --target ios")
	}
	if (o.firmware.IPhoneIPSW == "") != (o.firmware.CloudOSIPSW == "") {
		return errors.New("--iphone-ipsw and --cloudos-ipsw belong together")
	}
	if o.firmware.Version != "" && o.firmware.IPhoneIPSW != "" {
		return errors.New("--ios-version and --iphone-ipsw exclude each other")
	}
	return nil
}
