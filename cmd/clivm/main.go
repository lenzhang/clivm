// Command clivm is the agent-facing client of clivmd.
package main

import (
	"clivm/internal/upgrade"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"clivm/internal/bootstrap"
	"clivm/internal/client"
	"clivm/internal/format"
	"clivm/internal/onboard"
	p "clivm/internal/protocol"
	"clivm/internal/share"
	"clivm/skills"
)

const usage = `clivm [--json] COMMAND [SESSION] [arguments] [flags]
Session precedence is explicit ID or --session, CLIVM_SESSION, .clivm/current_session.
SESSION is an ID, a name given with up --as, several as in sender,receiver (the command
runs for each at the same time), or all: every session started in this directory.
  version | --version | -v
  upgrade (alias update) [--check] [--version TAG] [--dir PATH] [--repo OWNER/NAME]
      [--force] [--no-skill-refresh] [--no-restart]
  doctor [--target OS] [--json]
  setup [--target all|OS] [--download] [--avd NAME] [--dir PATH] [--dry-run] [--force]
      [--emulator-url URL --sdk-url URL | --from-emulator-zip PATH --from-sdk-archive PATH]
  setup --target harmonyos --deveco DEVICE [--dir PATH] [--force]  (DevEco Studio's emulator)
  setup --target windows|harmonyos|android|ios --fast-start[=false]
      (clivm up continues a booted guest. ios: with --provider vphone)
  setup --target ios --vphone VPHONE.BUNDLE [--dir PATH]
      [--ios-version V | --iphone-ipsw FILE --cloudos-ipsw FILE]
      (virtual iPhones that run device builds, with clivm up --provider vphone)
  setup --interactive-daemon[=false]  (macOS: launchd starts clivmd, at normal priority)
  init [--dir PATH --overwrite]
  skill list | skill install (--all | --agent NAME) [--project | --global]
  template list [--dir DIR] | inspect PATH|NAME | pull SRC NAME [--dst DIR]
  template build --name NAME --target OS [--arch ARCH --out DIR]
      [--source PATH | --from-iso PATH | --from-ipsw PATH]
  template prepare --target windows --source TEMPLATE --name NAME [--out DIR]
      (--app-id ID --executable PATH [--root DIR]... | --guest-json FILE)
      [--virtio-win ISO | --download] [--helper EXE] [--disk-size 64G]
  template prepare --target macos --name NAME [--out DIR]
      (--ipsw FILE | --download | --source BUNDLE) [--helper PATH] [--disk-size 64G]
  template warm [SESSION] --name SNAP [--template-dir DIR]
  snapshot save [SESSION] NAME [--description TEXT] [--disk-only]
  snapshot list [--target OS] | snapshot inspect NAME | snapshot delete NAME
  snapshot clone SRC DST [--description TEXT]
  snapshot export NAME OUT.TAR.GZ|DIR [--standalone] | snapshot import SRC [--name NAME]
  up [recipe] [--target OS --provider NAME --snapshot NAME --app-id ID --artifact PATH] [--cold]
      Reports start=booted or start=continued (from saved memory, within seconds).
      --cold always boots: use it if the test depends on the boot itself.
      --as sender,receiver starts a guest for each name. If one fails the others end again.
  ps [--all] | capabilities | proc | down
  extend [SESSION] [--ttl 2h]         keep a session that would end soon
  ui [--interactive --find TEXT --within REF --since N --budget N]
  act [SESSION] tap REF|X,Y | type REF TEXT | key KEY | back | launch [APP]
  act [SESSION] swipe|scroll X1,Y1 X2,Y2
  act [SESSION] swipe|scroll (--from X,Y | --ref REF | --test-id ID | --name NAME) --to X,Y
      [--wait ack|settle --budget 300ms | --until kind:expr --timeout 5s]
  do FILE|- [--fail-fast=false]       events [--since CURSOR]
      A step with "on: NAME" runs in that session, so one batch can drive several.
  deploy PATH [--mode upgrade|reinstall|clean|hot]
  up and deploy accept --wait-stable 1s --wait-foreground APP --wait-visible TEXT --artifact-source LABEL
      Exit 2 preserves the session when startup verification fails.
  screenshot [SESSION] OUT.PNG [--som]
  record start [SESSION] [--fps 15] | record stop [SESSION] OUT.MP4 [--strip OUT.PNG]
  net status | mock --path PREFIX [--method M --status CODE --body JSON --delay-ms N --hits N]
  net clear | throttle normal|3g|weak|flaky|offline | record start|stop [FILE]
  net replay FILE | traces [--since SEQ]
  reset process|app-data|device|scenario
  state roots | state sql --db PATH QUERY
  fixture apply|verify NAME [--params JSON]
  clock freeze RFC3339 | clock advance DURATION
  share [--mode view-only|interactive --ttl 2h --lan[=IP]] | share --stop
  share --export-repro FILE | share --clear-repro
  control agent|human|view|resync
Run clivm COMMAND --help for command flags.`

