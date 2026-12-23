// Package harmony manages private, headless DevEco Emulator clones.
package harmony

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"log"
	"math/rand"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"clivm/internal/protocol"
	"clivm/internal/providers"
	"clivm/internal/storage"
)

func targetPort(target string) (string, error) {
	port, ok := strings.CutPrefix(target, "127.0.0.1:")
	if !ok {
		port, ok = strings.CutPrefix(target, "emulator-")
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if !ok || err != nil || n == 0 || strconv.FormatUint(n, 10) != port {
		return "", fmt.Errorf("refusing non-emulator hdc target %q", target)
	}
	return port, nil
}

func ValidateTarget(target string) error { _, err := targetPort(target); return err }

// The DevEco Emulator refuses -hdcport values outside this range, including
// the ephemeral ports the kernel would otherwise hand out.
const (
	hdcPortMin = 10000
	hdcPortMax = 16555
)

// HDC never falls back to the default (possibly USB-connected) device.
type HDC struct {
	Path, Target string
	// Server optionally selects an instance-owned loopback HDC server.
	Server string
}

// HDCError retains both output streams even when hdc reports [Fail] with exit status zero.
type HDCError struct {
	ExitError error
	Output    string
}

func (e *HDCError) Error() string {
	if e.ExitError == nil {
		return "hdc: " + e.Output
	}
	if e.Output == "" {
		return "hdc: " + e.ExitError.Error()
	}
	return fmt.Sprintf("hdc: %v: %s", e.ExitError, e.Output)
}

func (e *HDCError) Unwrap() error { return e.ExitError }

// command names the target in every call, so hdc cannot pick a USB device.
func (h HDC) command(ctx context.Context, args []string) (*exec.Cmd, error) {
	if !strings.HasPrefix(h.Target, "127.0.0.1:") {
		return nil, errors.New("expected loopback HDC target")
	}
	if err := ValidateTarget(h.Target); err != nil {
		return nil, err
	}
	if h.Path == "" {
		h.Path = "hdc"
	}
	prefix := []string{"-t", h.Target}
	if h.Server != "" {
		if !strings.HasPrefix(h.Server, "127.0.0.1:") || ValidateTarget(h.Server) != nil {
			return nil, errors.New("expected loopback HDC server")
		}
		prefix = append(prefix, "-s", h.Server)
	}
	return exec.CommandContext(ctx, h.Path, append(prefix, args...)...), nil
}

func (h HDC) Run(ctx context.Context, args ...string) ([]byte, error) {
	cmd, err := h.command(ctx, args)
	if err != nil {
		return nil, err
	}
	out, err := cmd.CombinedOutput()
	diagnostic := strings.TrimSpace(string(out))
	if err != nil || strings.HasPrefix(diagnostic, "[Fail]") {
		return out, &HDCError{ExitError: err, Output: diagnostic}
	}
	return out, nil
}

// Stream starts a command that keeps printing. Close ends it.
func (h HDC) Stream(args ...string) (io.ReadCloser, error) {
	ctx, cancel := context.WithCancel(context.Background())
	cmd, err := h.command(ctx, args)
	if err != nil {
		cancel()
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		cancel()
		return nil, err
	}
	return &hdcStream{out, cmd, cancel}, nil
}

type hdcStream struct {
	io.ReadCloser
	cmd    *exec.Cmd
	cancel context.CancelFunc
}

func (s *hdcStream) Close() error {
	s.cancel()
	s.ReadCloser.Close()
	s.cmd.Wait()
	return nil
}

var renderResolution = regexp.MustCompile(`render resolution=(\d+)x(\d+)`)

// ScreenSize asks the guest for the size of its screen in pixels.
func (h HDC) ScreenSize(ctx context.Context) (image.Point, error) {
	return ScreenSize(ctx, h.Run)
}

// ScreenSize is HDC.ScreenSize for another way to run hdc.
func ScreenSize(ctx context.Context, run func(context.Context, ...string) ([]byte, error)) (image.Point, error) {
	out, err := run(ctx, "shell", "hidumper", "-s", "RenderService", "-a", "screen")
	if err != nil {
		return image.Point{}, err
	}
	m := renderResolution.FindSubmatch(out)
	if m == nil {
		return image.Point{}, fmt.Errorf("no screen resolution in %.200q", out)
	}
	w, _ := strconv.Atoi(string(m[1]))
	ht, _ := strconv.Atoi(string(m[2]))
	if w < 1 || ht < 1 || w > maxFrameSide || ht > maxFrameSide {
		return image.Point{}, fmt.Errorf("screen resolution of %dx%d", w, ht)
	}
	return image.Pt(w, ht), nil
}

type Tools struct{ Emulator, HDC string }

func DiscoverTools(t Tools) (Tools, error) {
	find := func(explicit, name string, paths ...string) (string, error) {
		if explicit != "" {
			return exec.LookPath(explicit)
		}
		for _, path := range append(paths, name) {
			if bin, err := exec.LookPath(path); err == nil {
				return bin, nil
			}
		}
		return "", fmt.Errorf("cannot locate DevEco %s", name)
	}
	home := os.Getenv("DEVECO_HOME")
	if home == "" {
		home = "/Applications/DevEco-Studio.app/Contents"
	}
	sdk := os.Getenv("DEVECO_SDK_HOME")
	if sdk == "" {
		sdk = filepath.Join(home, "sdk")
	}
	var err error
	t.Emulator, err = find(t.Emulator, "Emulator", filepath.Join(home, "tools/emulator/Emulator"), filepath.Join(home, "emulator/Emulator"))
	if err != nil {
		return t, err
	}
	t.HDC, err = find(t.HDC, "hdc", filepath.Join(sdk, "default/openharmony/toolchains/hdc"), filepath.Join(sdk, "openharmony/toolchains/hdc"), filepath.Join(sdk, "toolchains/hdc"))
	return t, err
}

type Config struct {
	Tools                   Tools
	Name, Target, ImageRoot string
	// MaxClockSkewMS raises the restore barrier's guest clock limit above
	// the shared 1000 ms default; 0 keeps the default. The DevEco guest
	// clock cannot be set (hdc shell is not root), so a skewed guest can
	// only be reported, not corrected.
	MaxClockSkewMS int64
	// A guest-specific implementation must reset stale connections and
	// capture a fresh guest frame that passes CheckCanaryFrame. The frame
	// need not change: an idle home screen is static.
	VerifyGuest func(context.Context, HDC) (network, graphics bool, err error)
}

// CheckCanaryFrame reports why a captured PNG does not show a working
// display: it does not decode, or every pixel has the same color, as on a
// black screen or an unpainted framebuffer. Channels within 8 of the first
// pixel (out of 255) count as the same color.
func CheckCanaryFrame(data []byte) error {
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("undecodable frame: %w", err)
	}
	r := img.Bounds()
	if r.Empty() {
		return errors.New("empty frame")
	}
	r0, g0, b0, a0 := img.At(r.Min.X, r.Min.Y).RGBA()
	far := func(a, b uint32) bool { return a > b+8*0x101 || b > a+8*0x101 }
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			r1, g1, b1, a1 := img.At(x, y).RGBA()
			if far(r1, r0) || far(g1, g0) || far(b1, b0) || far(a1, a0) {
				return nil
			}
		}
	}
	return fmt.Errorf("blank %dx%d frame: every pixel is #%02x%02x%02x", r.Dx(), r.Dy(), r0>>8, g0>>8, b0>>8)
}

