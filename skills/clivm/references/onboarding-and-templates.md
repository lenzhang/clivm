# Prepare a repeatable guest

## Prepare the daemon host

When `clivm up` reports a missing runtime or template, run `clivm doctor`
on the machine running `clivmd`. Use `clivm doctor --json` to read each
target's missing items and suggested command. Preview with
`clivm setup --dry-run`. Plain `clivm setup` defaults to `--target all`
and can provision from local files and cached archives. Use a trusted CLIVM
checkout for source builds. Setup records discoveries in `~/.clivm/host.json`
or `CLIVM_HOST_CONFIG`. Restart a running daemon to load the new settings.

Use `clivm setup --target <os>` for one platform. Explicit Android and
HarmonyOS setup can download missing images. To allow large downloads for
both, run `clivm setup --target all --download`.

- `clivm setup --target harmonyos` installs the `openharmony-qemu` images.
  Put QEMU and `qemu-img` on PATH. Setup skips the SDK download if it verifies
  an existing `hdc`, including one from DevEco Studio or `CLIVM_HDC_PATH`.
  If the SDK download fails, retry with `--from-sdk-archive PATH` to reuse
  the installed images. For offline setup, also supply `--from-emulator-zip PATH`.
- `clivm setup --target android` uses an existing AVD or `--avd NAME`.
  With an empty AVD list, it creates `clivm_api35` using a compatible local
  system image or downloads API 35 via `sdkmanager`. The provider runs the
  AVD headlessly. FastUI builds require a JDK, Android SDK Platform 35 and
  build-tools. Set `ANDROID_HOME` for the daemon if needed.
- `clivm setup --target ios` on macOS reuses a configured simulator or
  creates an isolated `CLIVM-iPhone` template and saves its UDID. If the
  runtime is missing, run `xcodebuild -downloadPlatform iOS` and repeat setup.
- `clivm setup --target macos` builds the guest helper and signs the VZ
  runner on macOS, rebuilding them when their sources change. It also
  discovers existing macOS VZ and UniXNU templates.
- `clivm setup --target windows` finds QEMU, `qemu-img`, `swtpm`, UEFI
  firmware and an installed Windows template.

## Stage desktop installation media

Replace the example paths with trusted local media for the requested OS.

```sh
clivm template build --name win11 --target windows --from-iso /path/to/Win11_Arm64.iso --out ~/.clivm/templates
```

Run `clivm template inspect ~/.clivm/templates/win11 --json`. Check the
media SHA-256, disk plan and `first_boot` instructions. The builder stages
media and provisioning files. Complete installation on a writable disk
before using the guest. Windows setup uses the answer file and helper
instructions under `provisioning/`. Keep the staged bundle immutable. Run
`clivm setup --target <os> --dir PATH` with the powered-off guest's
directory, then check `clivm doctor` again.

A macOS template needs no staging or console. On an Apple silicon Mac with
macOS 27 or later, `clivm template prepare --target macos --name macos
--download` downloads the newest restore image this Mac supports (about
25 GB, resumable, cached in `~/.clivm/cache`), installs it, creates a
`clivm` user through guest provisioning, gives the guest the host's time
zone, installs the guest helper over SSH and grants its TCC permissions in
the powered-off disk. It then boots
the template once so the helper clears what macOS shows on a first login,
such as the screen capture confirmation and notification banners, and
boots a clone to check it. The install takes about 3 minutes and the rest
about 2. Prepare keeps the fresh install in `~/.clivm/templates/.installs`,
so the next prepare from the same restore image skips it; delete it to
free space. Use `--ipsw FILE` for a restore image you already have, or
`--source DIR` to install a newer helper in an existing template. macOS
ties the screen recording permission to the helper binary, so a new
helper always needs prepare. The template keeps the guest account's
password in `clivm-prepared.json`, readable only by you. Then run
`clivm setup --target macos --dir ~/.clivm/templates/macos`.