type command struct {
	ctx     context.Context
	daemon  *client.Client
	args    []string
	flags   *flag.FlagSet
	session string
	json    bool
	failed  bool
	stdin   io.Reader
	input   []byte // what was read from stdin
	only    string // the session, for one of several
	fanned  bool
}

func newCommand(ctx context.Context, name string, args []string, in io.Reader, asJSON bool) *command {
	c := &command{ctx: ctx, args: args, stdin: in, json: asJSON, flags: flag.NewFlagSet(name, flag.ContinueOnError)}
	c.flags.SetOutput(io.Discard)
	c.flags.BoolVar(&c.json, "json", c.json, "print full JSON")
	switch name {
	case "doctor", "setup", "init", "skill", "version", "--version", "-v", "upgrade", "update":
	default:
		if cfg, err := bootstrap.LoadHostConfig(); err == nil {
			client.UseLaunchd = cfg.InteractiveDaemon
		}
		c.daemon = client.New()
		if name != "up" && name != "ps" {
			c.flags.StringVar(&c.session, "session", "", "session ID or name, several separated by commas, or all of this directory")
		}
	}
	return c
}

func main() {
	// A terminated prepare must still stop its VM and remove partial output.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, in io.Reader, out, stderr io.Writer) int {
	asJSON := len(args) > 0 && args[0] == "--json"
	if asJSON {
		args = args[1:]
	}
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(out, usage)
		return 0
	}
	name := args[0]
	c := newCommand(ctx, name, args[1:], in, asJSON)
	result, err := c.execute(name)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(out, usage)
		c.flags.SetOutput(out)
		c.flags.PrintDefaults()
		return 0
	}
	var many *several
	if errors.As(err, &many) {
		result, err = c.each(name, many.refs)
	}
	if o, ok := result.(outcomes); ok && err == nil {
		return o.print(c.json, out, stderr)
	}
	if !c.json {
		// JSON callers read expires_at. A line on stderr could break those
		// who join it with stdout.
		fmt.Fprint(stderr, c.ending())
	}
	if err != nil {
		if c.json {
			_ = json.NewEncoder(stderr).Encode(apiError(err))
		} else {
			fmt.Fprintln(stderr, "clivm:", err)
		}
		return 1
	}
	var text string
	if report, ok := result.(fmt.Stringer); ok && !c.json && (name == "doctor" || name == "setup") {
		text = report.String()
	} else {
		text, err = render(result, c.json)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintln(out, text)
	return exitCode(name, result, c.failed)
}

func exitCode(name string, result any, failed bool) int {
	if failed {
		return 2
	}
	switch v := result.(type) {
	case p.SessionInfo:
		if name == "up" && startupFailed(v.AppStatus, v.AppCheck) {
			return 2
		}
	case p.DeployResponse:
		if startupFailed(v.AppStatus, v.AppCheck) {
			return 2
		}
	case p.ActionResult:
		if format.Failed(v) {
			return 2
		}
	case p.BatchResult:
		if v.AbortedAt != 0 || v.Completed < v.Total || slices.ContainsFunc(v.StepResults, format.Failed) {
			return 2
		}
	}
	return 0
}

// parse allows interleaved flags and operands and preserves values following --.
func (c *command) parse() ([]string, error) {
	var pos []string
	args := c.args
	for len(args) > 0 {
		if args[0] == "--" {
			return append(pos, args[1:]...), nil
		}
		if !strings.HasPrefix(args[0], "-") || args[0] == "-" {
			pos = append(pos, args[0])
			args = args[1:]
			continue
		}
		if err := c.flags.Parse(args); err != nil {
			return nil, err
		}
		tail := c.flags.Args()
		if args[len(args)-len(tail)-1] == "--" {
			return append(pos, tail...), nil
		}
		args = tail
	}
	return pos, nil
}

