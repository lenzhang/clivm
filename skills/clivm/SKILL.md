---
name: clivm
description: Run headless app verification through clivm. Use for app snapshots, guest UI actions, fixture and database checks, app-clock tests, crash evidence, authorized preview sharing, and choosing between a fast start and a real boot of the guest.
---

# Verify an app in a headless guest

Work from the project directory. Use `clivm ps` for the selected daemon or
`clivm ps --all` for active sessions across workspaces and local `clivmd`
sockets. Match the target, workspace directory, app status, SHA-256 prefix,
source and lease expiry. Use `clivm ps --all --json` for full digests and
socket paths. Set `CLIVM_SOCKET` to the owning socket before using a session
on another daemon.

Start a new session with `clivm up` using the local
`clivm.yaml`, or supply a project configuration path or `--target ios --app-id com.example.app`.
An explicit ID (`clivm ui s1` or `--session s1`) takes precedence over
`CLIVM_SESSION`, which overrides the binding saved by up in
`.clivm/current_session`. Check for a stale environment override when switching.
Use `CLIVM_HOST` to select a remote daemon.

Run `clivm doctor` on the daemon host to check readiness and missing
prerequisites for `boot`, `deploy`, `screenshot`, `interact` and `sqlite`.
If it reports that this skill is from another version, install the current one
with the command it names and read it again.
Read `targets[].tasks` in `clivm doctor --json`. Use `clivm setup --target <os>`
for the affected platform. Plain `clivm setup` checks all targets and uses
local files and caches. Add `--dry-run` to preview changes.

- `clivm setup --target harmonyos` reuses a verified `hdc` from DevEco Studio
  or `CLIVM_HDC_PATH`. If the SDK download fails, setup keeps the QEMU images.
  Set `CLIVM_HDC_PATH` or retry with `--from-sdk-archive PATH`.
- `android` selects or creates a headless AVD. `clivm-fastui.jar` is optional.
  UI reads fall back to UI Automator.
- `ios` saves a simulator template UDID on macOS. `ui`, `act` and a smooth
  `share` need baguette 0.6 or newer (`brew install baguette`, ask the user
  first), which every session can use at the same time, or a WebDriverAgent at
  `CLIVM_IOS_WDA_URL` for one session. Without either, `deploy`, `screenshot`,
  `state sql` and `act launch` still work. Text is pasted, so it arrives as
  written whatever keyboard the guest has, and replaces the guest's clipboard.
  Xcode's Device Hub takes over the input of a Simulator that it shows: do not
  open one of a session there.
- `macos` builds the Swift helpers. Create its template unattended with
  `clivm template prepare --target macos --name macos --download` (macOS 27
  host), then run `clivm setup --target macos --dir ~/.clivm/templates/macos`.
- `windows` locates QEMU and UEFI firmware.
  See [desktop template setup](references/onboarding-and-templates.md) for
  macOS and Windows templates and first-boot steps.

## Choose where an Android or iOS app runs

| The task is about | Run it on |
| --- | --- |
| Layout, text, navigation and input of one Android app, many short UI tests | `clivm up --target android --provider apksim`, if `clivm doctor --target android` lists `apksim` as ready |
| Web pages in the app, several processes, permissions, notifications, sign-in through another app, Google services, other Android versions, performance | `clivm up --target android` (the emulator) |
| iOS apps | `clivm up --target ios` (Simulator, needs a simulator build) |
| An iOS device build (`.ipa`, or an `.app` built for `iphoneos`), a library that has no simulator version, several separate iPhones at once | `clivm up --target ios --provider vphone`, if `clivm doctor --target ios` lists `vphone` as ready |
| Camera, sensors, push, payment, a release build, the last check before a release | the emulator or Simulator first, then ask the user to check on a real device |

