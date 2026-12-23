package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/adapters/apple"
	harmonyadapter "clivm/internal/adapters/harmony"
	"clivm/internal/adapters/windows"
	"clivm/internal/bootstrap"
	"clivm/internal/daemon"
	"clivm/internal/inject"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
	androidprov "clivm/internal/providers/android"
	"clivm/internal/providers/apksim"
	"clivm/internal/providers/darwin"
	harmonyprov "clivm/internal/providers/harmony"
	"clivm/internal/providers/qemu"
	"clivm/internal/providers/torture"
	"clivm/internal/providers/unixnu"
	"clivm/internal/providers/vphone"
	"clivm/internal/share"
	"clivm/internal/storage"
	"clivm/sdk/app-bridge/goclient"
)

type shareAdapter struct {
	*share.Manager
}

func (s shareAdapter) StartShare(ctx context.Context, sess p.SessionInfo, adapter adapters.DeviceAdapter, cfg p.ShareConfig, onControl func(p.ControlOwner) error) (*p.ShareLease, error) {
	return s.Manager.StartShare(ctx, sess, adapter, cfg, share.ControlCallback(onControl))
}

func appBridgeFactory(_ context.Context, h *providers.InstanceHandle) (adapters.AppAdapter, error) {
	if h == nil || !strings.HasPrefix(h.AppBridgeAddr, "http://") && !strings.HasPrefix(h.AppBridgeAddr, "https://") {
		return nil, nil
	}
	return goclient.New(h.AppBridgeAddr), nil
}

func buildDefaultRegistry(shareMgr *share.Manager) daemon.Registry {
	return buildRegistry(shareMgr, unixnuConfigFromEnv())
}

func buildRegistry(shareMgr *share.Manager, cfg unixnu.Config) daemon.Registry {
	return buildTieredRegistry(shareMgr, cfg, storage.ResolveTierConfig())
}

// The daemon supplies identity and recipe. Fill in missing storage paths here
// while retaining per-request overrides and provider-specific templates.
type tieredProvider struct {
	providers.RuntimeProvider
	work, template string
}

func (r tieredProvider) TemplateDir() string { return r.template }

// Unwrap gives access to the optional interfaces that r does not forward.
func (r tieredProvider) Unwrap() providers.RuntimeProvider { return r.RuntimeProvider }

func (r tieredProvider) SaveSnapshot(ctx context.Context, id, dir string, opts providers.SnapshotSaveOptions) (providers.SnapshotArtifact, error) {
	saver, ok := r.RuntimeProvider.(providers.SnapshotProvider)
	if !ok {
		return providers.SnapshotArtifact{}, errors.ErrUnsupported
	}
	return saver.SaveSnapshot(ctx, id, dir, opts)
}

func (r tieredProvider) SaveWarmSnapshot(ctx context.Context, id, name string) error {
	saver, ok := r.RuntimeProvider.(providers.WarmSnapshotSaver)
	if !ok {
		return errors.ErrUnsupported
	}
	return saver.SaveWarmSnapshot(ctx, id, name)
}

func (r tieredProvider) Available() error {
	if a, ok := r.RuntimeProvider.(providers.Availability); ok {
		return a.Available()
	}
	return nil
}

// ResetScopes returns nil when the provider does not list its scopes.
func (r tieredProvider) ResetScopes() []p.ResetScope {
	if s, ok := r.RuntimeProvider.(providers.ResetScoper); ok {
		return s.ResetScopes()
	}
	return nil
}

func (r tieredProvider) CaptureFrame(ctx context.Context, id string) ([]byte, int, int, error) {
	display, ok := r.RuntimeProvider.(providers.DisplayCapturer)
	if !ok {
		return nil, 0, 0, errors.ErrUnsupported
	}
	return display.CaptureFrame(ctx, id)
}

func (r tieredProvider) Create(ctx context.Context, spec providers.InstanceSpec) (*providers.InstanceHandle, error) {
	if spec.WorkDir == "" {
		spec.WorkDir = r.work
	}
	if spec.TemplateDir == "" {
		spec.TemplateDir = r.template
	}
	h, err := r.RuntimeProvider.Create(ctx, spec)
	if err == nil && h != nil && h.ProviderName == "deveco-emu" {
		h.Metadata["app_id"] = spec.Recipe.AppID
	}
	return h, err
}