// operands reserves n trailing operands and consumes an optional leading ID.
func (c *command) operands(pos []string, n int) (string, []string, error) {
	if len(pos) == n+1 && c.session == "" {
		c.session, pos = pos[0], pos[1:]
	}
	if len(pos) != n {
		return "", nil, fmt.Errorf("%s expects %d arguments after optional session (see --help)", c.flags.Name(), n)
	}
	id, err := c.resolve()
	return id, pos, err
}

// lanFlag is --lan, --lan=IP or --lan=false.
type lanFlag string

func (l *lanFlag) String() string { return string(*l) }
func (*lanFlag) IsBoolFlag() bool { return true }
func (l *lanFlag) Set(v string) error {
	switch v {
	case "true":
		v = share.LANAuto
	case "false":
		v = ""
	}
	*l = lanFlag(v)
	return nil
}

func (c *command) execute(name string) (any, error) {
	f, d, ctx := c.flags, c.daemon, c.ctx
	switch name {
	case "version", "--version", "-v":
		return c.version()
	case "upgrade", "update":
		return c.upgrade()
	case "doctor", "setup":
		target := f.String("target", "all", "all, harmonyos, android, ios, macos or windows")
		var opts bootstrap.SetupOptions
		var fastStart *bool
		var phone phoneOptions
		if name == "setup" {
			f.StringVar(&phone.tool, "vphone", "", "ios: build a virtual iPhone, which runs device builds (.ipa), with this VPhone.bundle of github.com/Lakr233/vphone-cli. It takes some ten minutes and 20 GB. Needs an M2 or newer")
			f.StringVar(&phone.firmware.Version, "ios-version", "", "with --vphone: the version of iOS to download from Apple, about 13 GB (default "+defaultPhoneVersion+")")
			f.StringVar(&phone.firmware.IPhoneIPSW, "iphone-ipsw", "", "with --vphone: file or URL of the iPhone's IPSW")
			f.StringVar(&phone.firmware.CloudOSIPSW, "cloudos-ipsw", "", "with --vphone: file or URL of the cloudOS IPSW for --iphone-ipsw")
			f.BoolVar(&opts.Download, "download", false, "allow large downloads with --target all (default uses local files and cache only). Explicit --target harmonyos or --target android downloads missing runtimes automatically")
			f.StringVar(&opts.AVD, "avd", "", "use this Android AVD instead of discovering or creating one")
			f.StringVar(&opts.Dir, "dir", "", "OpenHarmony install root, desktop template directory, or where virtual iPhones are kept (default ~/.clivm/vphone)")
			f.StringVar(&opts.DevEco, "deveco", "", "harmonyos: also offer a copy of this device of DevEco Studio's emulator. Stop the device first. --dir names its directory if DevEco keeps it elsewhere")
			f.StringVar(&opts.EmulatorURL, "emulator-url", "", "Oniro emulator ZIP URL")
			f.StringVar(&opts.SDKURL, "sdk-url", "", "OpenHarmony SDK tar.gz URL")
			f.StringVar(&opts.FromEmulatorZip, "from-emulator-zip", "", "local emulator ZIP")
			f.StringVar(&opts.FromSDKArchive, "from-sdk-archive", "", "local SDK tar.gz")
			f.BoolVar(&opts.DryRun, "dry-run", false, "show steps without downloads or writes")
			f.BoolVar(&opts.Force, "force", false, "re-extract installed images and tools")
			f.BoolFunc("interactive-daemon", "macOS: let launchd start clivmd, without the low priority of this terminal. macOS may ask again for access to external disks and the local network. =false starts it directly again", func(v string) error {
				on, err := strconv.ParseBool(v)
				opts.InteractiveDaemon = &on
				return err
			})
			f.BoolFunc("fast-start", "windows, harmonyos, android or ios (vphone): boot the template once and have clivm up continue that guest from its saved memory, within seconds. Run it again after a change of the template or an update of the emulator or macOS. =false boots every time again", func(v string) error {
				on, err := strconv.ParseBool(v)
				fastStart = &on
				return err
			})
		}
		pos, err := c.parse()
		if err != nil {
			return nil, err
		}
		if len(pos) != 0 {
			return nil, fmt.Errorf("%s takes flags only", name)
		}
		if name == "doctor" {
			report, err := bootstrap.Doctor(ctx, p.TargetOS(*target))
			if home, homeErr := os.UserHomeDir(); err == nil && homeErr == nil {
				report.OutdatedSkills, err = onboard.OutdatedSkills(skills.FS, home)
			}
			return report, err
		}
		opts.Target = p.TargetOS(*target)
		if fastStart != nil {
			if (bootstrap.SetupOptions{Target: opts.Target, DryRun: opts.DryRun}) != opts {
				return nil, errors.New("--fast-start takes only --target and --dry-run")
			}
			return c.fastStart(opts.Target, *fastStart, opts.DryRun)
		}
		if phone != (phoneOptions{}) {
			if err := phone.check(opts.Target); err != nil {
				return nil, err
			}
			if (bootstrap.SetupOptions{Target: opts.Target, Dir: opts.Dir, DryRun: opts.DryRun}) != opts {
				return nil, errors.New("--vphone takes only --target, --dir, --dry-run, --ios-version, --iphone-ipsw and --cloudos-ipsw")
			}
			return c.setupPhone(phone, opts.Dir, opts.DryRun)
		}
		report, err := bootstrap.Setup(ctx, opts)
		if report.Saved {
			// clivmd reads the host configuration when it starts.
			restart := upgrade.RestartIdleDaemons(ctx)
			report.Steps = append(report.Steps, restartLines(restart, "the saved configuration")...)
			for _, warning := range restart.Warnings {
				report.Steps = append(report.Steps, "Warning: "+warning)
			}
		}
		return report, err
	case "init":
		return c.initProject()
	case "skill":
		return c.skill()
	case "snapshot":
		return c.snapshot()
	case "template":
		return c.template()
	case "screenshot":
		return c.screenshot()
	case "record":
		return c.record()
	case "net":
		return c.network()
	case "up":
		return c.up()
	case "ps":
		all := f.Bool("all", false, "list sessions across all live local daemons")
		pos, err := c.parse()
		if err != nil {
			return nil, err
		}
		if len(pos) > 0 {
			return nil, errors.New("ps takes no arguments")
		}
		if *all {
			return client.AllSessions(ctx)
		}
		return d.Sessions(ctx)
	case "act":
		return c.act()
	case "do":
		return c.batch()
	case "state", "fixture", "clock":
		return c.nested(name)
	case "capabilities", "ui", "events", "proc", "deploy", "reset", "share", "control", "extend", "down":
	default:
		return nil, fmt.Errorf("unknown command %q (see clivm --help)", name)
	}
	var startup startupFlags
	var ui p.UIQuery
	var since uint64
	var value, mode, app, relay, holder string
	var stop, clearRepro bool
	var repro string
	var ttl time.Duration
	var viewers, lanPort int
	var lan lanFlag
	switch name {
	case "ui":
		f.StringVar(&ui.Scope, "scope", "focused", "focused, app or all")
		f.BoolVar(&ui.Interactive, "interactive", false, "interactive nodes only")
		f.StringVar(&ui.WithinRef, "within", "", "subtree ref")
		f.StringVar(&ui.FindText, "find", "", "match text")
		f.Uint64Var(&ui.SinceRev, "since", 0, "since UI revision")
		f.IntVar(&ui.TokenBudget, "budget", 500, "snapshot token budget")
	case "events":
		f.Uint64Var(&since, "since", 0, "event cursor")
	case "deploy":
		startup.bind(f)
		f.StringVar(&value, "artifact", "", "artifact path")
		f.StringVar(&mode, "mode", "upgrade", "upgrade, reinstall, clean or hot")
		f.StringVar(&app, "app-id", "", "app identifier")
	case "reset":
		f.StringVar(&value, "scope", "", "process, app-data, device or scenario")
	case "share":
		f.StringVar(&mode, "mode", "view-only", "view-only or interactive")
		f.DurationVar(&ttl, "ttl", 2*time.Hour, "lease duration")
		f.IntVar(&viewers, "max-viewers", 2, "viewer limit")
		f.StringVar(&relay, "relay-url", "", "relay URL")
		f.StringVar(&relay, "relay", "", "relay URL alias")
		f.Var(&lan, "lan", "open the link to the local network while the share lasts, at this computer's address or at the one named with --lan=IP. Without it only this computer can open the link. The connection is not encrypted")
		f.IntVar(&lanPort, "lan-port", 0, "with --lan: port to open (default 7332, or a free one if that is taken)")
		f.BoolVar(&stop, "stop", false, "revoke active share")
		f.StringVar(&repro, "export-repro", "", "write human actions as a replayable batch")
		f.BoolVar(&clearRepro, "clear-repro", false, "discard recorded input")
	case "extend":
		f.DurationVar(&ttl, "ttl", 0, "keep the session at least this long from now (default the time it was started with)")
	case "control":
		f.StringVar(&value, "owner", "", "target owner")
		f.StringVar(&holder, "holder", "", "control holder")
	}
	pos, err := c.parse()
	if err != nil {
		return nil, err
	}
	n := 0
	if name == "reset" && value == "" && len(pos) == 0 {
		value = string(p.ResetDevice)
	}
	if (name == "deploy" || name == "reset" || name == "control") && value == "" {
		n = 1
	}
	sid, pos, err := c.operands(pos, n)
	if err != nil {
		return nil, err
	}
	if n == 1 {
		value = pos[0]
	}
	switch name {
	case "capabilities":
		return d.Capabilities(ctx, sid)
	case "ui":
		return d.UI(ctx, sid, ui)
	case "events":
		return d.Events(ctx, sid, since)
	case "proc":
		return d.Proc(ctx, sid)
	case "deploy":
		if !slices.Contains([]string{"upgrade", "reinstall", "clean", "hot"}, mode) {
			return nil, errors.New("invalid deploy mode")
		}
		if err := startup.validate(); err != nil {
			return nil, err
		}
		return d.Deploy(ctx, sid, p.DeployRequest{
			ArtifactPath: localArtifact(value), Mode: p.DeployMode(mode), AppID: app,
			WaitStableMS: int(startup.stable.Milliseconds()), WaitForeground: startup.foreground,
			WaitVisible: startup.visible, ArtifactSource: startup.source,
		})
	case "reset":
		if !slices.Contains([]string{"process", "app-data", "device", "scenario"}, value) {
			return nil, errors.New("invalid reset scope")
		}
		return d.Reset(ctx, sid, p.ResetRequest{Scope: p.ResetScope(value)})
	case "share":
		if stop && (clearRepro || repro != "") || clearRepro && repro != "" {
			return nil, errors.New("choose one share operation")
		}
		if clearRepro {
			return d.ClearShareRepro(ctx, sid)
		}
		if repro != "" {
			r, err := d.ExportShareRepro(ctx, sid)
			if err != nil {
				return nil, err
			}
			r.SavedPath = c.outFile(repro)
			return r, saveEvidence(r.SavedPath, []byte(r.YAML))
		}
		if stop {
			return d.StopShare(ctx, sid)
		}
		if (mode != "view-only" && mode != "interactive") || ttl < time.Second || viewers < 1 {
			return nil, errors.New("invalid share mode, ttl or viewer count")
		}
		if lanPort != 0 && lan == "" {
			return nil, errors.New("--lan-port requires --lan")
		}
		return d.Share(ctx, sid, p.ShareRequest{Mode: p.ShareMode(mode), TTLSeconds: int(ttl / time.Second), MaxViewers: viewers, RelayURL: relay, LAN: string(lan), LANPort: lanPort})
	case "extend":
		if ttl != 0 && ttl < time.Second {
			return nil, errors.New("session ttl must be at least 1s")
		}
		return d.Extend(ctx, sid, p.ExtendRequest{TTLSeconds: int(ttl / time.Second)})
	case "control":
		owners := map[string]p.ControlOwner{"agent": p.OwnerAgentControl, "human": p.OwnerHumanControl, "view": p.OwnerHumanViewOnly, "resync": p.OwnerResyncUI}
		owner := owners[value]
		for _, v := range owners {
			if value == string(v) {
				owner = v
			}
		}
		if owner == "" {
			return nil, errors.New("invalid control owner")
		}
		return d.Control(ctx, sid, p.ControlRequest{TargetOwner: owner, Holder: holder})
	case "down":
		v, err := d.Down(ctx, sid)
		if err != nil {
			return nil, err
		}
		return v, client.ForgetSession(cmp.Or(v.SessionID, sid))
	}
	return nil, errors.New("unhandled command")
}

