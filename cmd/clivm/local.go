package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"clivm/internal/client"
	"clivm/internal/onboard"
	p "clivm/internal/protocol"
	"clivm/internal/storage"
	"clivm/internal/template"
	"clivm/internal/upgrade"
	"clivm/internal/version"
	"clivm/skills"
)

func (c *command) initProject() (any, error) {
	dir := c.flags.String("dir", ".", "project root")
	overwrite := c.flags.Bool("overwrite", false, "replace clivm.yaml")
	pos, err := c.parse()
	if err != nil {
		return nil, err
	}
	if len(pos) != 0 {
		return nil, errors.New("init takes no positional arguments")
	}
	return onboard.WriteInitConfig(*dir, *overwrite)
}

func (c *command) skill() (any, error) {
	all := c.flags.Bool("all", false, "install for all agents")
	agent := c.flags.String("agent", "", "agent name (see skill list)")
	project := c.flags.Bool("project", false, "install only in the current project")
	global := c.flags.Bool("global", false, "install in your home directory (default)")
	pos, err := c.parse()
	if err != nil {
		return nil, err
	}
	if len(pos) != 1 || *project && *global {
		return nil, errors.New("expected skill list or install with one scope")
	}
	names := onboard.SkillTargets(*project)
	if pos[0] == "list" && !*all && *agent == "" {
		return names, nil
	}
	if pos[0] != "install" || *all == (*agent != "") {
		return nil, errors.New("expected skill install --all or --agent NAME")
	}
	if !*all {
		if !slices.Contains(names, *agent) {
			return nil, errors.New("unsupported agent for this scope (see skill list)")
		}
		names = []string{*agent}
	}
	opts := onboard.InstallOptions{Targets: names, Version: version.Version}
	if *project {
		opts.ProjectDir = "."
	}
	return onboard.InstallSkills(skills.FS, opts)
}