func buildTieredRegistry(shareMgr *share.Manager, cfg unixnu.Config, tiers storage.TierConfig) daemon.Registry {
	reg := daemon.Registry{Release: map[string]func(string) error{}}
	saved, err := bootstrap.LoadHostConfig()
	if err != nil {
		log.Printf("Ignoring host config: %v", err)
	}
	// Read on every start, so that clivm setup --fast-start takes effect at
	// once.
	reg.FastStart = func(target p.TargetOS) string {
		cfg, err := bootstrap.LoadHostConfig()
		if err != nil {
			log.Printf("Ignoring host config: %v", err)
		}
		if name := cfg.FastStart(target); name != nil {
			return *name
		}
		return ""
	}
	host := saved.Effective()
	// A VZ bundle goes to apple-vz, anything else to unixnu-virt.
	vzTemplate := ""
	if host.MacOSTemplate != "" && darwin.IsVZBundle(host.MacOSTemplate) {
		vzTemplate = host.MacOSTemplate
	} else if host.MacOSTemplate != "" && (cfg.TemplateDir == "" || cfg.TemplateDir == tiers.TemplateRoot) {
		cfg.TemplateDir = host.MacOSTemplate
	}
	runtimeFor := func(provider providers.RuntimeProvider, template string) daemon.RuntimeFactory {
		return func() providers.RuntimeProvider {
			return tieredProvider{provider, tiers.EphemeralRoot, template}
		}
	}
	if shareMgr != nil {
		reg.Share = shareAdapter{shareMgr}
	}

	// 1. iOS Simulator (apple-simctl)
	if udid := host.IOSTemplateUDID; udid != "" {
		simProv := darwin.NewSimctlProvider(udid)
		reg.Release["apple-simctl"] = simProv.ReleaseSnapshot
		reg.Register(
			runtimeFor(simProv, ""),
			func(_ context.Context, h *providers.InstanceHandle) (adapters.DeviceAdapter, error) {
				sim, err := simProv.Adapter(h.InstanceID)
				if err != nil {
					return nil, err
				}
				if path := strings.TrimSpace(os.Getenv("CLIVM_DARWIN_INJECT_DYLIB")); path != "" {
					if err := inject.ValidateDylib(path); err != nil {
						return nil, err
					}
					// Simulator apps share the host loopback namespace.
					ln, err := net.Listen("tcp4", "127.0.0.1:0")
					if err != nil {
						return nil, err
					}
					defer ln.Close()
					sim.Injection = &inject.DarwinInjectConfig{DylibPath: path, BridgePort: ln.Addr().(*net.TCPAddr).Port, Epoch: 1}
					h.AppBridgeAddr = "http://" + ln.Addr().String()
				}
				return sim, nil
			},
			appBridgeFactory,
		)
	}

	// 2. Android Emulator (android-avd, strictly emulator-<port> only)
	if avd := host.AndroidAVD; avd != "" {
		var portMu sync.Mutex
		basePort := 5554
		if raw := os.Getenv("CLIVM_ANDROID_BASE_PORT"); raw != "" {
			if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 5554 {
				basePort = parsed
			}
		}
		ports := androidprov.NewPortPool(basePort)
		byInstance := make(map[string]*androidprov.Provider)
		reg.Register(
			func() providers.RuntimeProvider {
				// Construction has no side effects: ports are assigned in
				// Create and recycled in Destroy. NewProviderWithPorts reads
				// CLIVM_ANDROID_SNAPSHOT; its adapter reads
				// CLIVM_ANDROID_FASTUI_JAR and connects lazily after boot.
				ap := androidprov.NewProviderWithPorts(avd, ports)
				tracked := &trackedAndroidProvider{Provider: ap, mu: &portMu, index: byInstance}
				return tieredProvider{tracked, tiers.EphemeralRoot, ""}
			},
			func(ctx context.Context, h *providers.InstanceHandle) (adapters.DeviceAdapter, error) {
				portMu.Lock()
				ap := byInstance[h.InstanceID]
				portMu.Unlock()
				if ap == nil {
					return nil, os.ErrNotExist
				}
				a, err := ap.Adapter(h.InstanceID)
				if err != nil {
					return nil, err
				}
				if host.AndroidFastUIJar != "" && os.Getenv("CLIVM_ANDROID_FASTUI_JAR") == "" {
					// FastUI is optional. Keep the normal UI fallback if startup fails.
					_ = a.EnableFastUI(ctx, host.AndroidFastUIJar)
				}
				if a.AutoInject {
					h.AppBridgeAddr, err = a.ForwardAppBridge(ctx)
					if err != nil {
						return nil, err
					}
				}
				return a, nil
			},
			appBridgeFactory,
		)
	}

	// Single Android apps without a device, for requests that ask for it.
	simState := filepath.Join(tiers.EphemeralRoot, "apksim")
	if home, err := os.UserHomeDir(); err == nil {
		simState = filepath.Join(home, ".clivm", "apksim")
	}
	sim := apksim.New(bootstrap.FindApksim(), simState)
	reg.Register(
		runtimeFor(sim, ""),
		func(_ context.Context, h *providers.InstanceHandle) (adapters.DeviceAdapter, error) {
			return sim.Adapter(h.InstanceID)
		},
		nil,
	)

	// Virtual iPhones, which run device builds, for requests that ask for them.
	phones := vphone.New(bootstrap.VPhoneConfig(host))
	reg.Release[vphone.Name] = phones.ReleaseSnapshot
	reg.Register(
		runtimeFor(phones, ""),
		func(_ context.Context, h *providers.InstanceHandle) (adapters.DeviceAdapter, error) {
			return phones.Adapter(h.InstanceID)
		},
		nil,
	)

	// 3. macOS Native VM (apple-vz, <=2 concurrent slot guard)
	vzProv := darwin.NewVZProvider(nil)
	if binary := vzRunnerBinary(); binary != "" {
		vzProv.Runner = darwin.NewProcessRunner(binary)
		if vzTemplate != "" {
			vzProv.RunnerError = darwin.CheckRunner(context.Background(), binary)
		}
	}
	vzProv.Template = vzTemplate
	reg.Register(
		runtimeFor(vzProv, vzTemplate),
		func(_ context.Context, h *providers.InstanceHandle) (adapters.DeviceAdapter, error) {
			id := h.InstanceID
			if _, err := vzProv.Bridge(id); err != nil {
				return nil, err
			}
			// A device reset starts a new runner with new sockets. Dialing
			// through the provider follows it.
			bridge := apple.GuestBridge{Dial: func(ctx context.Context) (net.Conn, error) {
				current, err := vzProv.Bridge(id)
				if err != nil {
					return nil, err
				}
				return current.Dial(ctx)
			}}
			appID := ""
			if h.Metadata != nil {
				appID = h.Metadata["app_id"]
			}
			adapter := apple.NewMacOSGuestAdapter(bridge, appID)
			adapter.Display = func(ctx context.Context) ([]byte, int, int, error) { return vzProv.CaptureFrame(ctx, id) }
			return adapter, nil
		},
		appBridgeFactory,
	)

	// Keep apple-vz first for callers that don't explicitly select unixnu-virt.
	if cfg.TemplateDir != "" || cfg.Template != (unixnu.TemplateBundle{}) {
		// ResolveTemplate discovers the backend-specific edk2 names on its own.
		if cfg.TemplateDir != "" && cfg.Template.FirmwarePath == "" {
			path := filepath.Join(cfg.TemplateDir, "edk2.fd")
			if _, err := os.Lstat(path); err == nil {
				cfg.Template.FirmwarePath = path
			}
		}
		if cfg.GuestProbe == nil {
			cfg.GuestProbe = probeUnixnuGuest
		}
		prov := &unixnuProvider{unixnu.NewProvider(cfg)}
		reg.Register(
			runtimeFor(prov, cfg.TemplateDir),
			func(_ context.Context, h *providers.InstanceHandle) (adapters.DeviceAdapter, error) {
				bridge, err := unixnuGuestBridge(h.ControlEndpoint)
				if err != nil {
					return nil, err
				}
				return apple.NewMacOSGuestAdapter(bridge, h.Metadata["app_id"]), nil
			},
			appBridgeFactory,
		)
	}

	// 4. Windows 11 ARM64 VM (qemu-hvf-win + swtpm + Session-0-aware UIA helper)
	winDir := tiers.TemplateRoot
	if saved.WindowsTemplate != "" {
		winDir = saved.WindowsTemplate
	}
	if dir := strings.TrimSpace(os.Getenv("CLIVM_WINDOWS_TEMPLATE_DIR")); dir != "" {
		winDir = dir
	}
	qcfg, template := qemuConfigFromEnv(winDir)
	registerQEMU := func(config qemu.Config, dir string) {
		prov := qemu.NewWindowsHVFProvider(config)
		reg.Register(runtimeFor(prov, dir),
			func(_ context.Context, h *providers.InstanceHandle) (adapters.DeviceAdapter, error) {
				helper := windows.NewWindowsAdapter(&windows.Client{Address: h.ControlEndpoint}, p.EnvironmentRecipe{
					Target: h.Target, AppID: h.Metadata["app_id"],
				})
				helper.Live = func(ctx context.Context) (adapters.LiveSession, error) {
					return prov.OpenLive(ctx, h.InstanceID)
				}
				if h.Target == p.TargetWindows {
					return helper, nil
				}
				return &qmpDisplay{WindowsAdapter: helper, provider: prov, id: h.InstanceID}, nil
			}, appBridgeFactory)
	}
	if qcfg.KernelPath != "" {
		// Keep the Windows registration independent of the verification guest.
		firmware := strings.TrimSpace(os.Getenv("CLIVM_WIN_FIRMWARE"))
		if firmware == "" {
			firmware = qcfg.Firmware
		}
		if firmware == "" {
			firmware = saved.WindowsFirmware
		}
		if firmware == "" {
			firmware = bootstrap.WindowsFirmware(winDir)
		}
		registerQEMU(qemu.Config{Firmware: firmware, Probe: windows.ProbeGuest, Reach: windows.ReachGuest, SyncClock: windows.SyncGuestClock}, winDir)
		if template != "" {
			registerQEMU(qcfg, template)
		}
	} else {
		if qcfg.Firmware == "" {
			qcfg.Firmware = saved.WindowsFirmware
		}
		if qcfg.Firmware == "" {
			qcfg.Firmware = bootstrap.WindowsFirmware(template)
		}
		registerQEMU(qcfg, template)
	}

	// Select the local image before optional DevEco or the synthetic provider.
	if img, _ := harmonyprov.ResolveImages(host.OpenHarmonyDir); img.Kernel != "" {
		ohos := harmonyprov.NewOpenHarmonyQEMUProvider(openHarmonyConfigFromEnv(host.HDCPath))
		reg.Register(runtimeFor(ohos, host.OpenHarmonyDir),
			func(_ context.Context, h *providers.InstanceHandle) (adapters.DeviceAdapter, error) {
				appID := h.Metadata["app_id"]
				if appID == "" {
					appID = "com.example.app"
				}
				hdc, err := ohos.HDC(h.InstanceID)
				if err != nil {
					return nil, err
				}
				a, err := harmonyadapter.NewHarmonyAdapter(hdc,
					p.EnvironmentRecipe{Target: h.Target, AppID: appID})
				if err != nil {
					return nil, err
				}
				a.FallbackFrame = func(ctx context.Context) ([]byte, error) {
					return ohos.ScreendumpPNG(ctx, h.InstanceID)
				}
				a.Live = func(ctx context.Context) (adapters.LiveSession, error) {
					return ohos.OpenLive(ctx, h.InstanceID)
				}
				return a, nil
			}, appBridgeFactory)
	}

	// 5. HarmonyOS NEXT Emulator (deveco-emu + emulator-only hdc/uitest)
	if hmName := host.DevEcoDevice; hmName != "" {
		template := os.Getenv("CLIVM_TEMPLATE_DIR") // reported if the device is nowhere
		if dir, err := harmonyprov.FindDevice(hmName, template, host.DevEcoDir, harmonyprov.DeviceDir()); err == nil {
			template = dir
		} else if template == "" {
			template = filepath.Join(harmonyprov.DeviceDir(), hmName)
		}
		hmProv := harmonyprov.NewHarmonyProvider(harmonyprov.Config{
			Name:      hmName,
			ImageRoot: os.Getenv("CLIVM_HARMONY_IMAGE_ROOT"),
			// The DevEco guest's clock can be seconds off and cannot be set.
			MaxClockSkewMS: int64(envNumber("CLIVM_HARMONY_MAX_CLOCK_SKEW_MS", 1000, 600000)),
			VerifyGuest:    harmonyadapter.VerifyDevEcoGuest,
		})
		reg.Register(
			runtimeFor(hmProv, template),
			func(_ context.Context, h *providers.InstanceHandle) (adapters.DeviceAdapter, error) {
				appID := "com.example.app"
				if h.Metadata != nil && h.Metadata["app_id"] != "" {
					appID = h.Metadata["app_id"]
				}
				a, err := harmonyadapter.NewHarmonyAdapter(harmonyprov.HDC{Path: h.Metadata["hdc"], Target: h.ControlEndpoint}, p.EnvironmentRecipe{
					Target: p.TargetHarmonyOS,
					AppID:  appID,
				})
				if err != nil {
					return nil, err
				}
				a.SharedFrames, err = harmonyprov.SharedFramesName(h.ControlEndpoint)
				return a, err
			},
			appBridgeFactory,
		)
	}

	// 6. Built-in Ground-Truth Torture Provider (supports all 5 target OSes for self-test & CI)
	tortureProv := torture.NewProvider()
	reg.Register(
		runtimeFor(tortureProv, ""),
		func(_ context.Context, h *providers.InstanceHandle) (adapters.DeviceAdapter, error) {
			return tortureProv.Instance(h.InstanceID)
		},
		func(_ context.Context, h *providers.InstanceHandle) (adapters.AppAdapter, error) {
			return tortureProv.Instance(h.InstanceID)
		},
	)

	return reg
}