func list(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' })
}

type startupFlags struct {
	stable                      time.Duration
	foreground, visible, source string
}

func (s *startupFlags) bind(f *flag.FlagSet) {
	f.DurationVar(&s.stable, "wait-stable", time.Second, "watch the main process after launch (0 for one check)")
	f.StringVar(&s.foreground, "wait-foreground", "", "expected foreground app or window")
	f.StringVar(&s.visible, "wait-visible", "", "expected visible text")
	f.StringVar(&s.source, "artifact-source", "", "artifact source label")
}

func (s startupFlags) validate() error {
	if s.stable < 0 || s.stable%time.Millisecond != 0 || int64(int(s.stable.Milliseconds())) != s.stable.Milliseconds() {
		return errors.New("--wait-stable must be a non-negative whole number of milliseconds")
	}
	return nil
}

func startupFailed(status p.AppStatus, check *p.AppHealthReport) bool {
	return status == p.AppStatusCrashedOnLaunch || status == p.AppStatusExited || check != nil && check.FailureReason != ""
}

// The local daemon can run in a different workspace. Preserve remote paths
// and synthetic build identifiers that don't refer to a local artifact.
func localArtifact(path string) string {
	if path != "" && !filepath.IsAbs(path) && (os.Getenv(p.EnvSocketPath) != "" || os.Getenv(p.EnvDaemonURL) == "") {
		if _, err := os.Stat(path); err == nil {
			if abs, err := filepath.Abs(path); err == nil {
				return abs
			}
		}
	}
	return path
}

