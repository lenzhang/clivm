package vphone

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	p "clivm/internal/protocol"
	"clivm/internal/providers"
)

// The test binary also plays vphone-cli, for machines without a guest.
func TestMain(m *testing.M) {
	if os.Getenv("CLIVM_FAKE_PHONE") != "" {
		if err := fakeCLI(os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "Error:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fakeCLI(args []string) error {
	library := args[slices.Index(args, "--library-root")+1]
	dir := func(name string) string { return filepath.Join(library, name) }
	f, err := os.OpenFile(filepath.Join(library, "calls"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	fmt.Fprintln(f, strings.Join(args[:len(args)-2], " "))
	f.Close()
	switch args[1] {
	case "clone":
		if _, err := os.Stat(dir(args[2])); err != nil {
			return err
		}
		if err := os.Mkdir(dir(args[3]), 0700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir(args[3]), "Disk.img"), nil, 0600)
	case "create":
		// vphone-cli opens its folders to everybody.
		for _, name := range []string{dir(args[2]), filepath.Join(library, "../gpu-drivers")} {
			if err := os.MkdirAll(name, 0700); err != nil {
				return err
			}
		}
		err := errors.Join(os.Chmod(library, 0777), os.Chmod(filepath.Dir(library), 0777), os.Chmod(filepath.Join(library, "../gpu-drivers"), 0777))
		return errors.Join(err, os.WriteFile(filepath.Join(dir(args[2]), "TemplateSource.plist"), []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>Identifier</key><string>0123abcd</string></dict></plist>`), 0600))
	case "rename":
		return os.Rename(dir(args[2]), dir(args[3]))
	case "config":
		_, err := os.Stat(dir(args[2]))
		return err
	case "delete":
		return os.RemoveAll(dir(args[2]))
	case "stop":
		conn, err := net.Dial("unix", filepath.Join(dir(args[2]), "vphone.sock"))
		if err != nil {
			return nil // it does not run
		}
		defer conn.Close()
		fmt.Fprintln(conn, `{"t":"stop"}`)
		bufio.NewReader(conn).ReadString('\n')
		return nil
	case "launch":
		if _, err := os.Stat(dir("broken")); err == nil {
			return errors.New("panic(cpu 0 caller 0x1): no such luck")
		}
		ln, err := net.Listen("unix", filepath.Join(dir(args[2]), "vphone.sock"))
		if err != nil {
			return err
		}
		for {
			conn, err := ln.Accept()
			if err != nil {
				return err
			}
			var msg struct{ T, Method string }
			line, _ := bufio.NewReader(conn).ReadBytes('\n')
			json.Unmarshal(line, &msg)
			result := "{}"
			switch msg.Method {
			case "device.screen":
				result = `{"width":393,"height":852,"scale":3}`
			case "apps.info":
				result = `{"running":true}`
			case "apps.launch":
				result = `{"pid":42}`
			}
			fmt.Fprintf(conn, "{\"ok\":true,\"result\":%s}\n", result)
			if msg.T == "stop" {
				ln.Close()
				conn.Close()
				return nil
			}
			conn.Close()
		}
	}
	return errors.New("unknown command")
}

func fake(t *testing.T, cfg Config) *Provider {
	t.Helper()
	if !Supported() {
		t.Skip("virtual iPhones run on Apple silicon only")
	}
	// Paths of sockets are short.
	dir, err := os.MkdirTemp("/tmp", "clivm-vp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Dir, cfg.Binary, cfg.Template = dir, filepath.Join(dir, "vphone-cli"), "abcdef012345"
	if err := os.WriteFile(cfg.Binary, fmt.Appendf(nil, "#!/bin/sh\nCLIVM_FAKE_PHONE=1 exec '%s' \"$@\"\n", self), 0700); err != nil {
		t.Fatal(err)
	}
	r := New(cfg)
	if err := os.MkdirAll(filepath.Join(r.library(), r.base()), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.library(), r.base(), "Disk.img"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	return r
}

func calls(t *testing.T, r *Provider, command string) (n int) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(r.library(), "calls"))
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(data)) {
		if strings.HasPrefix(line, command) {
			n++
		}
	}
	return n
}

func machines(t *testing.T, r *Provider) (names []string) {
	t.Helper()
	entries, err := os.ReadDir(r.library())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() && e.Name() != r.base() {
			names = append(names, e.Name())
		}
	}
	return names
}

// Equal phones that start at once are machines of their own, and there are
// never more than fit.
func TestPhonesAtOnce(t *testing.T) {
	t.Parallel()
	r := fake(t, Config{Max: 3})
	if err := r.Available(); err != nil {
		t.Fatal(err)
	}
	// What a daemon that is gone has left makes room first.
	gone := filepath.Join(r.library(), "clivm-99999999-abcdefgh")
	mine := filepath.Join(r.library(), "somebody")
	for _, dir := range []string{gone, mine} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	var wg sync.WaitGroup
	errs := make([]error, 5)
	for n := range errs {
		wg.Go(func() {
			id := fmt.Sprint("s", n)
			_, err := r.Create(ctx, providers.InstanceSpec{InstanceID: id, Recipe: p.EnvironmentRecipe{AppID: "com.example.app"}})
			if err == nil {
				err = r.Start(ctx, id)
			}
			if err == nil {
				_, err = r.VerifyRestoreBarrier(ctx, id)
				err = nil // there is no picture
			}
			errs[n] = err
		})
	}
	wg.Wait()
	busy := 0
	for _, err := range errs {
		if errors.Is(err, providers.ErrBusy) {
			busy++
		} else if err != nil {
			t.Error(err)
		}
	}
	if busy != 2 {
		t.Errorf("%d of 5 phones were refused, with room for 3: %v", busy, errs)
	}
	if got := machines(t, r); len(got) != 4 { // and somebody's own
		t.Error(got)
	}
	if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
		t.Error("the machine of a daemon that is gone is still there", err)
	}
	seen := map[string]bool{}
	for n := range errs {
		if i, err := r.phone(fmt.Sprint("s", n)); err == nil {
			if seen[i.name] || i.device.App() != "com.example.app" {
				t.Error(i.name, i.device.App())
			}
			seen[i.name] = true
		}
		if err := r.Destroy(ctx, fmt.Sprint("s", n)); err != nil {
			t.Error(err)
		}
	}
	if got := machines(t, r); !slices.Equal(got, []string{"somebody"}) {
		t.Error("left behind:", got)
	}
}

func TestSnapshot(t *testing.T) {
	t.Parallel()
	r := fake(t, Config{Max: 2})
	ctx := t.Context()
	spec := providers.InstanceSpec{InstanceID: "a", Recipe: p.EnvironmentRecipe{AppID: "com.example.app"}}
	if _, err := r.Create(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	art, err := r.SaveSnapshot(ctx, "a", dir, providers.SnapshotSaveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	name := art.Metadata[SnapshotKey]
	if art.Provider != Name || !snapshotName.MatchString(name) || art.Portable {
		t.Fatal(art)
	}
	// It stops for the copy and goes on.
	if n := calls(t, r, "vm launch"); n != 2 {
		t.Error("launched", n, "times")
	}
	spec.InstanceID, spec.CheckpointPath = "b", dir
	if _, err = r.Create(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if n := calls(t, r, "vm clone "+name); n != 1 {
		t.Error("the session is no copy of the snapshot")
	}
	for _, id := range []string{"a", "b"} {
		if err := r.Destroy(ctx, id); err != nil {
			t.Error(err)
		}
	}
	if got := machines(t, r); !slices.Equal(got, []string{name}) {
		t.Error(got)
	}
	if r.ReleaseSnapshot("somebody") == nil || r.ReleaseSnapshot("../x") == nil {
		t.Error("released what is no snapshot")
	}
	if err := r.ReleaseSnapshot(name); err != nil || len(machines(t, r)) != 0 {
		t.Error(err, machines(t, r))
	}
	if _, err := r.Create(ctx, spec); err == nil || !strings.Contains(err.Error(), "gone") {
		t.Error("started from a snapshot that is gone:", err)
	}
}

func TestBootFailure(t *testing.T) {
	t.Parallel()
	r := fake(t, Config{Max: 1})
	if err := os.Mkdir(filepath.Join(r.library(), "broken"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, err := r.Create(ctx, providers.InstanceSpec{InstanceID: "a"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx, "a"); err == nil || !strings.Contains(err.Error(), "no such luck") {
		t.Error(err)
	}
	if err := r.Destroy(ctx, "a"); err != nil {
		t.Error(err)
	}
}

func TestBuildTemplate(t *testing.T) {
	defer func(d time.Duration) { settling = d }(settling)
	settling = 10 * time.Millisecond
	r := fake(t, Config{})
	var said []string
	id, err := r.BuildTemplate(t.Context(), Firmware{Version: "27.2"}, func(s string) { said = append(said, s) })
	if err != nil || id != "0123abcd" || r.Template != id || len(said) != 2 {
		t.Fatal(id, err, r.Template, said)
	}
	if _, err := os.Stat(filepath.Join(r.library(), "clivm-base-0123abcd")); err != nil {
		t.Error(err)
	}
	for name, want := range map[string]os.FileMode{r.Dir: 0755, r.library(): 0700, filepath.Join(r.Dir, "gpu-drivers"): 0700} {
		if st, err := os.Stat(name); err != nil || st.Mode().Perm() != want {
			t.Errorf("%s: %v, want %v, %v", name, st.Mode(), want, err)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(r.library(), "clivm-[0-9]*")); len(left) != 0 {
		t.Error("left behind", left)
	}
}

func TestRoom(t *testing.T) {
	for _, c := range []struct {
		cfg    Config
		gib    uint64
		cpus   int
		phones int
	}{
		{Config{}, 64, 18, 4},
		{Config{CPUs: 2}, 64, 18, 5},
		{Config{}, 16, 8, 1},
		{Config{}, 128, 16, 4},
		{Config{MemoryMiB: 4096}, 24, 12, 3},
		{Config{}, 0, 18, 1},
	} {
		if got := New(c.cfg).room(c.gib<<30, c.cpus); got != c.phones {
			t.Errorf("%+v with %d GiB and %d processors: %d phones, want %d", c.cfg, c.gib, c.cpus, got, c.phones)
		}
	}
}
