package vphone

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"clivm/internal/adapters/apple"
	"clivm/internal/providers"
	"clivm/internal/providers/qemu"
	"clivm/internal/storage"
)

// stateDir is the folder in a snapshot with the running phone: its memory, and
// its disk and secure enclave as they were at that moment. A phone continues
// from it within two seconds. The store copies the folder with the snapshot,
// but does not read all of it to check it, and never exports it.
const stateDir = qemu.MemoryDir

// DiskFiles has, by their name in a saved state, the files that a phone boots
// from. They only fit together.
var DiskFiles = map[string]string{"disk.img": "Disk.img", "sep_storage.base": "SEPStorage", "nvram.base": "nvram.bin"}

// savedState tells which machine a saved state fits. vphone-cli refuses it on
// any other.
type savedState struct {
	Template  string `json:"template"`
	Host      string `json:"host"`
	Tool      string `json:"tool"`
	CPUs      int    `json:"cpus"`
	MemoryMiB int    `json:"memory_mib"`
}

// machine describes the machines that this provider starts.
func (r *Provider) machine() (savedState, error) {
	st, err := os.Stat(r.Binary)
	if err != nil {
		return savedState{}, err
	}
	tool := fmt.Sprint(st.Size(), " ", st.ModTime().UnixNano())
	return savedState{Template: r.Template, Host: hostBuild(), Tool: tool, CPUs: r.CPUs, MemoryMiB: r.MemoryMiB}, nil
}

// fits tells why a phone of this provider cannot continue from the state.
func (s savedState) fits(r *Provider) error {
	now, err := r.machine()
	switch {
	case err != nil:
		return err
	case s.Host != now.Host:
		return errors.New("macOS has changed since")
	case s.Tool != now.Tool:
		return errors.New("vphone-cli has changed since")
	case s.CPUs != now.CPUs || s.MemoryMiB != now.MemoryMiB:
		return fmt.Errorf("it is for a phone with %d processors and %d MiB", s.CPUs, s.MemoryMiB)
	}
	return nil
}

// SnapshotFits implements providers.SnapshotFitter.
func (r *Provider) SnapshotFits(dir string) error {
	saved, err := readSnapshot(dir)
	switch {
	case err != nil:
		return err
	case saved.State == nil:
		return errors.New("it has no memory of a running phone")
	case saved.State.Template != r.Template:
		return errors.New("the virtual iPhone has been set up again since")
	}
	return saved.State.fits(r)
}

// spareBytes stay free on the disk after a state is saved.
const spareBytes = 4 << 30

// saveState saves the running phone to dir. The phone stands still for that,
// about 13 seconds, and goes on with its apps.
func (r *Provider) saveState(ctx context.Context, i *phone, dir string) error {
	// On another volume it would copy the whole disk instead of sharing it.
	if !storage.SameFilesystem(dir, r.library()) {
		return errors.New("the snapshot is not on the volume of the virtual iPhones")
	}
	if free, ok := storage.FreeBytes(dir); ok && free < uint64(r.MemoryMiB)<<20+spareBytes {
		return fmt.Errorf("%d GiB are free, which is too little", free>>30)
	}
	state, err := r.machine()
	if err != nil {
		return err
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return err
	}
	to := filepath.Join(dir, stateDir)
	// Nothing stops vphone-cli once it writes.
	if err = i.device.Socket.Send(context.WithoutCancel(ctx), map[string]any{"t": "snapshot.save", "path": to}, nil); err == nil {
		err = cmp.Or(ctx.Err(), writeSnapshot(dir, savedPhone{State: &state}))
	}
	if err != nil {
		return errors.Join(err, os.RemoveAll(to))
	}
	return nil
}

// takeDisk has the next boot start from the disk of a saved state.
func (i *phone) takeDisk(ctx context.Context, state string) error {
	for from, to := range DiskFiles {
		to = filepath.Join(i.dir(), to)
		if err := os.Remove(to); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if _, err := storage.NewDriver().CloneFile(ctx, filepath.Join(state, from), to); err != nil {
			return err
		}
	}
	return nil
}

func readSnapshot(dir string) (saved savedPhone, err error) {
	data, err := os.ReadFile(filepath.Join(dir, snapshotFile))
	if err != nil {
		return saved, err
	}
	if err = json.Unmarshal(data, &saved); err != nil {
		return saved, err
	}
	if saved.State != nil {
		if !templateID.MatchString(saved.State.Template) {
			return saved, fmt.Errorf("invalid template %q in the snapshot", saved.State.Template)
		}
		return saved, nil
	}
	if !snapshotName.MatchString(saved.Machine) {
		return saved, fmt.Errorf("invalid machine %q in the snapshot", saved.Machine)
	}
	return saved, nil
}

func writeSnapshot(dir string, saved savedPhone) error {
	data, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, snapshotFile), data, 0600)
}

// loadTimeout is how long a phone may take to continue. It needs two seconds.
const loadTimeout = time.Minute

// maxSkew is how far the clock of a phone may be off once it is ready.
const maxSkew = 1000

// clock waits until the guest has the time of this Mac. A phone that continues
// has the time it was saved at until its daemon sets it, a moment later.
func (i *phone) clock(ctx context.Context) (skew int64, err error) {
	for start := time.Now(); ; {
		skew, err = i.device.ClockSkew(ctx)
		var no *apple.PhoneError // its time service may still start
		if err == nil && max(skew, -skew) <= maxSkew || err != nil && !errors.As(err, &no) || time.Since(start) > 15*time.Second {
			return skew, err
		}
		select {
		case <-ctx.Done():
			return skew, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// twins tells whether another phone continued from the state of this one.
func (r *Provider) twins(i *phone) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, other := range r.phones {
		if other != i && other.from != "" && other.from == i.from {
			return true
		}
	}
	return false
}

var _ providers.SnapshotFitter = (*Provider)(nil)