func (c *command) up() (any, error) {
	var req p.UpRequest
	f := c.flags
	var startup startupFlags
	startup.bind(f)
	target := f.String("target", "", "guest OS")
	recipe := f.String("recipe", "", "recipe file (defaults to clivm.yaml if present)")
	require := f.String("require", "", "required capabilities, comma separated")
	ttl := f.Duration("ttl", 0, "session lease duration")
	as := f.String("as", "", "name for the session, to use instead of its ID in this directory. Several names, as in sender,receiver, start that many equal guests at the same time")
	req.Headless = f.Bool("headless", true, "start in background")
	f.StringVar(&req.Name, "name", "", "environment name")
	f.StringVar(&req.Snapshot, "snapshot", "", "start from saved snapshot")
	f.BoolVar(&req.Cold, "cold", false, "boot the guest, from the template or the disk of --snapshot, instead of continuing one from its saved memory")
	f.StringVar(&req.Provider, "provider", "", "runtime provider")
	f.StringVar(&req.AppID, "app-id", "", "app identifier")
	f.StringVar(&req.ArtifactPath, "artifact", "", "artifact path")
	pos, err := c.parse()
	if err != nil {
		return nil, err
	}
	if len(pos) > 1 || len(pos) == 1 && *recipe != "" {
		return nil, errors.New("expected one recipe path")
	}
	if len(pos) == 1 {
		*recipe = pos[0]
	}
	if *recipe == "" {
		if _, err := os.Stat("clivm.yaml"); err == nil {
			*recipe = "clivm.yaml"
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	if *recipe != "" {
		data, err := os.ReadFile(*recipe)
		if err != nil {
			return nil, err
		}
		r, err := client.ParseRecipe(data)
		if err != nil {
			return nil, err
		}
		if req.Snapshot != "" && req.ArtifactPath == "" {
			r.ArtifactPath = ""
		}
		r.ArtifactPath = localArtifact(r.ArtifactPath)
		req.Recipe = &r
		req.RecipePath = *recipe
	}
	if err := startup.validate(); err != nil {
		return nil, err
	}
	req.WorkspaceDir, err = os.Getwd()
	if err != nil {
		return nil, err
	}
	req.ArtifactPath = localArtifact(req.ArtifactPath)
	req.WaitStableMS, req.WaitForeground = int(startup.stable.Milliseconds()), startup.foreground
	req.WaitVisible, req.ArtifactSource = startup.visible, startup.source
	req.Target = p.TargetOS(*target)
	req.RequireCapabilities = list(*require)
	if *ttl != 0 && *ttl < time.Second {
		return nil, errors.New("session ttl must be at least 1s")
	}
	req.LeaseTTLSeconds = int(*ttl / time.Second)
	if names := list(*as); len(names) > 1 {
		return c.upSeveral(req, names)
	} else if len(names) == 1 {
		req.SessionName = names[0]
	}
	s, err := c.daemon.Up(c.ctx, req)
	if err != nil {
		return nil, err
	}
	if err := client.SaveSession(s.Identity.SessionID); err != nil {
		return nil, fmt.Errorf("session %q created but binding failed: %w", s.Identity.SessionID, err)
	}
	return s, nil
}
