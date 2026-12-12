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
