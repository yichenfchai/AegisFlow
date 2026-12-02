<#
.SYNOPSIS
  Install the AegisFlow host agent as a Windows service.

.DESCRIPTION
  Must be run from an elevated PowerShell. The agent enrolls once with a
  one-time token, stores the per-host token in a SYSTEM/Administrators-only
  config file, registers the AegisFlowAgent service and starts it. The service
  runs as LocalSystem because Windows service control and process termination
  require it; the agent only accepts the typed allowlist and opens no inbound
  port.

.EXAMPLE
  .\install-windows.ps1 -Server https://aegis.example.com -EnrollToken <token> -Name web-01
#>
[CmdletBinding()]
param(
  [Parameter(Mandatory = $true)][string]$Server,
  [Parameter(Mandatory = $false)][string]$EnrollToken,
  [string]$Name = $env:COMPUTERNAME,
  [string]$BinaryPath = (Join-Path $PSScriptRoot 'agent.exe'),
  [string]$InstallDir = (Join-Path $env:ProgramFiles 'AegisFlow\agent')
)

$ErrorActionPreference = 'Stop'
$serviceName = 'AegisFlowAgent'
$identity = [Security.Principal.WindowsIdentity]::GetCurrent()
$principal = New-Object Security.Principal.WindowsPrincipal($identity)
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
  throw 'run this script from an elevated PowerShell'
}
if (-not (Test-Path -LiteralPath $BinaryPath)) {
  throw "agent binary not found: $BinaryPath"
}

New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
$agentPath = Join-Path $InstallDir 'agent.exe'
$configPath = Join-Path $InstallDir 'agent.json'
Copy-Item -LiteralPath $BinaryPath -Destination $agentPath -Force

if (-not (Test-Path -LiteralPath $configPath)) {
  if ([string]::IsNullOrWhiteSpace($EnrollToken)) {
    throw "first install requires -EnrollToken (existing config not found: $configPath)"
  }
  & $agentPath -server $Server -enroll-token $EnrollToken -name $Name -config $configPath -once
  if ($LASTEXITCODE -ne 0) { throw "agent enrollment failed with exit code $LASTEXITCODE" }
} else {
  Write-Host "existing $configPath found; skipping enrollment"
}

# Only SYSTEM and Administrators may read the per-host agent token.
icacls $configPath /inheritance:r /grant:r 'SYSTEM:(R)' 'Administrators:(F)' | Out-Null

$existing = Get-Service -Name $serviceName -ErrorAction SilentlyContinue
if ($existing) {
  Stop-Service -Name $serviceName -Force -ErrorAction SilentlyContinue
  sc.exe delete $serviceName | Out-Null
  Start-Sleep -Seconds 2
}

$binPath = '"{0}" -config "{1}"' -f $agentPath, $configPath
$created = sc.exe create $serviceName binPath= $binPath start= auto DisplayName= 'AegisFlow Host Agent'
if ($LASTEXITCODE -ne 0) { throw "sc.exe create failed: $created" }
sc.exe description $serviceName 'AegisFlow outbound host agent: heartbeat, metrics and allowlisted host actions.' | Out-Null
sc.exe failure $serviceName reset= 86400 actions= restart/5000/restart/10000/restart/30000 | Out-Null
Start-Service -Name $serviceName
Get-Service -Name $serviceName | Format-Table Name, Status, StartType
