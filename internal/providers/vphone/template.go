package vphone

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"clivm/internal/adapters/apple"
)

// Firmware names what a template is made of. The iPhone's software comes from
// an IPSW, or by its version from Apple's servers. The cloudOS IPSW brings
// the parts for a virtual machine.
type Firmware struct {
	IPhoneIPSW, CloudOSIPSW string
	Version                 string
}

func (f Firmware) args() ([]string, error) {
	if f.IPhoneIPSW == "" {
		return []string{"--iphone-version", f.Version}, nil
	}
	args := []string{"--iphone-source", f.IPhoneIPSW, "--cloudos-source", f.CloudOSIPSW}
	for _, i := range []int{1, 3} {
		if strings.Contains(args[i], "://") {
			continue
		}
		path, err := filepath.Abs(args[i])
		if err == nil {
			_, err = os.Stat(path)
		}
		if err != nil {
			return nil, err
		}
		args[i] = path
	}
	return args, nil
}

// Preflight tells whether vphone-cli can run virtual machines on this Mac.
func (r *Provider) Preflight(ctx context.Context) error {
	if !Supported() {
		return errUnsupported
	}
	if err := r.installed(); err != nil {
		return err
	}
	if err := os.MkdirAll(r.library(), 0700); err != nil {
		return err
	}
	return r.run(ctx, "host", "preflight")
}

// settling is how long a new phone needs after its first start until it has
// caught up with its housekeeping. A copy made then has an app open 3 to 5
// seconds sooner.
var settling = 150 * time.Second

// BuildTemplate installs the firmware on a new virtual iPhone, which later
// ones are copies of, and returns its ID. It takes some twenty minutes, or
// only the last three if the library has this firmware already.
func (r *Provider) BuildTemplate(ctx context.Context, f Firmware, say func(string)) (id string, err error) {
	args, err := f.args()
	if err != nil {
		return "", err
	}
	// vphone-cli builds a template on the way to a machine.
	i := &phone{r: r, name: newName()}
	defer func() {
		err = errors.Join(err, i.remove(context.WithoutCancel(ctx)), r.keepPrivate())
	}()
	log := filepath.Join(r.Dir, "template.log")
	out, err := os.Create(log)
	if err != nil {
		return "", err
	}
	defer out.Close()
	cmd := r.command(ctx, append([]string{"vm", "create", i.name, "--skip-first-boot"}, args...)...)
	// An interrupt lets it unmount its disk images.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = time.Minute
	cmd.Stdout, cmd.Stderr = out, out
	say("Installing iOS on a virtual iPhone. Its log is " + log)
	if err = cmd.Run(); err != nil {
		data, _ := os.ReadFile(log)
		return "", fmt.Errorf("vphone-cli vm create: %w: %s", cmp.Or(ctx.Err(), err), lastLines(string(data), 5))
	}
	if id, err = r.templateOf(ctx, i.name); err != nil {
		return "", err
	}
	say("Starting it for the first time")
	if err = r.settle(ctx, i); err != nil {
		return "", err
	}
	// Sessions may be starting from the one before.
	r.Template = id
	base := &phone{r: r, name: r.base()}
	if err = base.remove(ctx); err == nil {
		err = r.run(ctx, "vm", "rename", i.name, base.name)
	}
	return id, err
}

// keepPrivate undoes that vphone-cli lets every user of this Mac write to the
// folders it fills. Whoever can change a disk can run code in the phone.
func (r *Provider) keepPrivate() error {
	st, err := os.Stat(r.Dir)
	if err != nil {
		return err
	}
	err = os.Chmod(r.Dir, st.Mode().Perm()&^0022)
	for _, name := range []string{r.library(), filepath.Join(r.Dir, "gpu-drivers"), filepath.Join(r.Dir, "kernelcache")} {
		if e := os.Chmod(name, 0700); !errors.Is(e, os.ErrNotExist) {
			err = errors.Join(err, e)
		}
	}
	return err
}

// settle runs a new phone until it is quiet, and shuts it down.
func (r *Provider) settle(ctx context.Context, i *phone) error {
	i.device = apple.NewPhone(apple.PhoneSocket(i.socket()), "")
	if err := i.boot(ctx); err != nil {
		return err
	}
	if err := i.device.Ready(ctx); err != nil {
		return i.explain(err)
	}
	// The first app of a phone compiles what draws every later one.
	if _, err := i.device.LaunchApp(ctx, "com.apple.Preferences"); err != nil {
		return i.explain(err)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(settling):
	}
	if err := i.device.StopApp(ctx, "com.apple.Preferences"); err != nil {
		return i.explain(err)
	}
	return i.shutdown(ctx)
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

// Templates lists the IDs of the templates in the library.
func (r *Provider) Templates() []string {
	entries, _ := os.ReadDir(filepath.Join(r.library(), ".templates"))
	var ids []string
	for _, e := range entries {
		if e.IsDir() && templateID.MatchString(e.Name()) {
			ids = append(ids, e.Name())
		}
	}
	slices.Sort(ids)
	return ids
}

// templateOf returns the template that a machine is a copy of.
func (r *Provider) templateOf(ctx context.Context, name string) (string, error) {
	out, err := exec.CommandContext(ctx, "/usr/bin/plutil", "-extract", "Identifier", "raw", "-o", "-", "--", filepath.Join(r.library(), name, "TemplateSource.plist")).Output()
	id := strings.TrimSpace(string(out))
	if err != nil || !templateID.MatchString(id) {
		return "", fmt.Errorf("vphone-cli made a phone without a template: %w", cmp.Or(err, errors.New("unexpected identifier "+strconv.Quote(id))))
	}
	return id, nil
}