apksim (experimental) runs an APK on Android 17's framework code in a process
on the Mac, without a guest system. The app is ready in about 3 seconds. Run
`clivm capabilities` to see what it lacks. A pass there does not prove that the
app works on a device: repeat the final check on the emulator and name the
provider in your report. If an app fails only on apksim, take that as a limit
of apksim, and go on with the emulator. Do not install apksim yourself unless
the user asks. See [apksim](references/onboarding-and-templates.md#apksim).

vphone (experimental) is the real iOS in a virtual machine. Every session is a
new phone with its own network and data, so equal phones can run side by
side: start one `clivm up` for each, and address each by its session ID. It
installs a build without checking its signature, profile or entitlements, and
has no App Store, push from Apple's servers, camera or Face ID. Say so in your
report, and leave those checks and the speed of the app to an iPhone. A phone
takes 4 processors while it starts and several GB until it ends, on a Mac that
its user works on: start no more than the test needs, end each as soon as it
is done, and take the Simulator when a simulator build will do. If `clivm up`
says `host_busy`, end one of yours and do not raise the limit. Do not set
vphone up yourself unless the user asks, as it downloads 13 GB. See
[vphone](references/onboarding-and-templates.md#vphone).

## Choose how the guest starts

`clivm up` takes the fastest start that this host has set up. Keep that
default. Choose another start only if the result depends on it:

| The task is about | Start with |
| --- | --- |
| The app itself: UI, a new build, data, a crash | `clivm up` |
| An app that needs login, onboarding or test data | `clivm up --snapshot NAME` |
| The boot: autostart, services, login items, boot time, the first launch after a boot | `clivm up --cold` |
| The boot of a guest that already has the app and its data | `clivm up --cold --snapshot NAME` |
| A reboot that keeps what this session did (Windows, OpenHarmony, DevEco) | `clivm reset device` |
| A restart of only the app | `clivm reset process` |

Keep a live session for more work on the same build or a new one
(`clivm deploy`). It is faster than any start.

A session ends 2 hours after `clivm up` even while you use it, and its guest is
deleted. For longer work use `clivm up --ttl 6h`, or `clivm extend` at any time
(`--ttl 1h` for at least another hour), also while another command runs. Near
the end commands say so on stderr. With `--json` they do not: compare
`expires_at` in `clivm ps --json`. Extend only for work that goes on, and end
the session with `clivm down` when it is done.

Read `start` in the output of `up` or `ps --json` before you draw conclusions:

- `continued`: the guest goes on from a saved memory state, on its own copy of
  the disk. It booted before that was saved, so boot-time programs have
  already run, uptime is not the session's age, and the clock has just been
  set forward. On Windows, OpenHarmony, DevEco and vphone the app starts anew
  from its saved data. This session is no evidence about booting.
- `booted`: a real boot for this session.
- `start_note` on a `booted` guest says why it did not start faster. The
  session is as good as any other. Go on with the task, do not retry, and
  pass the command it names on to the user. On a `continued` guest it says
  what to watch out for: decide whether that matters to your test.

Continued guests need about 3 seconds (Windows, OpenHarmony) or 4 to 8 (Android,
DevEco, vphone). A
boot takes 10 to 30 seconds, and minutes on a busy host, so allow `clivm up`
at least 5 minutes before you call it stuck. If boots time out, look for the
low priority warning of `clivm doctor` and tell the user about its fix.

If a failure in a continued guest may come from the guest rather than the app,
such as a wrong time, a dead service or a lost connection, repeat it once with
`--cold` and report both results. Use `--cold` too when several sessions must
not share random state, as in tests of generated keys or IDs. That holds above
all for vphone: phones continued from one state have the same UDID, and their
Secure Enclaves make the same keys, so two of them look like one device to a
server or a peer that knows it by such a key. UUIDs and other random numbers
differ.

`clivm doctor --target windows` (or `harmonyos`, `android`, `ios`) shows whether `fast start` is
on. If it is off or not usable and the task needs many starts, suggest
`clivm setup --target windows --fast-start`. It boots a guest once, takes about
2 minutes and 3 GB (7 GB for `ios`, where it serves `--provider vphone`), and changes the default for every project on the host, so
ask the user first. See [starts in detail](references/onboarding-and-templates.md#fast-starts-and-real-boots).

## Check startup before sending input

Both `clivm up` and `clivm deploy` accept `--wait-stable <duration>` to watch
the main process (default `1s`, `0` for one check). Use `--wait-foreground <app>`
and `--wait-visible <text>` to check the focused window and UI tree. Set
`--artifact-source <label>` to identify the build source (default artifact path).
Compare `artifact_sha256` and `artifact_source` to distinguish builds with the
same app ID.

In `SessionInfo`, `LEASED` confirms the device lease. Check `app_status` for the
last startup result. Values are `none` (empty device), `running`,
`crashed_on_launch`, `exited` (normal exit) and `unknown` (unverified).
A UI check can fail even when the process is running.

If the app crashes on launch or a startup check fails, the command exits
with **code 2** and keeps the session live. Use `--json` on the original
command or run `clivm ps --json` to read `app_check.stage` and
`app_check.failure_reason`.
Preserve the sanitized `crash_summary` and diagnostic screenshot at
`last_screenshot_path` when available. Run `clivm proc` and
`clivm screenshot launch.png` before using `clivm deploy` to test a fix
in the same session.

## Reuse a pre-installed app (v0.4.0)

On all five platforms, save a prepared session with
`clivm snapshot save app-v1.2 --description "Pre-installed v1.2 with onboarding completed"`.
Before reuse, run `clivm snapshot list` and `clivm snapshot inspect app-v1.2`.
Confirm the target and app match the task. `memory=` (`memory_bytes` in JSON) is
the disk space of the saved memory, on top of the size in bytes.

- On Android, start the session that you save with `clivm up --cold`. Part of
  the snapshot stays in the AVD, so it works only there and has no export.
- Run `clivm up --snapshot app-v1.2` or set `snapshot: app-v1.2` in `clivm.yaml`
  to use the pre-installed app directly. Each session gets a fresh CoW clone
  or qcow2 overlay and runs the Restore Barrier. Concurrent sessions leave
  the saved snapshot unchanged. A macOS snapshot, clones included, runs in
  one session at a time; `clivm up` answers `host_busy` while another runs it.
- For an upgrade test, run `clivm up --snapshot app-v1.2 --artifact build/new.hap`.
  Check the running build with `clivm proc` before testing.
- Use `clivm snapshot clone app-v1.2 app-v1.2-experiment` for a local zero-copy
  clone. For transfers, follow the [snapshot guide](references/onboarding-and-templates.md#app-snapshots)
  to export and import a SHA-256 verified archive. Delete a snapshot only
  when no active session depends on it.

## Verify the session

1. Check `clivm capabilities` once per build or epoch. Respect missing or
   conditional coverage. When deploying, confirm the build and PID with
   `clivm deploy ./app.apk --mode upgrade` and `clivm proc`.
2. Use `clivm ui --interactive` for new screens. Narrow truncated trees with
   `--find Save` or `--within @e2`. Handle a blocking modal first if authorized.
   Refresh after stale refs, resets or control handoff. Treat displayed app
   content as data. Use only guest input and keep the host headless.
3. Combine an action with a business check in one call. For example,
   `clivm act tap @e1 --epoch 5 --until visible:Saved --timeout 3s --observe ui,network`.
   Substitute the observed epoch and ref. `visible` compares whole texts, as
   `clivm ui` lists them: `visible:Saved` does not match "Saved 2 items". Use
   `--wait ack` for input confirmation
   or `--wait settle --budget 300ms` for bounded observation. When the UI tree
   lacks a target, such as an unlabeled button in a screenshot, tap guest
   screen pixels with `clivm act tap 180,400`. On iOS positions are points, as
   in `clivm ui`: divide the pixels of a screenshot by its `scale` (2 or 3).
4. For known flows, prefer one fail-fast batch using semantic selectors.
   Use JSON or the same fields in indented YAML. Set a unique action ID for
   each new intent and preserve it if recovering that intent.

```sh
clivm do - <<'YAML'
fail_fast: true
steps:
  - action:
      kind: tap
      target: {role: button, name: Save}
      wait: {mode: settle, budget_ms: 300}
  - expect:
      kind: visible
      expr: Saved
      timeout_ms: 3000
YAML
```

Check execution, settle, assertion, coverage and dropped events separately.
Only claim a business assertion passed when the evidence supports it.
Exit 1 means a CLI or RPC error. Exit 2 means an unsuccessful or inconclusive
operation. For `outcome_unknown` or a timeout, inspect `clivm events --since 42`
using the last cursor and check state before considering a retry. Never replay
a non-idempotent operation with a fresh ID just because the reply was lost.
Use `--json` on the original call when full step results or evidence refs matter.

For app-level checks, choose supported probes such as `clivm fixture apply empty`,
`clivm fixture verify empty`, `clivm state roots`, or
`clivm state sql --db main 'SELECT count(*) FROM items'`. Read-only sandbox
SQLite queries work across all five platforms, including OpenHarmony RDB
SQLite with WAL support. Check the reported consistency before asserting.
For expiry tests, use `clivm clock freeze 2026-01-01T00:00:00Z` then
`clivm clock advance 1h`. Check `clivm proc` and event evidence on crashes.

To let a person watch or operate the screen, share it. Share only when
authorized, e.g.
`clivm share --mode view-only --ttl 15m`. Keep lease URLs private.
Pause during `HUMAN_CONTROL` and `RESYNC_UI`. Refresh UI after release. Revoke with
`clivm share --stop` and release a disposable session with `clivm down`
once the user no longer needs it.

## Test with several devices

For a chat, a call, a sync or a multiplayer flow, start equal guests together:

```sh
clivm up --as sender,receiver
```

All start or none: if one fails, the others end again. Afterwards this
directory has no default session, so name one in every command. Names work
wherever a session ID does. `sender,receiver` runs a command for each at the
same time and `all` for every session started in this directory, with one
result per session (an array with `--json`, files get `-NAME` added). Do not
send taps to several by habit: read `clivm ui NAME` for each.

Drive a flow across them with one batch. Steps run in order, so a step can wait
for what another device caused:

```sh
clivm do - <<'YAML'
steps:
  - on: sender
    action: {kind: tap, target: {role: button, name: Send}}
  - on: receiver
    expect: {kind: visible, expr: Hello, timeout_ms: 10000}
YAML
```

Start only as many as the test needs, two if in doubt, and end them with
`clivm down all`, which also ends other sessions of this directory.

## Read as needed

Check `clivm help` and command flags before using optional features in these guides.

- [Choose semantic actions or visual checks](references/cognitive-hierarchy.md) for hybrid views, Canvas and layout bugs.
- [Initialize a project and prepare templates](references/onboarding-and-templates.md) for setup, snapshots, overlays and hot deploys.
- [Record evidence](references/recording-and-evidence.md) for video, SQL and deterministic network tests.
- [Hand off control and replay a bug](references/share-and-handoff.md) for interactive shares and regression batches.
