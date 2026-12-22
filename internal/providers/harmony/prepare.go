package harmony

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"syscall"
	"time"
)

// settleTime lets the guest finish what it does after a boot, so that the
// sessions that continue from its state do not each do it again.
var settleTime = 20 * time.Second

const saveTime = time.Minute

var quickBoot = regexp.MustCompile(`(?m)^isHotBoot=.*$`)

// PrepareDevice makes a copy of the DevEco device c.Name in the directory dir,
// from which sessions start within a few seconds. device has the original,
// which must be stopped and stays as it is. The copy boots once, headless, and
// saves its memory.
//
// Using DevEco's own Quick Boot state instead works only at times: a guest
// that is stopped during or after some hdc commands no longer transfers files
// when it continues.
func PrepareDevice(ctx context.Context, c Config, device, dir string, progress func(string)) (err error) {
	if c.Tools, err = DiscoverTools(c.Tools); err != nil {
		return err
	}
	if device, err = FindDevice(c.Name, device); err != nil {
		return err
	}
	parent := filepath.Dir(dir)
	if err = os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	work, err := os.MkdirTemp(parent, ".prepare-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	copied := filepath.Join(work, "instance", c.Name)
	if err = os.Mkdir(filepath.Dir(copied), 0700); err != nil {
		return err
	}
	if out, err := exec.CommandContext(ctx, "/bin/cp", "-cR", device, copied).CombinedOutput(); err != nil {
		return fmt.Errorf("copy the device: %w: %s", err, out)
	}
	if err = errors.Join(os.RemoveAll(filepath.Join(copied, savedMemory)), os.RemoveAll(filepath.Join(copied, "Log"))); err != nil {
		return err
	}
	config := filepath.Join(copied, deviceConfig)
	b, err := os.ReadFile(config)
	if err != nil {
		return err
	}
	if !quickBoot.Match(b) {
		return fmt.Errorf("%s has no isHotBoot setting. Update DevEco Studio", config)
	}
	if err = os.WriteFile(config, quickBoot.ReplaceAll(b, []byte("isHotBoot=true")), 0600); err != nil {
		return err
	}

	p := NewHarmonyProvider(c)
	target, err := p.target()
	if err != nil {
		return err
	}
	i := &instance{dir: work, hdc: HDC{Path: c.Tools.HDC, Target: target}, emulator: c.Tools.Emulator, boot: true}
	p.instances["prepare"] = i
	defer func() { p.mu.Lock(); defer p.mu.Unlock(); i.stop() }()
	progress("Booting a copy of " + c.Name)
	if err = p.Start(ctx, "prepare"); err != nil {
		return err
	}
	if _, err = p.verify(ctx, "prepare"); err != nil {
		return fmt.Errorf("check the booted device: %w", err)
	}
	progress("Waiting for the device to settle")
	if err = sleep(ctx, settleTime); err != nil {
		return err
	}
	progress("Saving its state")
	_, _ = tconn(ctx, i.hdc, true)
	if err = sleep(ctx, time.Second); err != nil {
		return err
	}
	if err = i.save(ctx); err != nil {
		return err
	}
	if !HasSavedMemory(copied) {
		return errors.New("the emulator saved no state")
	}

	progress("Checking a start from the state")
	i.boot = false
	keep := filepath.Join(work, "state") // the check changes the copy
	if out, err := exec.CommandContext(ctx, "/bin/cp", "-cR", copied, keep).CombinedOutput(); err != nil {
		return fmt.Errorf("copy the state: %w: %s", err, out)
	}
	if err = p.Start(ctx, "prepare"); err != nil {
		return err
	}
	if _, err = p.verify(ctx, "prepare"); err != nil {
		return fmt.Errorf("check the saved state: %w", err)
	}
	p.mu.Lock()
	i.stop()
	p.mu.Unlock()
	old := filepath.Join(work, "old")
	if err = os.Rename(dir, old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err = os.Rename(keep, dir); err != nil {
		return errors.Join(err, os.Rename(old, dir))
	}
	return nil
}

// save asks the emulator to end, for which it writes the guest's memory.
func (i *instance) save(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, saveTime)
	defer cancel()
	if err := i.cmd.Process.Signal(syscall.SIGINT); err != nil {
		return err
	}
	select {
	case <-i.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("the emulator did not end: %w", ctx.Err())
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