An installed Windows image also needs the guest helper and the virtio
drivers. `clivm template prepare --target windows --source NAME --name NEW
--app-id ID --executable 'C:\App\App.exe' --download` installs them in a
copy of the template without anyone at the console, then boots the copy to
check it. The guest must sign in automatically to an administrator account.
See the [QEMU provider README](https://github.com/lenzhang/clivm/blob/main/internal/providers/qemu/README.md#prepare-a-windows-template).
`clivm doctor --target windows` warns about a missing NVRAM boot entry or a
disk under 40 GiB and shows the display and disk bus. Use
`CLIVM_QEMU_DISK_BUS=nvme` for an image without the viostor driver. A prepared
template gets a virtio-gpu screen of 1280x800, and `CLIVM_QEMU_RESOLUTION=1920x1080`
changes the size. Set `CLIVM_QEMU_DISPLAY=virtio-gpu-pci` for an image where
you installed viogpudo yourself. Restart clivmd after changing these variables.
If `clivm up` reports that the guest helper did not answer, open the
screendump path in the error before retrying.

## Tune emulator and VM options

clivmd reads these optional variables at startup. Restart it after a change.
Defaults are unchanged when a variable is unset. Options that would open a
window or replace an endpoint CLIVM manages are rejected.

| Target | Variables |
| --- | --- |
| Android | `CLIVM_ANDROID_GPU` sets the emulator `-gpu` mode (default `host` on macOS and `swiftshader_indirect` elsewhere; a snapshot always starts with the mode it was saved with). `CLIVM_ANDROID_EMULATOR_ARGS` adds emulator options, such as `-memory 4096`. |
| Windows | `CLIVM_QEMU_DISPLAY`, `CLIVM_QEMU_RESOLUTION`, `CLIVM_QEMU_DISK_BUS`, `CLIVM_QEMU_EXTRA_ARGS` and `CLIVM_QEMU_BOOT_TIMEOUT` (default 3m; a busy host needs longer). |
| macOS, apple-vz | `CLIVM_VZ_CPUS` (default 4), `CLIVM_VZ_MEMORY_MIB` (default 8192, at least 4096) and `CLIVM_VZ_DISPLAY` (default `1440x900@80`; at 150 PPI or more the guest uses a 2x backing scale, and UI bounds, screenshots and coordinate taps stay in frame pixels). `CLIVM_VZ_RUNNER` names a runner binary. |
| macOS, UniXNU | `CLIVM_UNIXNU_GPU` (`virtio-gpu`, `ramfb`, or `droidvm-gpu` with crosvm), `CLIVM_UNIXNU_RESOLUTION` and, with QEMU, `CLIVM_UNIXNU_EXTRA_ARGS`. |
| OpenHarmony | `CLIVM_OPENHARMONY_RESOLUTION` (default 360x720), `CLIVM_OPENHARMONY_CPUS` (at least 2), `CLIVM_OPENHARMONY_MEMORY_MIB` (default 4096) and `CLIVM_OPENHARMONY_BOOT_TIMEOUT` (default 3m; TCG emulation may need 10m). |
| HarmonyOS (DevEco) | `clivm setup --target harmonyos --deveco DEVICE` chooses the DevEco device and prepares a copy that starts within seconds; use it with `clivm up --target harmonyos --provider deveco-emu`. `CLIVM_HARMONY_EMULATOR` names another device for one clivmd. `CLIVM_HARMONY_MAX_CLOCK_SKEW_MS` (1000 to 600000, default 1000) accepts a guest clock that is off by more. That clock cannot be set, so do not run time-sensitive checks above 1000. |

Extra-argument variables are split like a shell command line, with quotes
and backslashes but no expansion. clivmd starts macOS guests with apple-vz
when the configured template is a prepared VZ bundle, and with
`unixnu-virt` from a UniXNU template. Apple's license allows two macOS VMs
at a time on one Mac, so a third macOS session fails until another ends.

When a guest fails to start, the error names the step that stalled, the
last error and the end of the emulator or QEMU log. QEMU guests also save
a screenshot under `diagnostics/` next to the session directories. Read
that path before retrying.

## First checkout

- Where available, run `clivm init` at the app root. Review the detected
  target, app ID, build suggestion and relative artifact path. Build the
  debug artifact using the project's documented task. The build command in
  the generated `clivm.yaml` is a comment. For multiple targets, keep one
  target per file and use `clivm up path/to/ios.yaml`.
- If init is unavailable, create a minimal `clivm.yaml` with `name`, `target`,
  `app_id` and `artifact_path`. Use the installed guest package ID. Keep the
  session binding under `.clivm/` local.
- Install only the agents requested. Use `clivm skill install --all` when
  available and all five destinations are intended. Review the reported
  locations and changed files. Zcode uses its home directory even when
  other agents use project scope.

## Templates and storage

Use `clivm template list` to check the local inventory. Match guest OS,
architecture and permission policy. Use `clivm template pull` for an approved
published base, or `clivm template build` for a new base from trusted inputs.
Check each subcommand's help for the required template arguments.
Use `clivm template warm` to prepare local capacity before timing a run.
Choose first_run when permission prompts are part of the test.

Mount a shared NAS backing image read-only and pin its version. Put each
writable qcow2 overlay on local storage. Keep the base available and immutable
for the overlay's lifetime. Never share live overlays or memory checkpoints.
Release disposable leases with `clivm down`.

## App snapshots

In v0.4.0, `clivm snapshot` saves a pre-installed app and its local data on
macOS, Windows, Android, iOS and HarmonyOS / OpenHarmony. Prepare a session
for the intended target. This example uses Verify Lab v1.2 on HarmonyOS.
Check the active session before saving, especially if `CLIVM_SESSION` is set.

```sh
clivm up
# Finish onboarding, sign in with a test account or load test data.
clivm snapshot save app-v1.2 --description "Pre-installed v1.2 with onboarding completed"
clivm snapshot list
clivm snapshot list --target harmonyos
clivm snapshot inspect app-v1.2
```

Check the target and app before restoring. Without `--artifact`, the first
command starts the pre-installed app directly. The second restores the same
snapshot and upgrades the app in a separate session. Choose the command that
matches the test.

```sh
clivm up --snapshot app-v1.2
clivm up --snapshot app-v1.2 --artifact build/new.hap
```

Each session writes to its own copy-on-write (CoW) clone or qcow2 overlay.
Multiple sessions can run concurrently without modifying the saved snapshot.
macOS is the exception: a macOS snapshot saves the running VM, and a restore
brings back that VM with its machine identity. macOS runs one copy of it at
a time, so while one session runs a macOS snapshot or a clone of it, another
`clivm up --snapshot` answers `host_busy` at once. Run it after `clivm down`,
or start the second session from the template and deploy the app. The first
restore after clivmd starts checks the snapshot's SHA-256 digests, about 40
seconds for a 64 GB disk; later restores reuse them while the files stay
unchanged.

Windows (`qemu-hvf-win`), OpenHarmony (`openharmony-qemu`) and `vphone` snapshots also
hold the memory of the running guest, so a restore continues it. See
[fast starts and real boots](#fast-starts-and-real-boots). The memory can hold
secrets that the guest had in use. It stays in the snapshot directory and out
of exports. `--disk-only` leaves it out, for a smaller snapshot.

After the Restore Barrier completes, check `clivm capabilities` and `clivm proc`,
then read fresh UI refs. Use explicit session IDs when switching between runs.

To restore the snapshot by default with `clivm up`, use this project
configuration in `clivm.yaml`.

```yaml
name: verify-lab
target: harmonyos
app_id: com.clivm.verifylab
snapshot: app-v1.2
```

For a local zero-copy CoW clone, run `clone`. To transfer a snapshot across
directories, via a NAS or to a teammate’s machine, use `export` to create a
portable archive. Check that the saved test data is suitable for sharing.
Android snapshots cannot be exported: part of them stays in the AVD.

```sh
clivm snapshot clone app-v1.2 app-v1.2-experiment
clivm snapshot export app-v1.2 ./app-v1.2.tar.gz
```

Copy the archive to the destination. Run `import` there to verify the SHA-256
checksum and register the snapshot.

```sh
clivm snapshot import ./app-v1.2.tar.gz --name app-v1.2
```

On the source machine, remove the experimental clone only after all sessions
that depend on it have ended.

```sh
clivm snapshot delete app-v1.2-experiment
```

## apksim

`--provider apksim` runs one Android app without an emulator, on a Mac with
Apple silicon. It is experimental, and only used when named.

Unpack a release of <https://github.com/aglose/apksim> (tested with 0.103.0)
and put its `apksim` on PATH, or set `CLIVM_APKSIM_BIN` before `clivmd` starts.
`clivm doctor --target android` then lists it. CLIVM keeps its data in
`~/.clivm/apksim`. The first session downloads a test app of 22 MB and
prepares a startup cache in the background, which takes 1 to 2 minutes of CPU
time once.

```sh
clivm up --target android --provider apksim --app-id com.example.app --artifact app-debug.apk
```

- Works: `deploy`, `ui`, `act`, `screenshot`, `share`, `state sql` on
  `@sandbox`, `proc`, crash events, `reset process` and `reset app-data`.
- Missing: WebView content (blank), Google Play services, separate processes,
  permissions and other apps, snapshots, `clock`. The framework is always
  Android 17's, whatever the app targets.
- Every session has its own data, which `clivm down` deletes. Several sessions
  can run at once.
- The app's code runs as your user on the Mac, not in a virtual machine. Use
  apksim only for apps you trust, such as your own builds.

## vphone

`--provider vphone` runs iOS itself in a virtual machine and installs device
builds, on a Mac with an M2 or newer and macOS 15.2 or newer. It is
experimental, and only used when named. It needs no change to the security
settings of the Mac and no administrator password.

Unpack a release of <https://github.com/Lakr233/vphone-cli> (tested with 3.2.2)
where it can stay, such as `~/.clivm/vphone`. Then build the phone that
sessions are copies of. This takes about 20 minutes and 20 GB of disk (40 GB
while it runs), and downloads 13 GB from Apple if you do not name the files:

```sh
clivm setup --target ios --vphone ~/.clivm/vphone/VPhone.bundle
clivm setup --target ios --vphone ~/.clivm/vphone/VPhone.bundle --iphone-ipsw iPhone17,3_27.2_24B119_Restore.ipsw --cloudos-ipsw cloudOS-27.2-24B115.ipsw
clivm up --target ios --provider vphone --artifact Demo.ipa
```

vphone-cli changes Apple's firmware so that it runs in a virtual machine.
Whether you may use it that way is for you to decide.

- Works: `deploy` of an `.ipa` or an `.app` built for `iphoneos`, `ui`, `act`,
  `screenshot`, `share`, `state sql` on `@sandbox`, `proc`, crash events,
  `snapshot save`, `reset process` and `reset app-data`.
- The app is signed again as it is installed. Its signature, profile and
  entitlements are not checked, and a wrong one goes unnoticed. An app from the
  App Store is encrypted and does not run.
- Missing: App Store, Apple Pay, iCloud sign-in, push from Apple's servers, camera,
  Face ID, NFC, mobile network, `clock`, `snapshot export`. Speed says nothing
  about an iPhone's.

### Several phones at once

Each `clivm up` starts a phone with its own UDID, network and data, and a copy
takes little disk. Start several together, and address each by its name:

```sh
clivm up --target ios --provider vphone --artifact Demo.ipa --as sender,receiver
```

- Start only as many as the test needs. A phone keeps about 3.4 GB of memory
  (6 GB after a fast start or from a snapshot, which is also the most) until
  `clivm down`, and 4 processors busy while it boots.
- By default the phones get half of the Mac's memory, and no more processors
  than it has: 4 phones on a Mac with 18 cores and 64 GB. `clivm doctor` shows
  the number, and one more ends with `host_busy`. Half of the processors boot
  phones, and further phones wait for their turn.
- `CLIVM_VPHONE_MAX` sets another limit, `CLIVM_VPHONE_MEMORY_MIB` (6144) and
  `CLIVM_VPHONE_CPUS` (4) another size. Set them before `clivmd` starts. Eight
  phones ran at once on that Mac, each with its own data, but nothing else
  could be done on it meanwhile. Use that on a Mac that only runs tests, with
  2 processors for each phone, which has all eight ready sooner.
- The app is open 20 to 28 seconds after `clivm up`, also with two at once.
  `clivm setup --target ios --fast-start` has them continue a booted phone
  instead: 5 to 7 seconds, and 9 for two at once on a busy Mac. The setup takes
  about 2 minutes and 7 GB.
- Phones that continue from one state, be it the fast start or a snapshot, have
  their own data, network and random numbers, but the same UDID, and their Secure
  Enclaves make the same keys in the same order. For tests of keys kept there,
  passkeys or end-to-end encryption, start them with `--cold`. `start_note`
  says so when two of them run.
- `snapshot save` holds the phone for about 13 seconds, and it goes on with its
  apps. The snapshot takes 6.5 GB, and the app is open 6 to 8 seconds after
  `clivm up --snapshot NAME`. `--disk-only` leaves the memory out: the phone is
  shut down and started again for it, and every restore boots.
- Phones of one snapshot start with the same app data: the same sign-in,
  keychain and `identifierForVendor`. If a server must tell them apart, start
  them without the snapshot and deploy the app to each.

## Fast starts and real boots

`start` in the session is `booted` or `continued`. This is what each command
does:

| Target (provider) | `clivm up` | `clivm up --snapshot NAME` | `--cold` |
| --- | --- | --- | --- |
| Windows (`qemu-hvf-win`), OpenHarmony (`openharmony-qemu`) | continues with fast start on, else boots | continues on the host that saved it, else boots | boots the template or the snapshot's disk |
| HarmonyOS (`deveco-emu`) | continues the copy that `clivm setup --deveco` prepared | boots | boots |
| Android | continues with fast start on, else boots | continues, or fails with the reason | boots; refused with `--snapshot` |
| macOS (`apple-vz`) | boots | continues, with the app still running | boots; refused with `--snapshot` |
| iOS (`vphone`) | continues with fast start on, else boots | continues on the Mac that saved it, else boots | boots the template or the snapshot's disk |
| iOS (Simulator) | boots | boots | boots |

`clivm reset device` reboots a Windows, OpenHarmony or DevEco guest with the
disk of this session. On macOS it goes back to the template or snapshot, and on
iOS it erases the simulator with its apps and data. Android refuses it.

`clivm setup --target windows --fast-start` (or `harmonyos`, `android`, `ios` for `vphone`) boots the template
once, lets it settle, saves that guest as the snapshot `fast-start-...` and has
plain `clivm up` start from it. It holds no app and no data of a project.
`--fast-start=false` turns it off and deletes the snapshot. For DevEco, repeat
`clivm setup --target harmonyos --deveco NAME --force` instead.

With fast start on, an Android session gets its own copy of the AVD's disk:
what it installs is gone after `clivm down`, and several sessions can use the
AVD at once. The emulator cannot save such a session: to make an app snapshot,
start with `clivm up --cold`, prepare the app and save that session. A session
from an app snapshot cannot be saved again either. Without it, or with `--cold`, a session writes to the AVD itself,
and only one can run. An AVD set to Cold Boot ignores saved states: choose
Quick Boot for it in Android Studio, or set `fastboot.forceColdBoot=no` in its
`config.ini`.

A saved memory state only fits the QEMU or vphone-cli, guest settings, template and system
version of the host it was made with. Otherwise the guest boots, and
`start_note` gives the reason and the command that makes a new state:

- The template has changed, or the snapshot is gone: repeat the setup.
- The memory did not fit or failed: usual after an update of QEMU, vphone-cli or the host's
  system. Repeat the setup, or save the app snapshot again. Until then the
  snapshot boots from its disk, with its app and data.
- Android: the AVD's settings or system image have changed, or the emulator did
  not load the state. Repeat the setup, or save the app snapshot again.
- An older Windows helper cannot set the guest's clock forward: run
  `clivm template prepare` again.

Guests continued from one state start with the same random state and the same
running processes. Their disks, ports and networks are separate. On `vphone`,
apps started afterwards got different random numbers and UUIDs in tests, but
the same keys from the Secure Enclave.

## Incremental loop

After `clivm up`, check `clivm capabilities` and `clivm proc`. On supported
builds use `clivm deploy --mode hot ./app.apk` with the actual artifact.
Treat <3s as a warm-loop goal. Measure through the first verified UI change
and confirm the running build. Fall back to `clivm deploy ./app.apk --mode upgrade`
for unsupported changes. Refresh refs if the epoch or process changed.

Use `clivm state roots` to locate app data, then query sandbox SQLite with
`clivm state sql --db main 'SELECT count(*) FROM items'`. Replace the database
and table with the app's own names. Queries are read-only on all five
platforms, including OpenHarmony RDB SQLite with WAL support.