func qemuConfigFromEnv(template string) (qemu.Config, string) {
	if dir := strings.TrimSpace(os.Getenv("CLIVM_QEMU_TEMPLATE_DIR")); dir != "" {
		template = dir
	}
	cfg, err := qemu.ConfigFromEnv()
	if err != nil {
		log.Printf("Ignoring CLIVM_QEMU_EXTRA_ARGS: %v", err)
	}
	cfg.Probe, cfg.Reach, cfg.SyncClock = windows.ProbeGuest, windows.ReachGuest, windows.SyncGuestClock
	cfg.BootTimeout = envDuration("CLIVM_QEMU_BOOT_TIMEOUT")
	return cfg, template
}

// Direct-boot guests use the same JSON-RPC probe contract, but their display
// comes directly from QMP. Do not advertise Windows desktop capabilities.
type qmpDisplay struct {
	*windows.WindowsAdapter
	provider *qemu.WindowsHVFProvider
	id       string
	frame    atomic.Uint64
}

func (*qmpDisplay) Name() string { return "qemu-qmp" }

func (*qmpDisplay) Capabilities(context.Context) map[string]p.CapabilityDescriptor {
	return map[string]p.CapabilityDescriptor{"frame": {Status: p.CapAvailable, Source: "QMP"}}
}

