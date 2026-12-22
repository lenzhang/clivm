# Windows ARM64 on Apple Silicon

Use an immutable, powered-off template directory with these entries.

| Path | Contents |
| --- | --- |
| disk.qcow2 | Windows 11 ARM64 disk with virtio drivers and the signed-in [guest helper](../../../native/win-helper/PROTOCOL.md) |
| uefi_nvram.fd | Writable raw variable store for the selected AArch64 firmware |
| swtpm_state/ | Matching persistent TPM 2.0 state |

Pass the read-only firmware code file in `Config.Firmware` and a short local
work directory in `InstanceSpec.WorkDir`. The host needs qemu-system-aarch64,
qemu-img and swtpm. Set `Config.Probe = windows.ProbeGuest` for TCP hostfwd.
VNC and helper ports are loopback TCP port numbers. The provider converts
the VNC port to a display number. Zero selects a free port.

Create allocates a private qcow2 overlay and copies both platform stores.
Start waits for QMP negotiation. Construct the adapter using
`windows.NewWindowsAdapter(&windows.Client{Address: h.ControlEndpoint}, recipe)`.
VerifyRestoreBarrier resets the NIC and waits for the guest helper to check
time and display health. Verify application readiness before handing out a
lease. Set Config.Reach as well as Config.Probe: QEMU's user network repeats a
connection that the guest missed only after 6 seconds, so the barrier asks
again every 250 ms until the guest answers.

clivmd takes screenshots and recordings from QEMU's display, which needs no
guest helper and also shows the UAC prompt and the lock screen. Reset
supports only the whole machine. clivmd handles `reset process` by stopping
and launching the app through the helper, and refuses `reset app-data` with
501 while the session keeps running.

Checkpoint requires a running guest that honors ACPI powerdown or a stopped
clone. It waits for both processes to exit, flattens the disk and publishes
the bundle with a SHA-256 manifest in a new directory. Restart the source
explicitly. To restore, pass that directory as InstanceSpec.CheckpointPath.
Keep backing directories immutable for the lifetime of dependent overlays.
The checkpoint is disk-based and excludes RAM. QMP SaveVM and LoadVM are
separate, image-dependent monitor operations.

SaveSnapshot pauses the guest for a few seconds and also saves its memory and
device state in the snapshot's `memory` directory, unless
SnapshotSaveOptions.DiskOnly is set or the disk is short of space. Create with
that CheckpointPath and Start then continue the guest. The state only fits the
same QEMU version, arguments, firmware and host, which its key records. If the
key differs, the state does not load, or the guest does not pass the barrier,
the guest boots from the snapshot's disk. BarrierReport.Continued tells which
of the two happened. Guests that continue from one snapshot begin with the same
random state, as with any memory snapshot, so do not derive long-lived keys in
several of them.

## Display, disk bus and extra arguments

clivmd reads these variables at startup. Restart clivmd after changing them.

| Variable | Default | Effect |
| --- | --- | --- |
| `CLIVM_QEMU_DISPLAY` | `virtio-gpu-pci` for a template from `clivm template prepare`, else `ramfb` | QEMU display device. `virtio-gpu-pci` needs the virtio-win viogpudo driver in the guest and starts at 1280x800. Windows drives ramfb with the Basic Display Adapter at a fixed 1024x768, and QEMU reads ramfb at most 33 times per second |
| `CLIVM_QEMU_RESOLUTION` | unset | `WIDTHxHEIGHT` for virtio-gpu, for example `1920x1080`. Selects `virtio-gpu-pci` when `CLIVM_QEMU_DISPLAY` is unset |
| `CLIVM_QEMU_DISK_BUS` | `virtio` | `virtio` needs the viostor driver in the guest, otherwise Windows stops at INACCESSIBLE_BOOT_DEVICE. `nvme` uses the driver built into Windows |
| `CLIVM_QEMU_EXTRA_ARGS` | unset | Extra QEMU arguments, split like a shell without expansion. Options that open a window or replace the managed VNC and QMP endpoints are rejected |
| `CLIVM_QEMU_BOOT_TIMEOUT` | `3m` | How long to wait for the guest helper after a start, as a duration or in seconds. A busy host needs longer |
| `CLIVM_QEMU_DISABLE_TPM` | unset | `1` skips swtpm and the TPM device |

For example, to record at 1080p once viogpudo is installed in the template:

```sh
export CLIVM_QEMU_DISPLAY=virtio-gpu-pci CLIVM_QEMU_RESOLUTION=1920x1080
```

The OS disk always has `bootindex=0`. If the template's `uefi_nvram.fd` has
no Windows Boot Manager entry, the firmware boots the disk's removable-media
loader `\EFI\BOOT\BOOTAA64.EFI`, which Windows Setup installs, instead of
falling into the UEFI Shell. The TPM uses `tpm-tis-device` with `ppi=off`.
The Physical Presence Interface maps a sub-page RAM region that HVF rejects
with HV_BAD_ARGUMENT, so QEMU aborted at startup when PPI was on.

