# SDNator installer for Windows.
#   irm https://raw.githubusercontent.com/gpsn0w/SDNator/main/install.ps1 | iex
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12

$repo = 'gpsn0w/SDNator'
$version = if ($env:SDNATOR_VERSION) { $env:SDNATOR_VERSION } else { 'latest' }
$arch = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64' -or $env:PROCESSOR_ARCHITEW6432 -eq 'ARM64') { 'arm64' } else { 'amd64' }
$asset = "sdnator-windows-$arch.exe"
$url = if ($version -eq 'latest') { "https://github.com/$repo/releases/latest/download/$asset" }
       else { "https://github.com/$repo/releases/download/$version/$asset" }

$dir = Join-Path $env:LOCALAPPDATA 'SDNator'
$exe = Join-Path $dir 'sdnator.exe'
New-Item -ItemType Directory -Force -Path $dir | Out-Null

Write-Host "==> Downloading $asset" -ForegroundColor Cyan
Invoke-WebRequest -UseBasicParsing -Uri $url -OutFile $exe
Unblock-File $exe -ErrorAction SilentlyContinue

# Add to the user's PATH (no admin needed).
$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
if (-not (($userPath -split ';') -contains $dir)) {
    [Environment]::SetEnvironmentVariable('Path', ($userPath.TrimEnd(';') + ";$dir").TrimStart(';'), 'User')
}
if (-not (($env:Path -split ';') -contains $dir)) { $env:Path += ";$dir" }

$ver = & $exe version
Write-Host ""
Write-Host "OK  SDNator $ver installed to $exe" -ForegroundColor Green
Write-Host ""

$isAdmin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole(
    [Security.Principal.WindowsBuiltInRole]::Administrator)
if ($isAdmin) {
    Write-Host "Insert the broken card and run:  sdnator" -ForegroundColor White
} else {
    Write-Host "SDNator needs administrator rights to read the card directly."
    $a = Read-Host "Start it now as administrator? [Y/n]"
    if ($a -eq '' -or $a -match '^[Yy]') {
        Start-Process powershell -Verb RunAs -ArgumentList '-NoExit', '-Command', "& '$exe'"
    } else {
        Write-Host "Later: open Terminal as Administrator and run  sdnator"
    }
}
