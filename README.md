# CLIVM

[English](README.md) · [简体中文](README.zh-CN.md)

[![License MPL-2.0](https://img.shields.io/badge/license-MPL--2.0-blue.svg)](LICENSE)
[![Go 1.25+](https://img.shields.io/badge/Go-1.25%2B-00ADD8.svg)](go.mod)
[Documentation](https://lenzhang.github.io/clivm/docs.html) · [Live demos](https://lenzhang.github.io/clivm/)

CLIVM lets your coding agent verify a fresh app build locally on **macOS, Windows, iOS, Android and HarmonyOS / OpenHarmony**. It boots the guest in the background, installs the build and drives the UI without taking over your mouse, keyboard or screen. Run `clivm share` to open the same session in a browser and export a bug reproduction as YAML.

![Verify Lab running side by side on a macOS desktop and an Android phone](./site/assets/demos/hero-dual-poster.png)

- **Ready in seconds.** `clivm up` continues an already booted guest from saved memory. Windows and OpenHarmony run your app after about 2.4 seconds instead of 15 and 12.
- **Watch and operate at close to 60 fps.** A shared screen stays smooth while you drag windows or scroll lists. Apple's media engine compresses the picture, and a still screen sends nothing.
- **Test iOS device builds without an iPhone (experimental).** Install an `.ipa` on iOS in a virtual machine. An ad hoc signed build is enough, and each phone you start has its own network and data, so several equal phones run side by side. See [iOS device builds](#ios-device-builds-without-an-iphone-experimental).
- **Read native UI trees on all five platforms.** `clivm ui` reads each platform’s semantic tree directly. Agents act on short references without sending a screenshot to a vision model at every step.
- **Reuse a pre-installed app.** Save a snapshot after sign-in, then start isolated sessions in parallel or clone the snapshot locally with copy-on-write.
- **Check what actually changed.** Simulate a weak network or a one-off HTTP failure, then query SQLite in the app sandbox to see what the app saved.
- **Hand off a live session.** Browser takeover pauses agent input. After the tester releases control, the agent can read the updated UI and replay the exported steps.

## Performance

| Guest | `clivm up` with fast start | Full boot | Dragging on a shared screen |
| --- | --- | --- | --- |
| Windows 11 | **2.4 s** | 15 s | 58–59 fps, 3.2 Mbit/s |
| OpenHarmony | **2.4 s** | 12 s | 57–58 fps, 0.9 Mbit/s |
| HarmonyOS (DevEco Emulator) | **6 s** | 26 s | 58–59 fps, 5.9 Mbit/s |
| Android (emulator) | **5 s** | 20 s | 45–59 fps, 1.5–2.7 Mbit/s |
| Android ([apksim](skills/clivm/references/onboarding-and-templates.md#apksim), experimental) | **2.5 s**, no guest to boot | – | – |
| iOS Simulator (with [baguette](https://github.com/tddworks/baguette)) | – | 15 s | 57–59 fps, 2.4–2.8 Mbit/s |
| iOS in a virtual machine, for device builds ([vphone](skills/clivm/references/onboarding-and-templates.md#vphone), experimental) | **5–7 s** | 25 s | 42 fps, 2.4 Mbit/s |
| macOS (no app) | **8 s** from a snapshot | 18 s | – |

Measured on 2026-12-23 and 24 with a Mac with M5 Pro and 64 GB, macOS 27.2, while other work ran on it. Times are typical values of repeated runs, from `clivm up` until the app has run for 1 second. A busy host takes longer. Fast start is set up once for each target, see [snapshots and fast start](#pre-installed-app-snapshots-and-zero-copy-cloning). Reading an Android UI tree takes 2.66 ms with FastUI and 1,904 ms with `uiautomator dump`.

## Install

On macOS or Linux, run this outside a CLIVM checkout.

```sh
curl -fsSL https://raw.githubusercontent.com/lenzhang/clivm/main/site/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"
clivm doctor
```

The installer verifies the latest release against `checksums.txt`. Prebuilt binaries need no Go installation. If the archive is unavailable, the script clones the repository and builds with Git and Go 1.25+. Windows users can extract the matching ARM64 or AMD64 ZIP from [GitHub Releases](https://github.com/lenzhang/clivm/releases).

**iOS needs v0.8.0 or newer** for UI interaction through baguette and for device builds on virtual iPhones. `clivm version` shows what you have, and `clivm upgrade` installs the latest release.

Set `CLIVM_BIN_DIR` to change the destination. The installer preserves an existing `clivm` wrapper script unless you pass `--force` or set `CLIVM_FORCE=1`.

From a CLIVM checkout, `sh ./site/install.sh` builds the local sources. Add `--release` to try the release first. To build the three Go commands into a project directory instead, use Go 1.25+.

```sh
mkdir -p bin
go build -trimpath -o ./bin/ ./cmd/clivm ./cmd/clivmd ./cmd/clivm-relay
export PATH="$PWD/bin:$PATH"
```

### Upgrading

**v0.4.0 and later** — Run `clivm version` to check whether the CLI and the running local `clivmd` match. Run `clivm upgrade` to install the latest verified release and refresh installed agent skills. Active sessions keep running.

**v0.3.0** — Rerun the `curl` installer above, then restart any running `clivmd` once active sessions finish. If you use agent skills, run `clivm skill install --all`. The installer preserves `~/.clivm/host.json`, images and templates.

## Set up the host

`clivm doctor` reports readiness and missing prerequisites for each task on each target. Check `boot`, `deploy`, `screenshot`, `interact` and `sqlite` before choosing a setup command. These examples use an Apple silicon Mac.

| Target | Command | What to prepare |
| --- | --- | --- |
| Android | `clivm setup --target android` | Android SDK and a test AVD (`CLIVM_ANDROID_AVD`). [`clivm-fastui.jar`](native/android-fastui/) is optional. UI reads fall back to UI Automator. |
| iOS | `clivm setup --target ios` | Xcode Simulator runtime and `CLIVM_IOS_TEMPLATE_UDID`. Install [baguette](https://github.com/tddworks/baguette) for UI interaction and smooth sharing: `brew install baguette`. A WebDriverAgent at `CLIVM_IOS_WDA_URL` also works, for one session at a time. `deploy`, `screenshot`, `state sql` and `act launch` work through `simctl` alone. |
| iOS device builds (experimental) | `clivm setup --target ios --vphone VPhone.bundle` | [vphone-cli](https://github.com/Lakr233/vphone-cli) on a Mac with an M2 or newer, and 20 GB of disk (40 GB during setup). See [below](#ios-device-builds-without-an-iphone-experimental). |
| macOS | `clivm setup --target macos --dir ~/.clivm/templates/macos` | A template from `clivm template prepare --target macos --name macos --download`, on macOS 27 or later. Prepare installs the newest macOS, creates its user without Setup Assistant, and installs and authorizes the [guest helper](native/macos-helper/). The default `apple-vz` runs it headlessly with the [VZ runner](native/macos-vz-runner/). For `unixnu-virt`, point setup at a UniXNU template |
| Windows | `clivm setup --target windows --dir ./templates/windows` | QEMU, swtpm, `CLIVM_WIN_FIRMWARE` and a Windows ARM64 image with the guest helper. [Prepare an installed image](internal/providers/qemu/README.md#prepare-a-windows-template) with `clivm template prepare --target windows` |
| HarmonyOS / OpenHarmony | `clivm setup --target harmonyos` | QEMU and `qemu-img`. Setup reuses a verified `hdc` from DevEco Studio or `CLIVM_HDC_PATH`. If the SDK download fails, setup keeps the downloaded QEMU images for the next run. |

**Android without an emulator (experimental).** With [apksim](https://github.com/aglose/apksim) installed, `clivm up --target android --provider apksim` runs a single APK directly on an Apple silicon Mac and has it ready in about 3 seconds. It suits UI work and batches of short UI tests. WebViews stay blank, there are no Google services, and the app's code runs as your user rather than in a VM, so use it for your own builds and make the final check on the emulator. See [apksim](skills/clivm/references/onboarding-and-templates.md#apksim).

For standard `.hap` builds, **`openharmony-qemu` needs neither DevEco Studio nor a Huawei ID**. To test commercial HMS Kits, create a device in DevEco Studio, run `clivm setup --target harmonyos --deveco DEVICE` and use `clivm up --target harmonyos --provider deveco-emu`. See the [platform guide](https://lenzhang.github.io/clivm/docs.html#install) for configuration details.

### iOS device builds without an iPhone (experimental)

The Simulator only runs simulator builds. `--provider vphone` runs iOS itself in a virtual machine and installs an `.ipa`, or an `.app` built for `iphoneos`. It needs no change to the security settings of the Mac.

Unpack a release of [vphone-cli](https://github.com/Lakr233/vphone-cli) into `~/.clivm/vphone` and run setup once. It takes about 20 minutes and downloads 13 GB from Apple.

```sh
clivm setup --target ios --vphone ~/.clivm/vphone/VPhone.bundle
clivm up --target ios --provider vphone --artifact Demo.ipa
```

**Several equal phones.** Name one for each device your test needs. They start at the same time, and [one batch can drive them all](#tests-with-several-devices).

```sh
clivm up --target ios --provider vphone --artifact Demo.ipa --as sender,receiver
```

**Fast start.** Your app is open 20 to 28 seconds after `clivm up`, or after 5 to 7 seconds once you have run this. It takes 2 minutes and 7 GB of disk.

```sh
clivm setup --target ios --fast-start
```

A phone uses about 3.4 GB of memory, or 6 GB after a fast start. The default limit keeps the Mac usable: 4 phones with 18 cores and 64 GB. `clivm doctor --target ios` shows yours, and `CLIVM_VPHONE_MAX` raises it on a Mac that only runs tests. Phones started from one snapshot keep its sign-in, but also share `identifierForVendor`. After a fast start each phone has its own data, network and random numbers, but all have the same UDID and their Secure Enclaves make the same keys. `clivm up --cold` starts phones that differ in these too.

**Check these on a real iPhone.** The app is signed again as it is installed, so a wrong signature, profile or entitlement goes unnoticed. There is no App Store, push from Apple's servers, camera or Face ID, and speed says nothing about an iPhone's. vphone-cli changes Apple's firmware to run it in a virtual machine. Whether you may use it that way is for you to decide. See [vphone](skills/clivm/references/onboarding-and-templates.md#vphone) for details.

## 60-second workflow

Start in your app repository with a debug build ready. `clivm init` generates `clivm.yaml`. Check `target`, `app_id` and `artifact_path` before running `up`. The skill installer configures Claude Code, Codex, Antigravity, Cursor and ZCode for your user account.

```sh
clivm init
clivm skill install --all
clivm up
clivm capabilities
clivm ui --interactive
```

**Verify startup.** Both `clivm up` and `clivm deploy` can label a build, watch its main process (default `1s`, `0` for one check) and wait for a foreground app and visible text. After rebuilding Android Verify Lab, deploy to the same session.

```sh
clivm deploy build/verify-lab.apk --artifact-source local-debug --wait-stable 2s \
  --wait-foreground com.clivm.verifylab --wait-visible "Add Task" --json
```

In `SessionInfo`, `LEASED` means the device lease is active. Read `app_status` for the last startup check. It can be `none` (empty device), `running`, `crashed_on_launch`, `exited` (normal exit) or `unknown` (unverified). Compare the SHA-256 digest (`artifact_sha256`) and source label or path (`artifact_source`) to distinguish builds with the same app ID.

If the app crashes on launch or a startup check fails, **the command exits with code 2 and keeps the session live**. Check `app_check` in the JSON output for the failure stage and reason, plus a sanitized crash summary and diagnostic screenshot path when available. Run `clivm proc` and `clivm screenshot launch.png` before deploying a fix with `clivm deploy`.

**Find a session.** `clivm ps --all` lists active sessions across working directories and local `clivmd` sockets. Each row shows the target, workspace directory, app status, shortened SHA-256 digest, source and lease expiry. Add `--json` for full values and socket paths.

**Keep a session.** A session ends 2 hours after `clivm up`. `clivm extend` gives it as much time again, `clivm extend --ttl 6h` at least 6 more hours, and commands remind you in the last 15 minutes. A recording that still runs when a session ends or is reset is saved in `~/.clivm/recordings`.

**Verify a write.** Refresh references with `clivm ui --interactive` after deployment. In [Android Verify Lab](apps/verify-lab/android/), enter a task and tap **Add Task**. Replace `@e1` and `@e3` with the field and button references from each fresh UI read. The last query should return `Demo`. This example uses a debuggable APK, `sqlite3` on the host and emulator, and FFmpeg with libx264 for MP4 output.

```sh
clivm record start --fps 15
clivm act type @e1 "Demo" --wait ack
clivm ui --interactive
clivm act tap @e3 --action-id add-1 --until "visible:Last: Added Demo" --timeout 3s
clivm state roots
clivm state sql --source sandbox --root @sandbox --db verifylab.db \
  'SELECT title FROM tasks ORDER BY id DESC LIMIT 1'
clivm record stop run.mp4 --strip frames.png
```

**Test a retry.** For an app that calls `/orders`, route the test client through the proxy or gateway reported by `clivm net status`. Trigger a request and retry it before clearing the rules.

```sh
clivm net status
clivm net throttle weak
clivm net mock --path /orders --method GET --status 500 --body '{}' --hits 1
# Open the orders screen and retry the failed request.
clivm net traces --since 0
clivm net clear
clivm net throttle normal
```

**Capture a bug.** Run `clivm share --mode interactive --ttl 15m` and open the link. Only this computer can open it. For a phone or a teammate on the same network, add `--lan`, also in a session that already runs. The port closes when the share stops. For other networks, use a [relay](https://lenzhang.github.io/clivm/docs.html#publish). Use test data because the export can include typed text. After the tester takes over, reproduces the issue and releases control, export the steps before stopping the share.

```sh
clivm share --export-repro repro.yaml
clivm share --stop
clivm down
```

Review the YAML, restore the initial state in a new session and run `clivm do repro.yaml` to replay it.

### Tests with several devices

`clivm up --as` starts one equal guest for each name, on every platform. If one cannot start, the others end again, so a test never runs with half of its devices.

```sh
clivm up --as sender,receiver
clivm ui sender --interactive
clivm deploy all build/app.apk
clivm screenshot sender,receiver shot.png   # shot-sender.png, shot-receiver.png
clivm down all
```

Use a name wherever a command takes a session ID. A list such as `sender,receiver` runs the command for each at the same time, and `all` means every session started in this directory. In a batch for `clivm do`, `on` says where a step runs, so you can act on one device and check another:

```yaml
steps:
  - on: sender
    action: {kind: tap, target: {name: Send}}
  - on: receiver
    expect: {kind: visible, expr: Hello, timeout_ms: 10000}
```

## When to use a screenshot

Start with `clivm ui`. It uses AXUIElement on macOS, UI Automation on Windows, a resident FastUI service on Android, baguette on the iOS Simulator (no test runner in the guest), iOS accessibility on virtual iPhones and ArkUI uitest on HarmonyOS / OpenHarmony. On an Android 15 ARM64 emulator, FastUI took **2.66 ms** per read versus **1,904 ms** for `uiautomator dump` (about **715×** faster) by skipping the process launch and XML export on each read.

Use `clivm screenshot screen.png` when the tree leaves a question open.

- **Custom drawing.** Canvas, WebGL, 2D/3D game engines and custom Skia charts may expose no accessibility nodes for the objects they draw.
- **Layout and styling.** Check for clipped or overflowing text, controls hidden behind other layers, broken images and incorrect colors or poor contrast in dark mode. The tree can still report `visible=true`.
- **Hidden nodes.** Some custom security keyboards and legacy DirectUI controls deliberately suppress their accessibility trees.
- **Icon-only buttons.** If a node lacks `accessibilityLabel`, `contentDescription` or `testID`, run `clivm screenshot screen.png --som`. Match the numbered boxes to current refs in the output, for example `[1] → @e1` and `[2] → @e2`.

## Pre-installed app snapshots and zero-copy cloning

In v0.4.0, `clivm snapshot` saves the installed app and its local data on all five platforms. This example starts with Verify Lab v1.2 on HarmonyOS.

```sh
clivm up
# Finish onboarding, sign in with a test account or load test data.
clivm snapshot save app-v1.2 --description "Pre-installed v1.2 with onboarding completed"
clivm snapshot list
clivm snapshot list --target harmonyos
clivm snapshot inspect app-v1.2
```

Each restore creates a fresh copy-on-write (CoW) clone or qcow2 overlay and runs the Restore Barrier to check guest and app readiness. The first command starts the pre-installed app directly. The second starts another session and upgrades the app there. Both can run concurrently without changing the snapshot.

```sh
clivm up --snapshot app-v1.2
clivm up --snapshot app-v1.2 --artifact build/new.hap
```

A snapshot of Windows (`qemu-hvf-win`), OpenHarmony (`openharmony-qemu`) or a virtual iPhone (`vphone`) also keeps the memory of the running guest. On the Mac that saved it, a restore continues that guest instead of booting, and the app itself starts anew. It runs after about 3 seconds, or 6 to 8 on a virtual iPhone. The memory adds up to a few GB to the snapshot, and 6.5 GB for an iPhone. `clivm snapshot list` shows it as `memory=`. `clivm snapshot save --disk-only` leaves it out, and exports never contain it.

Plain `clivm up` can start as fast. This boots the template once, saves the running guest as a snapshot and starts later sessions from it:

```sh
clivm setup --target windows --fast-start
clivm setup --target harmonyos --fast-start
clivm setup --target android --fast-start
clivm setup --target ios --fast-start      # for clivm up --provider vphone
clivm up --target windows --cold      # boot the template this time
```

`clivm up` and `clivm ps --json` report `start=continued` or `start=booted`, and a `start_note` if a guest booted although a faster start is set up. Use `--cold` when a test depends on the boot itself, such as one of autostart. It also boots a snapshot from its disk (`--cold --snapshot NAME`) and works for DevEco's emulator. The [agent skill](skills/clivm/SKILL.md) tells agents when to use which start.

On Android this takes 4 to 8 seconds instead of 13 to 35. Those sessions work on their own copy of the AVD, so what they install is gone after `clivm down`, and several can run at once.

Run it again after an update of QEMU, the Android emulator, vphone-cli or macOS. After a change of the template, `clivm up` boots until you do. `--fast-start=false` turns it off.

To make the snapshot the default for `clivm up`, set `snapshot` in `clivm.yaml`.

```yaml
name: verify-lab
target: harmonyos
app_id: com.clivm.verifylab
snapshot: app-v1.2
```

The local `clone` command creates a zero-copy snapshot by sharing unchanged disk blocks. To move the snapshot to another directory, a NAS or a teammate’s machine, export a portable archive. Android snapshots can’t be exported, because the emulator keeps part of them in the AVD. Neither can those of virtual iPhones, which hold a copy of the whole phone with Apple’s software.

```sh
clivm snapshot clone app-v1.2 app-v1.2-experiment
clivm snapshot export app-v1.2 ./app-v1.2.tar.gz
```

Copy the archive to its destination and import it there. CLIVM verifies the SHA-256 checksum on import.

```sh
clivm snapshot import ./app-v1.2.tar.gz --name app-v1.2
```

Back on the original machine, delete the experimental clone once no active session depends on it.

```sh
clivm snapshot delete app-v1.2-experiment
```

## Architecture and repository layout

The CLI starts `clivmd` on first use with the default local socket. The daemon manages session state and gives one writer at a time control of guest input. Providers boot guests from copy-on-write templates. Adapters read UI state, deliver input and inspect the app.

| Path | Responsibility |
| --- | --- |
| [cmd/](cmd/) | CLI, local daemon and optional `clivm-relay` for remote previews |
| [internal/](internal/) | Protocol, host setup, storage, providers, adapters and verification engine |
| [native/](native/) · [sdk/app-bridge/](sdk/app-bridge/) | Platform helpers and optional in-process debug probes |
| [apps/verify-lab/](apps/verify-lab/) · [site/](site/) | Sample apps, demo recordings, docs and installer |

Read the [architecture specification](docs/ARCHITECTURE_V0_2.md), [agent skill](skills/clivm/SKILL.md) and [contributor guide](AGENTS.md).

## License

CLIVM uses the [Mozilla Public License 2.0](LICENSE). When distributing CLIVM, make the covered source files, including your changes, available to recipients under MPL-2.0. The license includes a contributor patent grant and a patent retaliation provision.

Testing a proprietary app or linking [sdk/app-bridge](sdk/app-bridge/) behind `#if DEBUG` does **not** require publishing your own separate application files. MPL obligations apply to files containing MPL-covered code. See [Mozilla’s FAQ](https://www.mozilla.org/en-US/MPL/2.0/FAQ/).