`clivm doctor --target windows` reports the display and disk bus in effect.
It also warns when the template's NVRAM lacks the boot entry or its disk is
smaller than 40 GiB. When the guest helper does not answer in time, the
session error names the step that failed, the QEMU state, a hint and the path
of a screendump saved under `diagnostics/` in the work directory. Startup
errors include the end of QEMU's and swtpm's standard error.

## Prepare a Windows template

An installed Windows image needs the guest helper, and usually the virtio
drivers, before `clivm up --target windows` can lease it. Without the helper
the session fails with "guest helper did not answer".

`clivm template prepare` does this without anyone at the console. It never
writes to the source template:

```sh
clivm template prepare --target windows --source win11-arm64 --name win11-clivm \
  --app-id com.example.app --executable 'C:\App\App.exe' --root '%APPDATA%/App' \
  --download
```

It boots a copy-on-write overlay of the source from NVMe, which needs no
extra driver, with the virtio-win ISO, a seed disc and a small virtio-blk
disk that Windows binds viostor to. It waits for the desktop, opens the Run
box with the virtual keyboard, switches a Pinyin-style input method to
English, starts PowerShell as administrator and accepts the UAC prompt. The
seed disc's `prepare.ps1` then runs `setup.ps1`, which installs the drivers
and the helper, and shuts the guest down. `prepare` writes the result as a
standalone template, then boots it as clivmd would and runs the restore
barrier. The report gives the disk size and the measured clock skew.

- The guest must sign in automatically to an administrator account, and
  its keyboard layout must type ASCII like a US layout.
- `--helper` names a built `ClivmWinHelper.exe`. Without it, `prepare`
  uses `provisioning/ClivmWinHelper.exe` from the source template, or builds
  it with `native/win-helper/build.sh` when run in a CLIVM checkout with
  `dotnet` on `PATH` or in `DOTNET`.
- `--virtio-win` names the driver ISO. `--download` fetches the stable
  release to `~/.clivm/cache/virtio-win.iso` once.
- `--disk-size` (default 64G) grows the disk if it is smaller, and
  `setup.ps1` extends C:. The size costs no host space until it is used.
- `--guest-json FILE` replaces `--app-id`, `--executable` and `--root`.
- To update the helper in a prepared template, prepare it again with a new
  `--name`.
- On failure, the error names the step and a screenshot under
  `.prepare-diagnostics` in the output directory. If `setup.ps1` stops, its
  PowerShell window stays open on that screen, and `C:\Clivm\prepare.log`
  in the overlay has the full log. `CLIVM_QEMU_CPUS`, `CLIVM_QEMU_MEM_MIB`
  and `CLIVM_QEMU_FIRMWARE` apply as for clivmd. The check boot also uses
  `CLIVM_QEMU_DISPLAY`, `CLIVM_QEMU_RESOLUTION` and `CLIVM_QEMU_DISK_BUS`.

Point clivmd at the result with `CLIVM_QEMU_TEMPLATE_DIR` or the
`windows_template_dir` host setting. `clivm-prepared.json` in the template
records that viogpudo is installed, so sessions get `virtio-gpu-pci`.
`CLIVM_QEMU_RESOLUTION` sets another size than 1280x800.

### 60 pictures per second

viogpudo has no vertical blank, so Windows paces the desktop with a timer. It
keeps 60 pictures per second only while the system clock runs at 1 ms. Two
parts of the template see to that:

- `setup.ps1` sets `GlobalTimerResolutionRequests` to 1 under
  `HKLM\SYSTEM\CurrentControlSet\Control\Session Manager\kernel`. Without it, a
  request counts only for the program that made it.
- The helper's service requests 1 ms for as long as it runs. An idle guest
  then takes a few percent more of one host core.

A template prepared by an older CLIVM lacks both and moves windows at 20 to 45
pictures per second. Prepare it again to get them.

### By hand

1. Build the helper with `native/win-helper/build.sh OUT_DIR`, which also
   copies `setup.ps1`, and add a `guest.json` as described in
   [PROTOCOL.md](../../../native/win-helper/PROTOCOL.md).
