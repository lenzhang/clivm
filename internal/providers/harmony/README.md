# DevEco Emulator

Use a DevEco build supporting `-instancePath` and `-noWindow`. Install a system
image, accept the emulator license and create a device, in DevEco Studio's
Device Manager or with `Emulator -install`, `-license accept` and `-create`.
Stop the device, then run

```sh
clivm setup --target harmonyos --deveco "DEVICE"
clivm up --target harmonyos --provider deveco-emu --app-id com.example.app
```

Setup copies the device to `~/.clivm/deveco/DEVICE`, boots the copy once
without a window and lets the emulator save its memory (Quick Boot). Sessions
clone that copy and continue from the saved memory, which takes about 6 seconds
instead of 25. The device in DevEco stays as it is. Repeat setup with `--force`
after changing it. The copy adds about 4 GB. Setup does not use the Quick Boot
state of the device itself: hdc does not transfer files after some of them,
depending on what hdc did when the device was stopped. If a restored guest
fails the restore barrier, the provider boots the device instead, and the
session's `start_note` says why. `clivm up --cold` always boots. `clivm reset
device` restarts the emulator with the session's disks and waits for the boot,
about 30 seconds. DevEco's `emulator-crash-service` now and then kills an
emulator that boots on a busy host; the provider then starts it once more.

In code, supply the device name in Config.Name and its directory, or one with a
directory per device like DevEco's `~/.Huawei/Emulator/deployed`, as
InstanceSpec.TemplateDir. Choose a separate APFS work directory. A snapshot
keeps the disks but not the memory, so a session from it boots. Destroy kills
the emulator, which would otherwise save its memory first.

Emulators from 26.0.1 share their screen in memory (`-streamOutput`), and a
shared session shows those pictures, up to 60 per second. SharedFrames
documents the format. The emulator scales a large screen down for this, so
screenshots, which still come from uitest, have more pixels. Older emulators
are read with `snapshot_display`. In both cases a small library that uitest
loads, `native/harmony-touch`, presses, moves and lifts the finger. The guest's
own `uinput -T -m` lifts the finger after every movement.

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
the restore barrier reports a failure. For DevEco's emulator, pause, resume
and memory snapshots are unsupported. A snapshot of the OpenHarmony QEMU
provider holds the guest's memory, as described for
[Windows](../qemu/README.md).