func (d *qmpDisplay) CaptureFrame(ctx context.Context, epoch uint64) (*p.FramePacket, error) {
	data, w, h, err := d.provider.CaptureFrame(ctx, d.id)
	if err != nil {
		return nil, err
	}
	return &p.FramePacket{Epoch: epoch, FrameID: d.frame.Add(1), Format: "png", Width: w, Height: h,
		Scale: 1, Data: data, Captured: time.Now()}, nil
}

// vzRunnerBinary finds clivm-vz-runner: CLIVM_VZ_RUNNER, next to clivmd,
// in ~/.clivm/bin, then on PATH.
func vzRunnerBinary() string {
	const name = "clivm-vz-runner"
	if path := strings.TrimSpace(os.Getenv("CLIVM_VZ_RUNNER")); path != "" {
		return path
	}
	var dirs []string
	if self, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Dir(self))
	}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".clivm", "bin"))
	}
	for _, dir := range dirs {
		path := filepath.Join(dir, name)
		if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() && st.Mode()&0111 != 0 {
			return path
		}
	}
	path, _ := exec.LookPath(name)
	return path
}

func unixnuConfigFromEnv() unixnu.Config {
	dir := strings.TrimSpace(os.Getenv("CLIVM_UNIXNU_TEMPLATE_DIR"))
	if dir == "" {
		dir = storage.ResolveTierConfig().TemplateRoot
	}
	cpus, _ := strconv.Atoi(strings.TrimSpace(os.Getenv("CLIVM_UNIXNU_CPUS")))
	memory, _ := strconv.Atoi(strings.TrimSpace(os.Getenv("CLIVM_UNIXNU_MEMORY_MIB")))
	cfg := unixnu.Config{
		TemplateDir: dir,
		OverlayMode: strings.TrimSpace(os.Getenv("CLIVM_UNIXNU_OVERLAY_MODE")),
		Backend:     unixnu.Backend(strings.TrimSpace(os.Getenv("CLIVM_UNIXNU_BACKEND"))),
		CPUs:        cpus,
		MemoryMiB:   memory,
		EnableKSM:   strings.TrimSpace(os.Getenv("CLIVM_UNIXNU_KSM")) == "1",
		// Create rejects an unknown GPU, a malformed resolution and extra
		// options that open a window or replace the managed endpoints.
		GPU:        strings.ToLower(strings.TrimSpace(os.Getenv("CLIVM_UNIXNU_GPU"))),
		Resolution: strings.TrimSpace(os.Getenv("CLIVM_UNIXNU_RESOLUTION")),
	}
	if extra := os.Getenv("CLIVM_UNIXNU_EXTRA_ARGS"); strings.TrimSpace(extra) != "" {
		args, err := providers.SplitArgs(extra)
		if err != nil {
			log.Printf("Ignoring CLIVM_UNIXNU_EXTRA_ARGS: %v", err)
		}
		cfg.ExtraArgs = args
	}
	return cfg
}