2. Grow a small disk while the guest is off: `qemu-img resize disk.qcow2 64G`.
3. Boot the template disk from NVMe, writable, with the virtio-win ISO, a
   disc with the helper files and a small virtio-blk scratch disk:

   ```sh
   hdiutil makehybrid -iso -joliet -o /tmp/clivm-helper.iso OUT_DIR
   qemu-img create -f raw /tmp/viostor-probe.img 64M
   cd ~/.clivm/templates/win11-arm64
   qemu-system-aarch64 -machine virt,gic-version=3 -accel hvf -cpu host -smp 4 -m 8192 \
     -display none -vnc 127.0.0.1:1 -device ramfb \
     -drive if=pflash,unit=0,format=raw,readonly=on,file=/opt/homebrew/share/qemu/edk2-aarch64-code.fd \
     -drive if=pflash,unit=1,format=raw,file=uefi_nvram.fd \
     -drive if=none,id=os,format=qcow2,file=disk.qcow2 -device nvme,drive=os,serial=clivm-os,bootindex=0 \
     -drive if=none,id=probe,format=raw,file=/tmp/viostor-probe.img -device virtio-blk-pci,drive=probe \
     -device qemu-xhci -device usb-kbd -device usb-tablet \
     -drive if=none,id=virtio,media=cdrom,readonly=on,file=/path/to/virtio-win.iso -device usb-storage,drive=virtio \
     -drive if=none,id=helper,media=cdrom,readonly=on,file=/tmp/clivm-helper.iso -device usb-storage,drive=helper \
     -chardev socket,id=chrtpm,path=/tmp/clivm-tpm.sock -tpmdev emulator,id=tpm0,chardev=chrtpm \
     -device tpm-tis-device,tpmdev=tpm0,ppi=off \
     -netdev user,id=net0 -device virtio-net-pci,netdev=net0
   ```

   Start `swtpm socket --tpm2 --tpmstate dir=swtpm_state --ctrl type=unixio,path=/tmp/clivm-tpm.sock --terminate`
   first, or drop the three TPM lines. Connect a VNC viewer to `127.0.0.1:5901`.
4. In an elevated PowerShell in the guest, run the script from the helper
   disc, with the virtio-win drive letter:

   ```powershell
   powershell -NoProfile -ExecutionPolicy Bypass -File D:\setup.ps1 -Drivers E:\ -ExtendSystemDrive
   ```

   It installs viostor, NetKVM and viogpudo, registers ClivmWinHelper as a
   service in `C:\Clivm`, adds a program firewall rule before the helper
   first listens, so that Windows does not prompt for network access, writes
   the Windows Boot Manager entry to NVRAM, makes Windows read the hardware
   clock as UTC, turns off sleep and the lock screen, extends C: and checks
   that the helper answers. It lists anything it could not do at the end.
5. Shut the guest down, then run `clivm doctor --target windows`.

## Storage tiers and headless verification

Keep the template mounted and immutable until every dependent VM has been
destroyed. Set `CLIVM_TEMPLATE_DIR` to the template directory. For separate
templates, `CLIVM_QEMU_TEMPLATE_DIR` and `CLIVM_UNIXNU_TEMPLATE_DIR` take
precedence for their respective providers. QEMU looks for `disk.qcow2`,
`disk.raw` or `disk.img` in that order and detects the format from the header.
Use a standalone base disk. QEMU disables file locking on the read-only base
and firmware, and keeps locking enabled on the writable local disk.

`clivmd --work-dir` overrides `CLIVM_EPHEMERAL_DIR`. The default is
`clivm-ephemeral` under the OS temporary directory. Destroy removes the
instance directory and any separate short-path monitor socket. UniXNU's
QEMU backends use qcow2 for boot and data across filesystems. Set
`CLIVM_UNIXNU_OVERLAY_MODE=qcow2` to force overlays on the same filesystem,
or `clone` to force the host clone driver, which can fall back to a full copy.
SystemOS stays shared and read-only.

For Windows, set `CLIVM_QEMU_FIRMWARE` or the legacy `CLIVM_WIN_FIRMWARE`.
To register a separate `qemu-hvf-linux` provider for target `linux`, supply
a kernel and template. For example, with a local ARM64 kernel and initrd,

```sh
export CLIVM_QEMU_TEMPLATE_DIR="$HOME/vm-templates/linux"
export CLIVM_EPHEMERAL_DIR="$HOME/.cache/clivm"
export CLIVM_QEMU_KERNEL="$HOME/boot/Image"
export CLIVM_QEMU_INITRD="$HOME/boot/initrd"
export CLIVM_QEMU_APPEND="console=ttyAMA0"
export CLIVM_QEMU_DISABLE_TPM=1
export CLIVM_QEMU_CPUS=2
export CLIVM_QEMU_MEM_MIB=1024
clivmd
```

With direct boot, the kernel replaces pflash and NVRAM. The initrd and
command line are optional. Disabling TPM skips both swtpm and its state.
The v1 checkpoint format requires both NVRAM and TPM. When both providers
are registered, Windows uses `CLIVM_TEMPLATE_DIR` and prefers
`CLIVM_WIN_FIRMWARE`.

The Linux verification guest needs virtio graphics and a helper listening on
guest TCP port 7733 for a daemon lease. It must implement the newline-delimited
JSON-RPC `probe` method, returning `unix_ms` and `graphics_ok` after checking a
changing display canary. The daemon checks clock skew and network reset and
captures a QMP frame before leasing. Provider-level `Start` and `CaptureFrame`
work without that helper. For a headless HVF smoke test on Apple Silicon,
run `CLIVM_TEST_HVF=1 go test -count=1 ./internal/providers/qemu ./internal/providers/unixnu`
from the repository root. These tests use minimal ARM64 payloads.
