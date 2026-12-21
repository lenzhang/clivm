# Headless macOS runner

`clivm-vz-runner` runs macOS guests with Apple's Virtualization framework,
with no window. clivmd starts one runner process for each macOS session.
`clivm template prepare --target macos` uses it to install macOS and
prepare the template.

Build it on Apple silicon with Xcode 27 (the macOS 27 SDK). Some APIs are
guarded for macOS 27, but the SDK declarations are required to compile. Sign it with the
virtualization entitlement, or no VM starts. `clivm setup --target macos`
builds and signs it, then installs it next to `clivmd` and in `~/.clivm/bin`.
Setup rebuilds it when its sources change.

```sh
swift build -c release
runner="$(swift build -c release --show-bin-path)/clivm-vz-runner"
codesign --force --sign - --entitlements clivm-vz.entitlements "$runner"
"$runner" version
"$runner" inspect-host
```

`version` prints the command protocol and whether the binary has the
entitlement. clivmd refuses a runner with an older protocol. `inspect-host`
reports the VM limits and the newest restore image this Mac supports. It
also says whether the host offers guest provisioning (macOS 27).

## Bundles

A VM bundle is a directory with four files. clivmd clones the whole
directory for each session with APFS clonefile, and never changes the
template.

| File | Contents |
| --- | --- |
| `Disk.img` | Raw, sparse system disk |
| `Aux.img` | Auxiliary storage (NVRAM) |
| `HardwareModel.bin` | Hardware model from the restore image |
| `MachineIdentifier.bin` | Machine identifier |
| `MACAddress` | The network MAC address the bundle last ran with, written by clivmd |

```sh
"$runner" install --ipsw UniversalMac_27.3_26C62_Restore.ipsw --bundle macos27 --disk-gib 64
```

`install` creates the bundle and installs macOS from the restore image. It
writes JSON lines to standard output, such as `{"event":"progress","percent":40}`,
and removes the bundle if installation fails.

## Running a VM

```sh
"$runner" machine-id --out MachineIdentifier.bin
"$runner" run --bundle macos27 --cpus 4 --memory-mib 8192 --display 1440x900@80 \
    --control-sock /tmp/vz/c.sock --guest-sock /tmp/vz/g.sock
```

Each running clone needs its own machine identifier. clivmd writes a new
one before each cold boot, and the runner refuses to start a second VM
with an identifier that is already running. When the VM is running, the
runner prints `{"event":"running","mac":"..."}`. It exits when the guest
powers off or after `stop`.

`--guest-sock` is a Unix socket on the host. Each connection to it opens
a virtio socket connection to `--guest-port` in the guest (7733 by
default), where the CLIVM guest helper listens. The guest needs no
network for this.

To create the first user on a fresh install's first boot, pass
`--provision-user`, `--provision-password-file`, and optionally
`--provision-full-name`, `--provision-autologin true` and
`--provision-ssh true`. This skips Setup Assistant. It needs a macOS 27
host and guest.

`--restore-state FILE` restores a saved VM instead of booting. Use it with
the bundle that was saved with the state, and pass that VM's MAC address
with `--mac`: Virtualization restores a state only into the same
configuration. Without `--mac`, each run gets a random address.

## Control socket

Send one JSON line per request. Each reply is a JSON line with `ok`, `state`
and an optional `error`.

| Request | Effect |
| --- | --- |
| `{"command":"status"}` | Report the state and MAC address |
| `{"command":"pause"}` / `{"command":"resume"}` | Pause or resume the VM |
| `{"command":"save-state","path":"s.vzvmsave"}` | Pause the VM and save it. The VM stays paused on success and resumes when saving fails |
| `{"command":"request-stop"}` | Ask the guest to shut down |
| `{"command":"stop"}` | Stop the VM at once |

The runner does not read the display. Virtualization has no public way to
capture a VM without a window, and its private screenshot call puts a
headless macOS 27 VM into its error state. The guest helper captures the
screen with ScreenCaptureKit instead.
