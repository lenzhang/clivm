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
lease.

Checkpoint requires a running guest that honors ACPI powerdown or a stopped
clone. It waits for both processes to exit, flattens the disk and publishes
the bundle with a SHA-256 manifest in a new directory. Restart the source
explicitly. To restore, pass that directory as InstanceSpec.CheckpointPath.
Keep backing directories immutable for the lifetime of dependent overlays.
The checkpoint is disk-based and excludes RAM. QMP SaveVM and LoadVM are
separate, image-dependent monitor operations.

## Display, disk bus and extra arguments

clivmd reads these variables at startup. Restart clivmd after changing them.

| Variable | Default | Effect |
| --- | --- | --- |
| `CLIVM_QEMU_DISPLAY` | `ramfb` | QEMU display device. Windows drives ramfb with the Basic Display Adapter at a fixed 1024x768. `virtio-gpu-pci` needs the virtio-win viogpudo driver in the guest |
| `CLIVM_QEMU_RESOLUTION` | unset | `WIDTHxHEIGHT` for virtio-gpu, for example `1920x1080`. Selects `virtio-gpu-pci` when `CLIVM_QEMU_DISPLAY` is unset |
| `CLIVM_QEMU_DISK_BUS` | `virtio` | `virtio` needs the viostor driver in the guest, otherwise Windows stops at INACCESSIBLE_BOOT_DEVICE. `nvme` uses the driver built into Windows |
| `CLIVM_QEMU_EXTRA_ARGS` | unset | Extra QEMU arguments, split like a shell without expansion. Options that open a window or replace the managed VNC and QMP endpoints are rejected |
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

1. Build the helper on the host. `native/win-helper/build.sh` cross-compiles
   it for win-arm64 and copies `setup.ps1` next to it. It uses an existing
   `dotnet`, or installs the .NET 8 SDK under `~/.cache/clivm/dotnet`.
   Add a `guest.json` beside the executable as described in
   [PROTOCOL.md](../../../native/win-helper/PROTOCOL.md).
2. If the disk is small, grow it while the guest is off:
   `qemu-img resize disk.qcow2 64G`.
3. Boot the template disk itself, writable, with NVMe so that it starts
   without viostor. Attach the [virtio-win](https://github.com/virtio-win/virtio-win-pkg-scripts)
   ISO and a FAT image or ISO with the helper files, plus a small virtio-blk
   scratch disk so that Windows binds viostor to a device. Use a copy of
   the template if you want to keep the original.

   ```sh
   # From the repository root, after step 1.
   hdiutil makehybrid -iso -joliet -o /tmp/clivm-helper.iso native/win-helper/.build/publish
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
   first, or drop the three TPM lines. `usb-storage` needs the `qemu-xhci`
   controller before it. Connect a VNC viewer to `127.0.0.1:5901`.
4. In an elevated PowerShell in the guest, run the script from the helper
   disk, with the virtio-win drive letter:

   ```powershell
   powershell -NoProfile -ExecutionPolicy Bypass -File D:\setup.ps1 -Drivers E:\ -ExtendSystemDrive
   ```

   It installs viostor, NetKVM and viogpudo, registers ClivmWinHelper as a
   service in `C:\Clivm`, adds a program firewall rule so that Windows does
   not prompt for network access, writes the Windows Boot Manager entry to
   NVRAM, turns off sleep and the lock screen, extends C: and checks that
   the helper answers. It lists anything it could not do at the end.
5. Shut the guest down. Run `clivm doctor --target windows`, then
   `clivm up --target windows`. Set `CLIVM_QEMU_DISK_BUS=nvme` if viostor
   is still missing, and `CLIVM_QEMU_DISPLAY=virtio-gpu-pci` with a
   `CLIVM_QEMU_RESOLUTION` once viogpudo is installed.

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