func (c *command) template() (any, error) {
	root := storage.ResolveTierConfig().TemplateRoot
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		root = filepath.Join(home, ".clivm", "templates")
	}
	f := c.flags
	dir := f.String("dir", root, "template registry for list and inspect")
	dst := f.String("dst", root, "pull destination registry")
	name := f.String("name", "", "template or warm snapshot name")
	target := f.String("target", "", "guest OS")
	arch := f.String("arch", "arm64", "guest architecture")
	out := f.String("out", root, "build destination registry")
	source := f.String("source", "", "source media path, or the template to prepare")
	var iso, ipsw string
	mediaPath := func(dst *string) func(string) error {
		return func(path string) error {
			if path == "" {
				return errors.New("missing installation media path")
			}
			*dst = path
			return nil
		}
	}
	f.Func("from-iso", "stage a Windows installation ISO and a 64 GiB qcow2 disk plan", mediaPath(&iso))
	f.Func("from-ipsw", "stage an Apple silicon macOS restore IPSW and provisioning files", mediaPath(&ipsw))
	meta := f.String("template-dir", "", "record snapshot in this template")
	var prep prepareOptions
	f.StringVar(&prep.virtio, "virtio-win", "", "prepare: virtio-win driver ISO")
	f.BoolVar(&prep.download, "download", false, "prepare: download the virtio-win ISO, or for macOS the latest restore image, to ~/.clivm/cache")
	f.StringVar(&prep.ipsw, "ipsw", "", "prepare: install macOS from this restore image")
	f.StringVar(&prep.helper, "helper", "", "prepare: ClivmWinHelper.exe or clivm-macos-helper (default: an installed one, or a build from this checkout)")
	f.StringVar(&prep.appID, "app-id", "", "prepare: app ID the guest helper serves")
	f.StringVar(&prep.executable, "executable", "", `prepare: the app's executable in the guest, such as C:\App\App.exe`)
	f.Func("root", "prepare: app state folder in the guest, such as %APPDATA%/App (repeatable)", func(v string) error {
		prep.roots = append(prep.roots, v)
		return nil
	})
	f.StringVar(&prep.json, "guest-json", "", "prepare: guest.json instead of --app-id, --executable and --root")
	f.StringVar(&prep.diskSize, "disk-size", "64G", "prepare: grow the disk to at least this size")
	pos, err := c.parse()
	if err != nil {
		return nil, err
	}
	if len(pos) == 0 {
		return nil, errors.New("expected template subcommand")
	}
	if pos[0] != "build" && (iso != "" || ipsw != "") {
		return nil, errors.New("installation media requires template build")
	}
	switch pos[0] {
	case "list":
		if len(pos) != 1 {
			return nil, errors.New("expected template list [--dir DIR]")
		}
		items, err := template.ListTemplates(*dir)
		if items == nil && (err == nil || os.IsNotExist(err)) {
			return []template.TemplateManifest{}, nil
		}
		return items, err
	case "inspect":
		if len(pos) != 2 {
			return nil, errors.New("expected template inspect PATH or NAME")
		}
		path := pos[1]
		if filepath.Base(path) == "manifest.json" {
			path = filepath.Dir(path)
		} else if filepath.Base(path) == path {
			if _, err := os.Stat(filepath.Join(path, "manifest.json")); os.IsNotExist(err) {
				path = filepath.Join(*dir, path)
			}
		}
		return template.ReadManifest(path)
	case "pull":
		if len(pos) != 3 {
			return nil, errors.New("expected template pull SRC NAME")
		}
		return template.PullTemplate(c.ctx, pos[1], pos[2], *dst)
	case "build":
		if len(pos) != 1 || *name == "" || *target == "" {
			return nil, errors.New("expected template build --name NAME --target OS")
		}
		return template.BuildTemplate(c.ctx, template.BuildSpec{
			Name: *name, Target: p.TargetOS(*target), Arch: *arch, OutputDir: *out,
			SourceImage: *source, FromISO: iso, FromIPSW: ipsw,
		})
	case "prepare":
		prep.source, prep.name, prep.out = *source, *name, *out
		switch {
		case len(pos) == 1 && p.TargetOS(*target) == p.TargetWindows:
			return c.prepareWindows(prep, *dir)
		case len(pos) == 1 && p.TargetOS(*target) == p.TargetMacOS:
			if prep.virtio != "" || prep.appID != "" || prep.executable != "" || prep.json != "" || len(prep.roots) > 0 {
				return nil, errors.New("--virtio-win, --app-id, --executable, --root and --guest-json are for Windows. macOS sessions name the app with clivm up --app-id")
			}
			return c.prepareMacOS(prep)
		}
		return nil, errors.New("expected template prepare --target windows --source TEMPLATE --name NAME, or --target macos --name NAME (--ipsw FILE | --download | --source BUNDLE)")
	case "warm":
		if *name == "" {
			return nil, errors.New("snapshot --name required")
		}
		sid, _, err := c.operands(pos[1:], 0)
		if err != nil {
			return nil, err
		}
		path, err := daemonPath(*meta)
		if err != nil {
			return nil, err
		}
		return c.daemon.SaveWarmSnapshot(c.ctx, sid, p.WarmSnapshotRequest{Name: *name, TemplateDir: path})
	}
	return nil, errors.New("unknown template command")
}

