<#
.SYNOPSIS
Runs setup.ps1 from the CLIVM seed disc. clivm template prepare types the
command that starts this script into an elevated PowerShell in the guest.

.DESCRIPTION
Finds the virtio-win disc by its volume label, runs setup.ps1 with it and
extends C:, and logs everything to C:\Clivm\prepare.log. When setup.ps1
finishes, the guest shuts down, which tells the host to save the template.
On failure the window stays open, so the host's screenshot shows the error.
#>
$ErrorActionPreference = 'Stop'
$log = 'C:\Clivm\prepare.log'
New-Item -ItemType Directory -Force -Path (Split-Path $log) | Out-Null
Start-Transcript -Path $log -Force | Out-Null
try {
    $params = @{ ExtendSystemDrive = $true }
    $drivers = Get-Volume | Where-Object { $_.FileSystemLabel -like 'virtio-win*' } | Select-Object -First 1
    if ($drivers) { $params.Drivers = "$($drivers.DriveLetter):\" }
    & (Join-Path $PSScriptRoot 'setup.ps1') @params
    Stop-Transcript | Out-Null
    Stop-Computer -Force
} catch {
    Write-Host ''
    Write-Host "CLIVM prepare failed: $_" -ForegroundColor Red
    Write-Host "Log: $log" -ForegroundColor Red
    Stop-Transcript | Out-Null
    Start-Sleep -Seconds 86400
}
