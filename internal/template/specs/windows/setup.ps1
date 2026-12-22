<#
.SYNOPSIS
Prepares a Windows 11 ARM64 guest for CLIVM. Run once in an elevated
PowerShell inside the template guest, then shut the guest down.

.DESCRIPTION
- Optionally installs the virtio-win viostor, NetKVM and viogpudo drivers.
- Installs ClivmWinHelper as a LocalSystem service in C:\Clivm.
- Adds a program firewall rule so Windows never shows the network access
  prompt, and limits TCP 7733 to the QEMU user-network gateway.
- Writes the Windows Boot Manager entry to the UEFI variable store.
- Turns off sleep, the monitor timeout and the lock screen.
- Keeps the desktop at 60 pictures per second on a virtual display.
- Optionally extends C: after the disk image was resized on the host.
- Calls the helper's version method to check that it answers.

.EXAMPLE
powershell -NoProfile -ExecutionPolicy Bypass -File D:\setup.ps1 -Drivers E:\ -ExtendSystemDrive
#>
[CmdletBinding()]
param(
    # Folder with ClivmWinHelper.exe and guest.json. Defaults to this script's folder.
    [string]$Source = $PSScriptRoot,
    # Root of the mounted virtio-win ISO, for example E:\.
    [string]$Drivers,
    # Grow C: into unallocated space after qemu-img resize on the host.
    [switch]$ExtendSystemDrive,
    [string]$Target = 'C:\Clivm',
    [int]$Port = 7733
)
$ErrorActionPreference = 'Stop'
$name = 'ClivmWinHelper'
$warnings = New-Object System.Collections.Generic.List[string]
function Step([string]$text) { Write-Host "==> $text" -ForegroundColor Cyan }
function Warn([string]$text) { $warnings.Add($text); Write-Warning $text }
function Run([string]$exe, [string[]]$arguments) {
    & $exe @arguments | Out-Host
    if ($LASTEXITCODE -ne 0) { throw "$exe $($arguments -join ' ') exited with $LASTEXITCODE" }
}
# Runs a command line that may fail, such as deleting a task that does not
# exist, and returns its exit code. cmd.exe discards the output: Windows
# PowerShell 5.1 turns a native command's redirected stderr into an error,
# which stops this script.
function Try-Run([string]$commandLine) {
    & cmd.exe /d /c "$commandLine >nul 2>&1"
    return $LASTEXITCODE
}

if ($Target -match '\s') { throw 'Use a -Target folder without spaces.' }
$principal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    throw 'Run this script from an elevated PowerShell (Run as administrator).'
}

if ($Drivers) {
    Step "Installing virtio-win drivers from $Drivers"
    foreach ($driver in 'viostor', 'NetKVM', 'viogpudo') {
        $inf = $null
        foreach ($os in 'w11', 'w10') {
            $inf = Get-ChildItem -Path (Join-Path $Drivers "$driver\$os\ARM64") -Filter *.inf -ErrorAction SilentlyContinue | Select-Object -First 1
            if ($inf) { break }
        }
        if (-not $inf) { Warn "No ARM64 $driver driver under $Drivers"; continue }
        # pnputil returns 3010 when a reboot is required and 259 when the
        # driver is already installed on every matching device.
        & pnputil.exe /add-driver $inf.FullName /install | Out-Host
        if ($LASTEXITCODE -notin 0, 259, 3010) { Warn "pnputil exited with $LASTEXITCODE for $($inf.FullName)" }
    }
    # Windows creates the viostor service only once a virtio-blk device is
    # present. Without it, switching the boot disk to virtio-blk ends in
    # INACCESSIBLE_BOOT_DEVICE.
    $viostor = 'HKLM:\SYSTEM\CurrentControlSet\Services\viostor'
    if (Test-Path $viostor) {
        Set-ItemProperty -Path $viostor -Name Start -Value 0
    } else {
        Warn 'viostor is staged but not bound to a device. Keep CLIVM_QEMU_DISK_BUS=nvme, or boot once with an extra virtio-blk disk attached and run this script again.'
    }
}