// envNumber returns 0 for a variable that is unset or out of range.
func envNumber(key string, low, high int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < low || n > high {
		log.Printf("Ignoring %s=%q: expected a whole number from %d to %d", key, v, low, high)
		return 0
	}
	return n
}

// envDuration accepts a Go duration such as 10m, or whole seconds. It returns
// 0 for a variable that is unset or under ten seconds.
func envDuration(key string) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return 0
	}
	d, err := time.ParseDuration(v)
	if n, e := strconv.Atoi(v); e == nil {
		d, err = time.Duration(n)*time.Second, nil
	}
	if err != nil || d < 10*time.Second {
		log.Printf("Ignoring %s=%q: expected a duration of at least 10s, such as 10m or 600", key, v)
		return 0
	}
	return d
}

// openHarmonyConfigFromEnv reads the optional CLIVM_OPENHARMONY_* sizes and
// boot timeout. An invalid value is logged and the default is kept.
func openHarmonyConfigFromEnv(hdcPath string) harmonyprov.OpenHarmonyQEMUConfig {
	cfg := harmonyprov.OpenHarmonyQEMUConfig{HDCPath: hdcPath}
	if v := strings.TrimSpace(os.Getenv("CLIVM_OPENHARMONY_RESOLUTION")); v != "" {
		if w, h, err := qemu.ParseResolution(v); err != nil {
			log.Printf("Ignoring CLIVM_OPENHARMONY_RESOLUTION: %v", err)
		} else {
			cfg.Width, cfg.Height = w, h
		}
	}
	cfg.CPUs = envNumber("CLIVM_OPENHARMONY_CPUS", 2, 256)
	cfg.MemoryMiB = envNumber("CLIVM_OPENHARMONY_MEMORY_MIB", 1024, 1<<20)
	cfg.BootTimeout = envDuration("CLIVM_OPENHARMONY_BOOT_TIMEOUT")
	return cfg
}