type HarmonyProvider struct {
	cfg       Config
	mu        sync.Mutex
	instances map[string]*instance
}

type instance struct {
	dir      string
	hdc      HDC
	emulator string
	private  bool // the emulator is too old to share its screen
	boot     bool // boot even if the device has a Quick Boot state
	// continued tells that the guest goes on from such a state, until the
	// barrier has passed.
	continued bool
	note      string // why it booted instead, until the barrier has passed
	cmd       *exec.Cmd
	done      chan struct{}
}

// streamOutput has the emulator share its screen, see SharedFrames. Emulators
// before 26.0.1 do not know it.
const streamOutput = "-streamOutput"

// removeFrames removes what a killed emulator at this port left.
func (i *instance) removeFrames() {
	if name, err := SharedFramesName(i.hdc.Target); err == nil {
		_ = removeShared(name)
	}
}

var _ providers.RuntimeProvider = (*HarmonyProvider)(nil)

func NewHarmonyProvider(c Config) *HarmonyProvider {
	return &HarmonyProvider{cfg: c, instances: map[string]*instance{}}
}

func (*HarmonyProvider) Name() string { return "deveco-emu" }
func (*HarmonyProvider) SupportedTargets() []protocol.TargetOS {
	return []protocol.TargetOS{protocol.TargetHarmonyOS}
}