Step "Installing $name in $Target"
$exe = Join-Path $Target "$name.exe"
$config = Join-Path $Target 'guest.json'
foreach ($file in "$name.exe", 'guest.json') {
    $from = Join-Path $Source $file
    $to = Join-Path $Target $file
    if (-not (Test-Path $from) -and -not (Test-Path $to)) {
        if ($file -eq 'guest.json') {
            throw "Missing $from. Example: {`"app_id`":`"demo`",`"executable`":`"C:\\Apps\\Demo\\Demo.exe`",`"roots`":[`"%LOCALAPPDATA%/Demo`"]}"
        }
        throw "Missing $from. Build it on the host with native/win-helper/build.sh"
    }
}
if ((Try-Run "sc.exe query $name") -eq 0) {
    Try-Run "sc.exe stop $name" | Out-Null
    Start-Sleep -Seconds 2
    Run sc.exe @('delete', $name)
    Start-Sleep -Seconds 1
}
# The unattended template starts the helper from a logon task. Two copies
# would compete for the port.
Try-Run "schtasks.exe /Delete /TN $name /F" | Out-Null
Get-Process -Name $name -ErrorAction SilentlyContinue | Stop-Process -Force
New-Item -ItemType Directory -Force -Path $Target | Out-Null
foreach ($file in "$name.exe", 'guest.json') {
    $from = Join-Path $Source $file
    $to = Join-Path $Target $file
    if ((Test-Path $from) -and ((Resolve-Path $from).Path -ne $to)) { Copy-Item -Force $from $to }
}
$settings = Get-Content -Raw $config | ConvertFrom-Json
if (-not $settings.app_id -or -not $settings.executable -or $null -eq $settings.roots) {
    throw "$config needs app_id, executable and roots"
}
if (-not (Test-Path $settings.executable)) { Warn "guest.json names $($settings.executable), which is not installed yet" }
Run icacls.exe @($Target, '/inheritance:r', '/grant:r', '*S-1-5-18:(OI)(CI)F', '*S-1-5-32-544:(OI)(CI)F', '*S-1-5-32-545:(OI)(CI)RX')

Step 'Allowing the helper through the firewall'
# Add the rule before the helper first listens. Windows asks whether to allow
# a program that listens without a rule naming it. Cancelling that prompt
# adds block rules, which override any allow rule, so remove every rule for
# the program, including those, before adding ours.
Get-NetFirewallApplicationFilter -Program $exe -ErrorAction SilentlyContinue | Get-NetFirewallRule | Remove-NetFirewallRule
Get-NetFirewallRule -DisplayName "$name*" -ErrorAction SilentlyContinue | Remove-NetFirewallRule
# The helper itself also drops peers other than loopback and 10.0.2.2.
New-NetFirewallRule -DisplayName $name -Direction Inbound -Action Allow -Profile Any -Program $exe `
    -Protocol TCP -LocalPort $Port -RemoteAddress 10.0.2.2 | Out-Null

Run sc.exe @('create', $name, 'binPath=', $exe, 'start=', 'auto', 'obj=', 'LocalSystem')
Run sc.exe @('failure', $name, 'reset=', '86400', 'actions=', 'restart/2000/restart/2000/restart/10000')
Run sc.exe @('start', $name)
# At boot Windows gives a service 45 seconds to connect and never tries again.
# On a busy host the helper takes longer and the guest stays unreachable.
Set-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Control' -Name ServicesPipeTimeout -Value 900000 -Type DWord

Step 'Keeping the desktop at 60 pictures per second'
# viogpudo has no vertical blank, so Windows makes one with a timer. Once any
# program asks for a finer clock, as every Chromium app does, Windows 11 lets
# that timer miss 3 of 10 ticks and the whole desktop drops to 45 pictures per
# second. This makes such a request count for all timers, as in Windows 10, and
# the helper's service holds one all the time.
Set-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\kernel' -Name GlobalTimerResolutionRequests -Value 1 -Type DWord
# Every clone starts from this disk, so work that Windows leaves for an idle
# moment would run again after each start.
Get-ScheduledTask -TaskPath '\Microsoft\Windows\.NET Framework\' -ErrorAction SilentlyContinue | Disable-ScheduledTask -ErrorAction SilentlyContinue | Out-Null

Step 'Writing the Windows Boot Manager entry to UEFI NVRAM'
& bcdedit.exe /set '{fwbootmgr}' displayorder '{bootmgr}' /addfirst | Out-Host
if ($LASTEXITCODE -ne 0) { Warn 'bcdedit could not update the firmware boot order' }

Step 'Reading the hardware clock as UTC'
# Windows reads the hardware clock as local time, but QEMU sets it to UTC.
# Without this the guest clock is off by the time zone offset at every boot
# and CLIVM rejects the session for clock skew.
Set-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Control\TimeZoneInformation' -Name RealTimeIsUniversal -Value 1 -Type DWord

Step 'Keeping the console session awake and unlocked'
& powercfg.exe /change standby-timeout-ac 0
& powercfg.exe /change monitor-timeout-ac 0
& powercfg.exe /hibernate off
New-Item -Force -Path 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\Personalization' | Out-Null
Set-ItemProperty -Path 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\Personalization' -Name NoLockScreen -Value 1 -Type DWord
$winlogon = Get-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon'
if ($winlogon.AutoAdminLogon -ne '1') {
    Warn 'Automatic sign-in is off. The helper only answers while a console user is signed in.'
}

if ($ExtendSystemDrive) {
    Step 'Extending C:'
    Update-HostStorageCache
    $max = (Get-PartitionSupportedSize -DriveLetter C).SizeMax
    $size = (Get-Partition -DriveLetter C).Size
    if ($max -gt $size + 64MB) {
        Resize-Partition -DriveLetter C -Size $max
    } else {
        Warn 'C: cannot grow. Resize the disk on the host first, or move the recovery partition that follows C:.'
    }
}
$free = (Get-PSDrive C).Free
if ($free -lt 5GB) { Warn ("C: has {0:N1} GiB free" -f ($free / 1GB)) }

Step 'Checking that the helper answers'
$reply = $null
for ($i = 0; $i -lt 15 -and -not $reply; $i++) {
    Start-Sleep -Seconds 2
    try {
        $client = New-Object Net.Sockets.TcpClient('127.0.0.1', $Port)
        $client.ReceiveTimeout = 5000
        $stream = $client.GetStream()
        $request = [Text.Encoding]::UTF8.GetBytes("{`"jsonrpc`":`"2.0`",`"id`":1,`"method`":`"version`",`"params`":null}`n")
        $stream.Write($request, 0, $request.Length)
        $reply = (New-Object IO.StreamReader($stream)).ReadLine()
        $client.Close()
    } catch { $reply = $null }
}
if ($reply) {
    Write-Host $reply
} else {
    Warn "Nothing answered on 127.0.0.1:$Port. Sign in at the console, then check: sc.exe query $name"
}

if ($warnings.Count -gt 0) {
    Write-Host ''
    Write-Host 'Finished with warnings:' -ForegroundColor Yellow
    $warnings | ForEach-Object { Write-Host "  - $_" -ForegroundColor Yellow }
} else {
    Write-Host 'Finished. Shut down the guest before using it as a CLIVM template.' -ForegroundColor Green
}