// Adapt the provider's handle to the device and App Bridge factory contracts.
type unixnuProvider struct{ *unixnu.Provider }

func (u *unixnuProvider) Create(ctx context.Context, spec providers.InstanceSpec) (*providers.InstanceHandle, error) {
	h, err := u.Provider.Create(ctx, spec)
	if err != nil {
		return nil, err
	}
	h.Metadata["app_id"] = spec.Recipe.AppID
	if addr, err := netip.ParseAddrPort(h.AppBridgeAddr); err == nil && addr.Addr().IsLoopback() {
		h.AppBridgeAddr = "http://" + h.AppBridgeAddr
	}
	return h, nil
}

func unixnuGuestBridge(endpoint string) (apple.GuestBridge, error) {
	network, address := "unix", strings.TrimPrefix(endpoint, "unix://")
	address = strings.TrimPrefix(address, "unix:")
	if address == "" {
		return apple.GuestBridge{}, errors.New("empty UniXNU guest endpoint")
	}
	if !filepath.IsAbs(address) && strings.Contains(address, ":") {
		network, address = "tcp", strings.TrimPrefix(endpoint, "tcp://")
		addr, err := netip.ParseAddrPort(address)
		if err != nil || !addr.Addr().IsLoopback() || addr.Port() == 0 {
			return apple.GuestBridge{}, fmt.Errorf("invalid UniXNU guest endpoint %q", endpoint)
		}
	}
	return apple.GuestBridge{Dial: func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}}, nil
}

