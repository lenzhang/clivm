# DevEco Emulator

Use a DevEco build supporting `-instancePath` and `-noWindow`. Configure the
SDK and accept the emulator license when preparing the host. Supply the
emulator name in Config.Name and the stopped instance directory as
InstanceSpec.TemplateDir. Choose a separate APFS work directory.

DiscoverTools accepts explicit binary paths, otherwise searches the DevEco
Studio bundle and PATH. DEVECO_HOME and DEVECO_SDK_HOME can override the
default installation roots. Target may be empty for an allocated loopback
port, or an explicit loopback or emulator serial with a valid port.

The Emulator refuses `-hdcport` values outside 10000..16555. Create
allocates a free loopback port inside that range, skipping ports held by
other instances, and refuses an explicit Target outside it. Start runs the
Emulator with LANG and LC_ALL set to zh_CN.UTF-8 for that child process
only, as the DevEco tools need the supported region; the rest of the
environment stays and no system setting is touched.

The DevEco guest clock cannot be set (hdc shell is not root), so the
restore barrier only measures it and always reports the skew. The limit is
the shared 1000 ms unless CLIVM_HARMONY_MAX_CLOCK_SKEW_MS, set for clivmd,
raises it to at most 600000 (Config.MaxClockSkewMS, 0 keeps the
default). Above 1000 ms time-sensitive checks are not valid, and a failing
barrier names the variable.

After Create and Start, construct the adapter with
`harmony.HDC{Path: handle.Metadata["hdc"], Target: handle.ControlEndpoint}`.
Every command selects this target. Debug sandbox export requires a running
debug-signed bundle. Launch starts the main ability that `bm dump` reports,
such as `CalculatorAbility` for com.ohos.calculator, and falls back to
EntryAbility, the DevEco template's name. These providers reset only the
whole device. clivmd handles `reset process` by stopping and launching the
app, and refuses `reset app-data` with 501 while the session keeps running.

The OpenHarmony QEMU images boot to a swipe lock screen that turns the
display off after 10 seconds without input. The restore barrier swipes the
lock screen away and overrides the screen-off time, so screendumps stay lit
and taps reach the launcher. A PIN lock stays, and the graphics canary or
the next action shows it.

Provide Config.VerifyGuest to reset guest-specific network connections and
verify a graphics canary. clivmd accepts one fresh screenshot that is not a
single flat colour, so a static home screen passes. Without that callback
the restore barrier reports a failure. Pause, resume and memory checkpoints
are unsupported.