func (*HarmonyProvider) ExecutionKind() protocol.ExecutionKind { return protocol.ExecEmulator }

// target resolves the HDC loopback address within the range the Emulator
// accepts. An allocated target stays inside it; an explicit Config.Target
// outside it is refused with the range in the message.
func (p *HarmonyProvider) target() (string, error) {
	if p.cfg.Target == "" {
		return p.allocateTarget()
	}
	if err := ValidateTarget(p.cfg.Target); err != nil {
		return "", err
	}
	port, _ := targetPort(p.cfg.Target)
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n < hdcPortMin || n > hdcPortMax {
		return "", fmt.Errorf("emulator target %q is outside the port range the DevEco Emulator accepts, %d..%d", p.cfg.Target, hdcPortMin, hdcPortMax)
	}
	return p.cfg.Target, nil
}

// allocateTarget scans the accepted range from a random start for a free
// loopback port, skipping addresses held by other instances even before
// their emulator binds them.
func (p *HarmonyProvider) allocateTarget() (string, error) {
	used := make(map[string]bool, len(p.instances))
	for _, i := range p.instances {
		used[i.hdc.Target] = true
	}
	size := hdcPortMax - hdcPortMin + 1
	start := rand.Intn(size)
	for n := range size {
		target := "127.0.0.1:" + strconv.Itoa(hdcPortMin+(start+n)%size)
		if used[target] {
			continue
		}
		l, err := net.Listen("tcp4", target)
		if err != nil {
			continue
		}
		l.Close()
		return target, nil
	}
	return "", fmt.Errorf("no free loopback port in the range the DevEco Emulator accepts, %d..%d", hdcPortMin, hdcPortMax)
}
func (*HarmonyProvider) LifecycleCapabilities() protocol.LifecycleCapabilities {
	return protocol.LifecycleCapabilities{
		ColdBoot:             protocol.CapConditional,
		DiskClone:            protocol.CapConditional,
		PauseResume:          protocol.CapUnsupported,
		SaveRestore:          protocol.CapConditional,
		ConcurrentMemoryFork: protocol.CapUnsupported,
	}
}