func (c *command) snapshot() (any, error) {
	desc := c.flags.String("description", "", "snapshot description")
	target := c.flags.String("target", "", "filter by guest OS")
	standalone := c.flags.Bool("standalone", false, "flatten backing disks")
	name := c.flags.String("name", "", "import as this name")
	diskOnly := c.flags.Bool("disk-only", false, "save without the memory of the running guest: smaller, but the guest boots on every restore")
	pos, err := c.parse()
	if err != nil {
		return nil, err
	}
	if len(pos) == 0 {
		return nil, errors.New("expected snapshot subcommand")
	}
	op, args := pos[0], pos[1:]
	ctx, d := c.ctx, c.daemon
	switch {
	case op == "save":
		sid, rest, err := c.operands(args, 1)
		if err != nil {
			return nil, err
		}
		return d.SaveSnapshot(ctx, sid, p.SnapshotSaveRequest{Name: c.outName(rest[0]), Description: *desc, DiskOnly: *diskOnly})
	case op == "list" && len(args) == 0:
		return d.ListSnapshots(ctx, p.TargetOS(*target))
	case op == "inspect" && len(args) == 1:
		return d.InspectSnapshot(ctx, args[0])
	case op == "delete" && len(args) == 1:
		return map[string]bool{"ok": true}, d.DeleteSnapshot(ctx, args[0])
	case op == "clone" && len(args) == 2:
		return d.CloneSnapshot(ctx, args[0], p.SnapshotCloneRequest{TargetName: args[1], Description: *desc})
	case op == "export" && len(args) == 2:
		path, err := filepath.Abs(args[1])
		if err != nil {
			return nil, err
		}
		return d.ExportSnapshot(ctx, args[0], p.SnapshotExportRequest{OutputPath: path, Standalone: *standalone})
	case op == "import" && len(args) == 1:
		path, err := filepath.Abs(args[0])
		if err != nil {
			return nil, err
		}
		return d.ImportSnapshot(ctx, p.SnapshotImportRequest{SourcePath: path, Name: *name})
	default:
		return nil, errors.New("invalid snapshot command or operands (see --help)")
	}
}

type versionReport struct {
	CLIVersion     string  `json:"cli_version"`
	Commit         string  `json:"commit"`
	GOOS           string  `json:"goos"`
	GOARCH         string  `json:"goarch"`
	DaemonVersion  *string `json:"daemon_version,omitempty"`
	DaemonMismatch bool    `json:"daemon_mismatch,omitempty"`
}

func (c *command) version() (any, error) {
	pos, err := c.parse()
	if err != nil {
		return nil, err
	}
	if len(pos) != 0 {
		return nil, errors.New("version takes no arguments")
	}
	info := version.Current()
	r := versionReport{CLIVersion: info.Version, Commit: info.Commit, GOOS: info.GOOS, GOARCH: info.GOARCH}
	socket := os.Getenv(p.EnvSocketPath)
	if socket == "" && os.Getenv(p.EnvDaemonURL) != "" {
		return r, nil // A configured remote host takes precedence over the default socket.
	}
	if socket == "" || strings.HasPrefix(socket, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return r, nil
		}
		if socket == "" {
			socket = filepath.Join(home, ".clivm", "clivmd.sock")
		} else {
			socket = filepath.Join(home, socket[2:])
		}
	}
	ctx, cancel := context.WithTimeout(c.ctx, 400*time.Millisecond)
	defer cancel()
	raw, err := client.NewForSocket(socket).Health(ctx)
	var health struct {
		Version string `json:"version"`
	}
	if err == nil && json.Unmarshal(raw, &health) == nil {
		r.DaemonVersion = &health.Version
		r.DaemonMismatch = health.Version != "" && health.Version != info.Version
	}
	return r, nil
}

func (c *command) upgrade() (any, error) {
	opts := upgrade.DefaultOptions()
	f := c.flags
	f.StringVar(&opts.TargetVersion, "version", "", "install a specific release tag")
	f.BoolVar(&opts.CheckOnly, "check", false, "check for updates without making changes")
	f.StringVar(&opts.DestDir, "dir", "", "destination for the binaries")
	f.StringVar(&opts.Repo, "repo", "", "GitHub repository (owner/name)")
	f.BoolVar(&opts.Force, "force", opts.Force, "reinstall the same version or replace a wrapper script")
	noSkills := f.Bool("no-skill-refresh", false, "leave installed agent skills unchanged")
	noRestart := f.Bool("no-restart", false, "leave idle daemons running")
	pos, err := c.parse()
	if err != nil {
		return nil, err
	}
	if len(pos) != 0 {
		return nil, errors.New("upgrade takes no positional arguments")
	}
	opts.RefreshSkills = !*noSkills
	opts.RestartIdleDaemons = !*noRestart
	return upgrade.Run(c.ctx, opts)
}
