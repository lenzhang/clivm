# Windows 11 ARM64 guest helper

## Image preparation

Publish from this directory with the .NET 8 SDK. The one C# source uses the
Windows Desktop framework and the ServiceController package in the project.
The SDK cross-compiles on macOS and Linux, so no Windows machine is needed.
On those hosts `EnableWindowsTargeting` must be true, as the project sets it.
`build.sh` runs this command, installing the SDK under `~/.cache/clivm/dotnet`
if `dotnet` is missing, and writes the helper and `setup.ps1` to
`.build/publish`.

```sh
dotnet publish ClivmWinHelper.csproj -c Release -r win-arm64 --self-contained true -p:PublishSingleFile=true -p:IncludeNativeLibrariesForSelfExtract=true -p:EnableWindowsTargeting=true
```

Place the published executable in an administrator-owned directory such as
`C:\Clivm`, together with a read-only `guest.json` containing the installed
application and allowed directories. The host recipe maps aliases to these
same directories. Both sides reject paths outside the configured roots.

```json
{
  "app_id": "demo",
  "executable": "C:\\Apps\\Demo\\Demo.exe",
  "roots": ["%LOCALAPPDATA%/Demo", "%APPDATA%/Demo"]
}
```

`clivm template prepare --target windows` installs both files and runs
`setup.ps1` in a copy of a template without anyone at the console. To do it
by hand, copy both files and `setup.ps1` into the guest and run the script
from an elevated PowerShell. `-Drivers` takes the root of the mounted
virtio-win ISO.

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File D:\setup.ps1 -Drivers E:\ -ExtendSystemDrive
```

The script installs the service, firewall rules and boot entry and checks the
reply to `version`. [The QEMU provider README](../../internal/providers/qemu/README.md#prepare-a-windows-template)
shows how to boot a template for this step. To install by hand, run these
commands. The program rule matters: a port rule alone does not stop Windows
from asking whether to allow the app on public and private networks, and an
unattended guest waits on that prompt.

```powershell
sc.exe create ClivmWinHelper binPath= "C:\Clivm\ClivmWinHelper.exe" start= auto obj= LocalSystem
sc.exe start ClivmWinHelper
# Windows allows 45 seconds at boot and never retries, too little on a busy host.
reg.exe add HKLM\SYSTEM\CurrentControlSet\Control /v ServicesPipeTimeout /t REG_DWORD /d 900000 /f
# Lets the 1 ms clock that the service asks for pace the desktop. Needs a restart.
reg.exe add "HKLM\SYSTEM\CurrentControlSet\Control\Session Manager\kernel" /v GlobalTimerResolutionRequests /t REG_DWORD /d 1 /f
New-NetFirewallRule -DisplayName ClivmWinHelper -Direction Inbound -Action Allow -Program C:\Clivm\ClivmWinHelper.exe -Protocol TCP -LocalPort 7733 -RemoteAddress 10.0.2.2
```

LocalSystem sets the image-specific WER LocalDumps registry values, monitors
the active console session and uses `WTSQueryUserToken`, `CreateEnvironmentBlock`
and `CreateProcessAsUser` to start the same executable with `--interactive` on
`winsta0\default`. Only the interactive user process accepts RPCs. Configure
a signed-in console user, ARM64 virtio storage and networking drivers, and a
display driver supporting DXGI Desktop Duplication on output 0. Without a
logged-in user the channel is unavailable.

Use an isolated QEMU user network with hostfwd bound to 127.0.0.1. Permit
TCP 7733 in the guest only from the QEMU gateway 10.0.2.2. The protocol has
no authentication or encryption and assumes a trusted single-user host and
guest. Keep the control and VNC ports private. The Go client accepts a custom
DialFunc for a vsock relay terminating on guest loopback.

## JSON-RPC 2.0

Each connection carries one UTF-8 request and one reply, each terminated by
LF. IDs are positive integers. Requests are bounded to 1 MiB, replies to
32 MiB. Byte arrays are base64. A timeout during input leaves the outcome
unknown. Do not replay an action automatically.

```json
{"jsonrpc":"2.0","id":1,"method":"uia","params":{"app_id":"demo"}}
{"jsonrpc":"2.0","id":1,"result":{"focused_window":"912","nodes":[],"truncated":false}}
{"jsonrpc":"2.0","id":2,"method":"input","params":{"window":"912","action":{"kind":"tap","from":{"x":90,"y":40,"w":0,"h":0}}}}
{"jsonrpc":"2.0","id":2,"error":{"code":-32001,"message":"Secure desktop (UAC or Winlogon)"}}
```

| Method | Parameters | Result |
| --- | --- | --- |
| version | null | helper version, supported methods, app_id, executable, executable_exists, roots and the helper's session ID |
| uia | app_id | Foreground HWND as a decimal string and nested UIA nodes with role, name, test_id, parent_item, enabled, focused, interactive, bounds and children |
| input | window and action, or remote | true after SendInput. Coordinates are physical guest pixels. Action kinds include tap, type, swipe and key. Remote accepts pointer_down, pointer_move, pointer_up, wheel, tap, text and key |
| dxgi | null | PNG bytes from D3D11 staging readback |
| probe | null | unix_ms and graphics_ok from two nonactivating, guest-only markers in fixed magenta and cyan sampled through DXGI, each within 8 per channel. On failure graphics_detail gives the expected and captured color |
| clock | `{"unix_ms": HOST_MS}` | offset_ms that the LocalSystem service added to the guest clock to match the host time. Windows reads the hardware clock in whole seconds at boot and runs up to a second behind. A guest that continues from saved memory is behind by the age of the snapshot, so up to ten years forward are accepted, but more than 5000 ms back are refused. Helpers before this rule refused more than 5000 ms in either direction; the provider then boots the guest instead of continuing it. The QEMU provider sends it during the restore barrier when the probe finds more than 100 ms of skew |
| root | path | Expanded interactive-user directory |
| read | path and relative | File bytes up to 16 MiB |
| launch | app_id | pid |
| stop | app_id | true after requesting process termination |
| process | app_id | app_id and members matching the configured executable |
| wer | app_id and since | Ordered dump metadata with path, timestamp and cursor in UTC .NET ticks |

The host assigns epoch, subtree revision and short handles after retrieving
the UIA tree. The guest rechecks the foreground window and input desktop.
Error -32001 blocks input and maps inaccessible desktop inspection to
`BLOCKING_INACCESSIBLE`. `uia` also returns it when there is no foreground
window to inspect. Other operation errors use -32000. UIA is bounded to
2,000 nodes and depth 36. WER evidence paths refer to the guest. The helper
does not accept arbitrary executable names, installers, shell commands or SQL.