func (p *HarmonyProvider) Create(ctx context.Context, s providers.InstanceSpec) (*providers.InstanceHandle, error) {
	if s.Recipe.Target != protocol.TargetHarmonyOS || (s.TemplateDir == "" && s.CheckpointPath == "") || s.WorkDir == "" || s.InstanceID == "" || p.cfg.Name == "" {
		return nil, errors.New("missing HarmonyOS template, working directory, instance or emulator name")
	}
	if s.CheckpointPath != "" {
		s.TemplateDir = filepath.Join(s.CheckpointPath, "instance")
		if _, err := os.Stat(s.TemplateDir); os.IsNotExist(err) {
			s.TemplateDir = s.CheckpointPath
		}
	}
	tools, err := DiscoverTools(p.cfg.Tools)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.instances[s.InstanceID] != nil {
		return nil, errors.New("duplicate instance ID")
	}
	target, err := p.target()
	if err != nil {
		return nil, err
	}
	for _, i := range p.instances {
		if i.hdc.Target == target {
			return nil, errors.New("duplicate emulator target")
		}
	}
	template, err := filepath.Abs(s.TemplateDir)
	if err != nil {
		return nil, err
	}
	if template, err = FindDevice(p.cfg.Name, template); err != nil {
		return nil, err
	}
	work, err := filepath.Abs(s.WorkDir)
	if err != nil {
		return nil, err
	}
	if rel, e := filepath.Rel(template, work); e == nil && filepath.IsLocal(rel) {
		return nil, errors.New("instance directory inside template")
	}
	if err = os.MkdirAll(work, 0700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(work, "harmony-")
	if err != nil {
		return nil, err
	}
	// -instancePath names the directory that holds the device's directory.
	instancePath := filepath.Join(dir, "instance")
	if err = os.Mkdir(instancePath, 0700); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	// Darwin cp -c uses clonefile on APFS. Preserve links instead of following
	// them into the shared SDK images.
	out, err := exec.CommandContext(ctx, "/bin/cp", "-cR", template, filepath.Join(instancePath, p.cfg.Name)).CombinedOutput()
	if err != nil {
		os.RemoveAll(dir)
		return nil, fmt.Errorf("clone instancePath: %w: %s", err, out)
	}
	p.instances[s.InstanceID] = &instance{dir: dir, hdc: HDC{Path: tools.HDC, Target: target}, emulator: tools.Emulator, boot: s.Cold}
	return &providers.InstanceHandle{
		InstanceID:      s.InstanceID,
		ProviderName:    p.Name(),
		Target:          s.Recipe.Target,
		Execution:       p.ExecutionKind(),
		ControlEndpoint: target,
		WorkDir:         dir,
		Metadata:        map[string]string{"instancePath": instancePath, "hdc": tools.HDC},
	}, nil
}

// deviceConfig is the file that makes a directory a DevEco device.
const deviceConfig = "config.ini"

// savedMemory holds the memory of a device that was stopped with Quick Boot
// on. The next start continues from it within a few seconds.
const savedMemory = "ram.bin"

// FindDevice returns the directory of the DevEco device name. Each of dirs is
// either that directory or, like DevEco's own, one with a directory per
// device.
func FindDevice(name string, dirs ...string) (string, error) {
	if name == "" || name != filepath.Base(name) || name == "." || name == ".." {
		return "", fmt.Errorf("invalid DevEco device name %q", name)
	}
	dirs = slices.DeleteFunc(slices.Clone(dirs), func(dir string) bool { return dir == "" })
	for _, dir := range dirs {
		for _, dir := range []string{dir, filepath.Join(dir, name)} {
			if st, err := os.Stat(filepath.Join(dir, deviceConfig)); err == nil && st.Mode().IsRegular() {
				return dir, nil
			}
		}
	}
	return "", fmt.Errorf("no DevEco device %q in %s", name, strings.Join(dirs, " or "))
}

// HasSavedMemory reports whether the device in dir continues from a state that
// Quick Boot saved. The file of a device that only booted is nearly empty.
func HasSavedMemory(dir string) bool {
	st, err := os.Stat(filepath.Join(dir, savedMemory))
	return err == nil && st.Size() > 64<<20
}

// DeviceDir is where DevEco keeps its devices by default.
func DeviceDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".Huawei", "Emulator", "deployed")
}

// quickBoot reports whether the emulator's next start continues a guest.
func (p *HarmonyProvider) quickBoot(i *instance) bool {
	return !i.boot && HasSavedMemory(filepath.Join(i.dir, "instance", p.cfg.Name))
}

func (p *HarmonyProvider) args(i *instance) []string {
	port, _ := targetPort(i.hdc.Target)
	args := []string{"-start", p.cfg.Name, "-instancePath", filepath.Join(i.dir, "instance"), "-hdcPort", port, "-noWindow"}
	if !i.private {
		args = append(args, streamOutput)
	}
	if i.boot {
		args = append(args, "-bootMode", "coldboot")
	}
	if p.cfg.ImageRoot != "" {
		args = append(args, "-imageRoot", p.cfg.ImageRoot)
	}
	return args
}

// errEmulatorExited reports an emulator that ended before its guest answered.
var errEmulatorExited = errors.New("emulator exited")

// errEmulatorKilled reports one that something other than CLIVM killed.
var errEmulatorKilled = fmt.Errorf("%w: killed", errEmulatorExited)

func (p *HarmonyProvider) Start(ctx context.Context, id string) error {
	err := p.start(ctx, id)
	// DevEco's emulator-crash-service kills an emulator that it takes for
	// stuck, which happens now and then to one that boots on a busy host.
	if errors.Is(err, errEmulatorKilled) && ctx.Err() == nil {
		log.Printf("Booting DevEco device %q again, as its emulator was killed during the start", p.cfg.Name)
		p.mu.Lock()
		if i := p.instances[id]; i != nil {
			if i.continued {
				i.note = "the emulator was killed while it continued the device's Quick Boot state"
			}
			i.boot = true // the disks no longer fit a saved memory
		}
		p.mu.Unlock()
		err = p.start(ctx, id)
	}
	if !errors.Is(err, errEmulatorExited) || !strings.Contains(err.Error(), "Unknown option") {
		return err
	}
	p.mu.Lock()
	i := p.instances[id]
	retry := i != nil && !i.private
	if retry {
		i.private = true
	}
	p.mu.Unlock()
	if !retry {
		return err
	}
	return p.start(ctx, id)
}