func probeUnixnuGuest(ctx context.Context, endpoint string) (providers.BarrierReport, error) {
	bridge, err := unixnuGuestBridge(endpoint)
	if err != nil {
		return providers.BarrierReport{}, err
	}
	// QMP can report running before the guest HTTP helper accepts connections.
	// Retry transport errors within the provider's boot deadline only.
	for attempts := 1; ; attempts++ {
		var report struct {
			providers.BarrierReport
			Protocol   int    `json:"protocol"`
			ClockError string `json:"clock_error"`
		}
		// The emulated RTC only keeps the guest clock to the second. The
		// host sets it after the barrier, from round-trip measurements.
		err := bridge.Call(ctx, "POST", "/barrier", apple.BarrierBody(), &report)
		var transportErr *url.Error
		if !errors.As(err, &transportErr) {
			if err == nil && report.Protocol >= 2 {
				skew, cerr := bridge.SyncClock(ctx, report.Protocol)
				if cerr == nil || skew != 0 {
					report.ClockSkewMS = skew
				}
				if cerr != nil && report.ClockError == "" {
					report.ClockError = cerr.Error()
				}
				if (report.ClockSkewMS < -1000 || report.ClockSkewMS > 1000) && report.ClockError != "" && report.FailureReason == "" {
					report.FailureReason = fmt.Sprintf("guest clock skew %d ms; the helper could not set the clock: %s", report.ClockSkewMS, report.ClockError)
				}
			}
			return report.BarrierReport, err
		}
		select {
		case <-ctx.Done():
			return providers.BarrierReport{}, errors.Join(ctx.Err(), &unixnu.GuestUnreachableError{Attempts: attempts, Err: err})
		case <-time.After(250 * time.Millisecond):
		}
	}
}

type trackedAndroidProvider struct {
	*androidprov.Provider
	mu    *sync.Mutex
	index map[string]*androidprov.Provider
}

func (t *trackedAndroidProvider) Create(ctx context.Context, s providers.InstanceSpec) (*providers.InstanceHandle, error) {
	h, err := t.Provider.Create(ctx, s)
	if err == nil && h != nil {
		t.mu.Lock()
		t.index[h.InstanceID] = t.Provider
		t.mu.Unlock()
	}
	return h, err
}

func (t *trackedAndroidProvider) Destroy(ctx context.Context, id string) error {
	err := t.Provider.Destroy(ctx, id)
	t.mu.Lock()
	delete(t.index, id)
	t.mu.Unlock()
	return err
}
