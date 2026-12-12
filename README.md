# CLIVM

[English](README.md) · [简体中文](README.zh-CN.md)

[![License MPL-2.0](https://img.shields.io/badge/license-MPL--2.0-blue.svg)](LICENSE)
[![Go 1.25+](https://img.shields.io/badge/Go-1.25%2B-00ADD8.svg)](go.mod)
[Documentation](https://lenzhang.github.io/clivm/docs.html) · [Live demos](https://lenzhang.github.io/clivm/)

CLIVM lets your coding agent verify a fresh app build locally on **macOS, Windows, iOS, Android and HarmonyOS / OpenHarmony**. It boots the guest in the background, installs the build and drives the UI without taking over your mouse, keyboard or screen. Run `clivm share` to open the same session in a browser and export a bug reproduction as YAML.

![Verify Lab running side by side on a macOS desktop and an Android phone](./site/assets/demos/hero-dual-poster.png)

- **Find controls by meaning.** The agent reads a semantic UI tree and acts on short references. On an Android 15 ARM64 emulator, a FastUI read took **2.66 ms** versus 1,904 ms for `uiautomator dump` (about **715×** faster).
- **Check what actually changed.** Simulate a weak network or a one-off HTTP failure, then query SQLite in the app sandbox to see what the app saved.
- **Hand off a live session.** Browser takeover pauses agent input. After the tester releases control, the agent can read the updated UI and replay the exported steps.

## Install

On macOS or Linux, run this outside a CLIVM checkout.

```sh
curl -fsSL https://raw.githubusercontent.com/lenzhang/clivm/main/site/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"
clivm doctor
```

The installer verifies the latest release against `checksums.txt`. Prebuilt binaries need no Go installation. If the archive is unavailable, the script clones the repository and builds with Git and Go 1.25+. Windows users can extract the matching ARM64 or AMD64 ZIP from [GitHub Releases](https://github.com/lenzhang/clivm/releases).

Set `CLIVM_BIN_DIR` to change the destination. The installer preserves an existing `clivm` wrapper script unless you pass `--force` or set `CLIVM_FORCE=1`.

From a CLIVM checkout, `sh ./site/install.sh` builds the local sources. Add `--release` to try the release first. To build the three Go commands into a project directory instead, use Go 1.25+.

```sh
mkdir -p bin
go build -trimpath -o ./bin/ ./cmd/clivm ./cmd/clivmd ./cmd/clivm-relay
export PATH="$PWD/bin:$PATH"
```

## Set up the host

Run `clivm doctor` to check dependencies. Choose a target below and run its setup command. These examples use an Apple silicon Mac. Guest support depends on the host, installed tools and available images.

| Target | Command | What to prepare |
| --- | --- | --- |
| Android | `clivm setup --target android` | Android SDK, a test AVD (`CLIVM_ANDROID_AVD`) and optionally [FastUI](native/android-fastui/) |
| iOS | `clivm setup --target ios` | Xcode Simulator runtime, `CLIVM_IOS_TEMPLATE_UDID` and WebDriverAgent for UI actions |
| macOS | `clivm setup --target macos --dir ./templates/macos` | A UniXNU template for `unixnu-virt`. The default `apple-vz` uses a [VZ runner](native/macos-vz-runner/) and a [guest helper](native/macos-helper/), included in the Apple silicon archive |
| Windows | `clivm setup --target windows --dir ./templates/windows` | QEMU, swtpm, `CLIVM_WIN_FIRMWARE` and a Windows ARM64 image with the guest helper |
| HarmonyOS / OpenHarmony | `clivm setup --target harmonyos` | QEMU and `qemu-img`. Setup downloads the OpenHarmony image and `hdc` tools |

For standard `.hap` builds, **`openharmony-qemu` needs neither DevEco Studio nor a Huawei ID**. To test commercial HMS Kits, configure a DevEco emulator and use `clivm up --provider deveco-emu`. See the [platform guide](https://lenzhang.github.io/clivm/docs.html#install) for configuration details.

## 60-second workflow

Start in your app repository with a debug build ready. `clivm init` generates `clivm.yaml`. Check `target`, `app_id` and `artifact_path` before running `up`. The skill installer configures Claude Code, Codex, Antigravity, Cursor and ZCode for your user account.

```sh
clivm init
clivm skill install --all
clivm up
clivm capabilities
clivm ui --interactive
```

**Verify a write.** In [Android Verify Lab](apps/verify-lab/android/), enter a task and tap **Add Task**. Replace `@e1` and `@e3` with the field and button references from each fresh UI read. The last query should return `Demo`. This example uses a debuggable APK, `sqlite3` on the host and emulator, and FFmpeg with libx264 for MP4 output.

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

**Capture a bug.** Run `clivm share --mode interactive --ttl 15m` and open the link. The listener defaults to loopback. For another device, [configure a LAN listener or relay](https://lenzhang.github.io/clivm/docs.html#publish). Use test data because the export can include typed text. After the tester takes over, reproduces the issue and releases control, export the steps before stopping the share.

```sh
clivm share --export-repro repro.yaml
clivm share --stop
clivm down
```

Review the YAML, restore the initial state in a new session and run `clivm do repro.yaml` to replay it.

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