func (p *HarmonyProvider) start(ctx context.Context, id string) error {
	p.mu.Lock()
	i := p.instances[id]
	if i != nil && i.cmd != nil {
		select {
		case <-i.done:
			i.cmd = nil
		default:
		}
	}
	if i == nil || i.cmd != nil {
		p.mu.Unlock()
		return errors.New("unknown or already started emulator")
	}
	out, err := openBoundedLog(filepath.Join(i.dir, emulatorLog), emulatorLogMax)
	if err != nil {
		p.mu.Unlock()
		return err
	}
	i.removeFrames()
	i.continued = p.quickBoot(i)
	cmd := exec.Command(i.emulator, p.args(i)...)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.Env = zhCNEnv()
	// A child that inherits the pipes must not keep Wait from returning.
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		out.Close()
		p.mu.Unlock()
		return err
	}
	done := make(chan struct{})
	i.cmd = cmd
	i.done = done
	p.mu.Unlock()
	go func() { cmd.Wait(); out.Close(); close(done) }()
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var last error
	answered := false
	for {
		select {
		case <-done:
			return p.exitError(i, cmd)
		case <-ctx.Done():
			cmd.Process.Kill()
			<-done
			return p.bootTimeout(i, ctx.Err(), time.Since(start), last, answered)
		case <-time.After(300 * time.Millisecond):
			b, err := i.hdc.Run(ctx, "shell", "param", "get", "bootevent.boot.completed")
			value := strings.TrimSpace(string(b))
			switch {
			case err == nil && (value == "true" || value == "1"):
				return nil
			case ctx.Err() != nil:
				// The deadline cut this attempt short. Keep the previous result.
			case err != nil:
				last = err
			default:
				last, answered = fmt.Errorf("bootevent.boot.completed is %q", value), true
			}
		}
	}
}

// zhCNEnv keeps the environment but replaces LANG and LC_ALL with the
// locale the DevEco tools need. No system setting is touched.
func zhCNEnv() []string {
	env := make([]string, 0, len(os.Environ())+2)
	for _, e := range os.Environ() {
		if name, _, ok := strings.Cut(e, "="); ok && (name == "LANG" || name == "LC_ALL") {
			continue
		}
		env = append(env, e)
	}
	return append(env, "LANG=zh_CN.UTF-8", "LC_ALL=zh_CN.UTF-8")
}

// bootTimeout names the stalled step. It wraps cause, so callers can still
// test for context.DeadlineExceeded.
func (p *HarmonyProvider) bootTimeout(i *instance, cause error, waited time.Duration, last error, answered bool) error {
	var b strings.Builder
	fmt.Fprintf(&b, "\n  step: hdc -t %s shell param get bootevent.boot.completed", i.hdc.Target)
	if last != nil {
		fmt.Fprintf(&b, "\n  last result: %v", last)
	}
	appendLog(&b, i)
	if answered {
		b.WriteString("\nhint: the guest answers hdc but has not finished booting. A first boot of a new image can take longer; boot the template once in DevEco Studio so clones start from an initialized image")
	} else {
		fmt.Fprintf(&b, "\nhint: hdc never got an answer from %s. Check %s above for startup errors and that no other process uses that port", i.hdc.Target, emulatorLog)
	}
	return fmt.Errorf("DevEco Emulator %q did not finish booting after %s: %w%s", p.cfg.Name, waited.Round(100*time.Millisecond), cause, b.String())
}

// The emulator log lives in the instance directory, so Destroy removes it.
const (
	emulatorLog    = "emulator.log"
	emulatorLogMax = 1 << 20
)

// boundedLog keeps the newest emulator output. When the file would exceed
// max bytes it becomes path.1 and a new file starts. Write never fails, so
// a full disk cannot block the emulator on a pipe nobody drains.
type boundedLog struct {
	mu   sync.Mutex
	path string
	max  int64
	f    *os.File
	size int64
}

func openBoundedLog(path string, max int64) (*boundedLog, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &boundedLog{path: path, max: max, f: f, size: info.Size()}, nil
}

func (l *boundedLog) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f != nil && l.size > 0 && l.size+int64(len(b)) > l.max {
		l.f.Close()
		l.f = nil
		if os.Rename(l.path, l.path+".1") == nil {
			l.f, _ = os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
			l.size = 0
		}
	}
	if l.f != nil {
		n, _ := l.f.Write(b)
		l.size += int64(n)
	}
	return len(b), nil
}

func (l *boundedLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}

// logTail returns the last lines of a bounded log, oldest first.
func logTail(path string) string {
	const limit = 4096
	var data []byte
	for _, name := range []string{path + ".1", path} {
		f, err := os.Open(name)
		if err != nil {
			continue
		}
		if info, err := f.Stat(); err == nil && info.Size() > limit {
			f.Seek(-limit, io.SeekEnd)
		}
		b, _ := io.ReadAll(io.LimitReader(f, limit))
		f.Close()
		data = append(data, b...)
	}
	if len(data) > limit {
		data = data[len(data)-limit:]
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) > 20 {
		lines = lines[len(lines)-20:]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func appendLog(b *strings.Builder, i *instance) {
	if tail := logTail(filepath.Join(i.dir, emulatorLog)); tail != "" {
		fmt.Fprintf(b, "\n%s:\n%s", emulatorLog, tail)
	}
}

// exitError runs after done is closed, so cmd.ProcessState is set.
func (p *HarmonyProvider) exitError(i *instance, cmd *exec.Cmd) error {
	status := "unknown status"
	if cmd.ProcessState != nil {
		status = cmd.ProcessState.String()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "DevEco Emulator %q exited before boot completed: %s", p.cfg.Name, status)
	appendLog(&b, i)
	b.WriteString("\nhint: CLIVM_HARMONY_EMULATOR must name a device from DevEco Studio Device Manager whose system image is installed (see CLIVM_HARMONY_IMAGE_ROOT)")
	cause := errEmulatorExited
	if status == "signal: killed" {
		cause = errEmulatorKilled
	}
	return &exitedError{b.String(), cause}
}

type exitedError struct {
	text  string
	cause error
}

func (e *exitedError) Error() string { return e.text }
func (e *exitedError) Unwrap() error { return e.cause }

func (*HarmonyProvider) Pause(context.Context, string) error  { return errors.ErrUnsupported }
func (*HarmonyProvider) Resume(context.Context, string) error { return errors.ErrUnsupported }
func (*HarmonyProvider) FocusNativeWindow(context.Context, string) error {
	return errors.ErrUnsupported
}

func (p *HarmonyProvider) live(id string) (HDC, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := p.instances[id]
	if i == nil || i.cmd == nil {
		return HDC{}, errors.New("emulator not started")
	}
	select {
	case <-i.done:
		return HDC{}, errors.New("emulator exited")
	default:
		return i.hdc, nil
	}
}

// ResetScopes reports that only the device resets. The daemon restarts the
// app through hdc for a process reset.
func (*HarmonyProvider) ResetScopes() []protocol.ResetScope {
	return []protocol.ResetScope{protocol.ResetDevice}
}

func (p *HarmonyProvider) Reset(ctx context.Context, id string, scope protocol.ResetScope) error {
	if scope != protocol.ResetDevice {
		return errors.ErrUnsupported
	}
	h, err := p.live(id)
	if err != nil {
		return err
	}
	// Restart the emulator with the session's disks. A reboot inside the
	// guest returns at once, and hdc loses the guest while it is down.
	h.syncGuest(ctx)
	p.mu.Lock()
	i := p.instances[id]
	if i == nil {
		p.mu.Unlock()
		return errors.New("unknown emulator")
	}
	i.boot = true
	i.stop()
	p.mu.Unlock()
	return p.Start(ctx, id)
}

func (p *HarmonyProvider) VerifyRestoreBarrier(ctx context.Context, id string) (providers.BarrierReport, error) {
	r, err := p.verify(ctx, id)
	p.mu.Lock()
	i := p.instances[id]
	if err == nil {
		if i != nil {
			// A later reset reboots the guest.
			r.Continued, i.continued = i.continued, false
			r.StartNote, i.note = i.note, ""
		}
		p.mu.Unlock()
		return r, nil
	}
	// Every start from a saved state has its faults, see PrepareDevice.
	saved := ctx.Err() == nil && i != nil && i.cmd != nil && i.continued
	p.mu.Unlock()
	if !saved {
		return r, err
	}
	log.Printf("Booting DevEco device %q, as the guest from its Quick Boot state failed: %v. clivm setup --target harmonyos --deveco %q --force makes a new state", p.cfg.Name, err, p.cfg.Name)
	p.mu.Lock()
	i.boot = true
	i.stop()
	p.mu.Unlock()
	note := fmt.Sprintf("the guest from the device's Quick Boot state failed: %v. clivm setup --target harmonyos --deveco %q --force makes a new state", err, p.cfg.Name)
	if err := p.Start(ctx, id); err != nil {
		return r, err
	}
	r, err = p.verify(ctx, id)
	r.StartNote = note
	return r, err
}

func (p *HarmonyProvider) verify(ctx context.Context, id string) (r providers.BarrierReport, err error) {
	defer func() {
		if err != nil {
			r.FailureReason = err.Error()
		}
	}()
	h, err := p.live(id)
	if err != nil {
		return r, err
	}
	r.ClockSkewMS, _, _, err = measureGuestClockSkew(ctx, h)
	if err != nil {
		return r, err
	}
	r.ChannelOK = true
	// DevEco is read-only here. Repeat borderline failures within one second of the limit.
	limit := int64(p.cfg.MaxClockSkewMS)
	retryLimit := skewLimitMS(limit) + 1000
	err = checkDevEcoClockSkew(r.ClockSkewMS, limit)
	if err != nil && r.ClockSkewMS >= -retryLimit && r.ClockSkewMS <= retryLimit {
		r.ClockSkewMS, _, _, err = measureGuestClockSkew(ctx, h)
		if err != nil {
			return r, err
		}
		err = checkDevEcoClockSkew(r.ClockSkewMS, limit)
	}
	if err != nil {
		return r, err
	}
	if p.cfg.VerifyGuest == nil {
		return r, errors.New("network and graphics probes required")
	}
	if size, err := h.ScreenSize(ctx); err == nil {
		keepAwake(ctx, h, size.X, size.Y)
	}
	r.NetworkResetOK, r.GraphicsCanaryOK, err = p.cfg.VerifyGuest(ctx, h)
	if err == nil && (!r.NetworkResetOK || !r.GraphicsCanaryOK) {
		err = errors.New("HarmonyOS guest verification failed")
	}
	return
}

// stop kills the emulator. When asked to end, it would first save its memory,
// which takes about seven seconds and is of no use.
func (i *instance) stop() {
	if i.cmd == nil {
		return
	}
	i.cmd.Process.Kill()
	<-i.done
	i.removeFrames()
}

func (p *HarmonyProvider) Destroy(ctx context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := p.instances[id]
	if i == nil {
		return errors.New("unknown emulator")
	}
	i.stop()
	if err := os.RemoveAll(i.dir); err != nil {
		return err
	}
	delete(p.instances, id)
	return nil
}

func (h HDC) syncGuest(ctx context.Context) {
	step, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, _ = h.Run(step, "shell", "sync")
}

func (p *HarmonyProvider) SaveSnapshot(ctx context.Context, id, dir string, _ providers.SnapshotSaveOptions) (providers.SnapshotArtifact, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := p.instances[id]
	if i == nil {
		return providers.SnapshotArtifact{}, errors.New("unknown HarmonyOS instance")
	}
	i.hdc.syncGuest(ctx)
	saved := filepath.Join(dir, "instance")
	_, err := storage.NewDriver().CloneDir(ctx, filepath.Join(i.dir, "instance"), saved)
	if err == nil {
		// A running emulator uses this file, which does not fit the copy of
		// the disks. Without it the device boots.
		if err = os.Remove(filepath.Join(saved, p.cfg.Name, savedMemory)); errors.Is(err, os.ErrNotExist) {
			err = nil
		}
	}
	return providers.SnapshotArtifact{Provider: p.Name(), Target: protocol.TargetHarmonyOS, Portable: true}, err
}
