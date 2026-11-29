#Requires -Version 5.1
<#
.SYNOPSIS
Measures AegisFlow production-readiness numbers on a load-test database.

.DESCRIPTION
Runs the operational and query benchmarks from the GB-scale load-test batch
against one database and writes structured JSON plus a Markdown report:

  a. database/table/index sizes (pg_database_size, pg_total_relation_size of
     every table, top tables) and the PostgreSQL/OS/tool environment;
  b. full logical backup through scripts/ops/backup-postgres.ps1: wall time,
     dump size, SHA-256 and the archive verification result;
  c. restore of that dump into a scratch database through
     scripts/ops/restore-postgres.ps1, followed by verify-schema.ps1 (measured
     separately), then the scratch database is dropped unless
     -SkipRestoreCleanup is passed;
  d. ANALYZE wall time;
  e. representative read queries (project list count/page, build list
     count/page/per-project/get/status page/status counts, build log page, log
     tail page, log count per build, audit filtered count/page, global review
     and scan lists) - each repeated -QueryRepetitions times, with
     EXPLAIN (ANALYZE, BUFFERS) plans saved to explain/<query>.txt, and
     min/median/max recorded from the planner's Execution Time;
  f. tenant export of -TenantSlug through scripts/ops/export-tenant.ps1:
     wall time, directory size, manifest row counts (the directory is removed
     afterwards unless -SkipTenantExportCleanup is passed);
  g. optional API latency: starts the given server binary on an isolated port
     against the load database, logs in the bootstrap admin, and measures
     -ApiRequestCount requests per endpoint (minimum/median/p50/p95/max).

Every number in the JSON/Markdown output is measured on the target host; skipped
stages are recorded with an explicit reason. Query SQL mirrors the backend
queries (same columns, joins, tenant/visibility predicate as the admin actor) and
is documented per entry; the status-filtered build page has no current API and
measures the v9 builds_status_created_idx retention index for future use.

The script does not print passwords, secrets or cookies. Child scripts are
invoked with powershell.exe so their exit codes and captured logs are exact.

.PARAMETER Database
Target database to benchmark (required). Its business data is read only; only
ANALYZE writes statistics. The restore step needs CREATEDB.

.PARAMETER OutputDir
Parent directory for the run directory. Default D:\AegisFlow-tools\logs.

.PARAMETER RunLabel
Prefix of the run directory name. Default g4 (the batch that introduced the
script); the directory is <OutputDir>\<RunLabel>-<Database>-<timestamp>.

.PARAMETER SkipBackupRestore
Skip stages b and c (backup, restore, verify-schema).

.PARAMETER SkipTenantExport
Skip stage f.

.PARAMETER SkipQueryBench
Skip stage e.

.PARAMETER SkipServerBench
Skip stage g.

.PARAMETER SkipRestoreCleanup
Keep the restored scratch database after a successful verification. The default
drops it, so a benchmark never leaves a full database copy behind.

.PARAMETER SkipBackupCleanup
Keep the .dump and .sha256 files after the run. The default removes them once
their size/hash/duration have been recorded.

.PARAMETER SkipTenantExportCleanup
Keep the tenant export directory. The default removes it after its size and
manifest have been recorded.

.PARAMETER ServerExecutable
Server binary used for the optional API latency stage (for example the
aegisflow-server.exe built from backend/cmd/server). Empty means attempt the
AEGIS_BENCH_SERVER_EXE environment variable and otherwise skip stage g.

.PARAMETER ServerDatabaseUrl
PostgreSQL URL passed to the server. Empty builds
postgres://<user>@<host>:<port>/<database>?sslmode=disable.

.PARAMETER AdminUsername
Bootstrap admin username for the API login. Default loadadmin.

.PARAMETER AdminPassword
Bootstrap admin password for the API login. Empty means read
AEGIS_BENCH_ADMIN_PASSWORD from the environment; with neither stage g is skipped.

.EXAMPLE
$env:PGPASSWORD = Get-Content C:\secrets\pg.txt
powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/benchmark.ps1 `
  -Database aegis_load -Host 127.0.0.1 -Port 5433 -OutputDir D:\AegisFlow-tools\logs

.EXAMPLE
# Full run including the API latency stage against a compiled server binary:
powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/benchmark.ps1 `
  -Database aegis_load -RunLabel g4 `
  -ServerExecutable D:\AegisFlow-tools\run\aegisflow-g4-server.exe `
  -AdminUsername loadadmin -AdminPassword '<disposable load-test password>'
#>
[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)] [string] $Database,

    [Alias('Host')] [string] $DatabaseHost = '127.0.0.1',

    [ValidateRange(1, 65535)] [int] $Port = 5433,

    [string] $User = 'postgres',

    [string] $OutputDir = 'D:\AegisFlow-tools\logs',

    [ValidatePattern('^[A-Za-z0-9._-]{1,32}$')] [string] $RunLabel = 'g4',

    [string] $RestoreDatabase = 'aegis_bench_restore',

    [string] $TenantSlug = 'default',

    [ValidateRange(1, 20)] [int] $QueryRepetitions = 5,

    [switch] $SkipBackupRestore,

    [switch] $SkipTenantExport,

    [switch] $SkipQueryBench,

    [switch] $SkipServerBench,

    [switch] $SkipRestoreCleanup,

    [switch] $SkipBackupCleanup,

    [switch] $SkipTenantExportCleanup,

    [string] $ServerExecutable,

    [string] $ServerDatabaseUrl,

    [string] $RedisURL = 'redis://127.0.0.1:6379/9',

    [string] $AdminUsername = 'loadadmin',

    [string] $AdminPassword,

    [ValidateRange(1, 24)] [int] $ServerPort = 18090,

    [ValidateRange(1, 500)] [int] $ApiRequestCount = 20,

    [string] $PsqlPath,

    [string] $SslMode
)

$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'ops-common.ps1')

$script:Utf8NoBom = New-Object System.Text.UTF8Encoding($false)
$script:ReservedDatabaseNames = @('postgres', 'template0', 'template1', 'aegis_test', 'aegis_e2e', 'aegisflow')
$script:BackupDirectory = $null
$script:TenantExportDirectory = $null
$script:ServerProcess = $null
$script:Result = $null

function Add-BenchWarning {
    param([Parameter(Mandatory = $true)] [string] $Message)
    Write-OpsWarn $Message
    $script:Result.warnings.Add($Message) | Out-Null
}

function Write-BenchTextFile {
    param(
        [Parameter(Mandatory = $true)] [string] $Path,
        [Parameter(Mandatory = $true)] [AllowEmptyString()] [string] $Text
    )
    [System.IO.File]::WriteAllText($Path, $Text, $script:Utf8NoBom)
}

function ConvertTo-BenchSqlLiteral {
    param([Parameter(Mandatory = $true)] [string] $Value)
    return "'" + $Value.Replace("'", "''") + "'"
}

# psql helper bound to this database; returns its stdout lines.
function Get-BenchQueryLines {
    param([Parameter(Mandatory = $true)] [string] $Sql)
    return @(Invoke-OpsPsqlQuery -PsqlPath $script:Psql -Database $Database -DatabaseHost $DatabaseHost `
            -Port $Port -UserName $User -Sql $Sql)
}

function Format-BenchMs {
    param([double] $Milliseconds)
    if ($Milliseconds -lt 10) { return $Milliseconds.ToString('0.000') }
    if ($Milliseconds -lt 1000) { return $Milliseconds.ToString('0.00') }
    return $Milliseconds.ToString('0.0')
}

function Format-BenchSeconds {
    param([double] $Seconds)
    return $Seconds.ToString('0.00') + ' s'
}

function Format-BenchPercent {
    param([double] $Value)
    return $Value.ToString('0.0') + '%'
}

function Get-BenchPercentile {
    param(
        [Parameter(Mandatory = $true)] [double[]] $SortedValues,
        [Parameter(Mandatory = $true)] [double] $Percent
    )
    if ($SortedValues.Count -eq 0) { return 0.0 }
    $rank = [int][math]::Ceiling(($Percent / 100.0) * $SortedValues.Count)
    if ($rank -lt 1) { $rank = 1 }
    if ($rank -gt $SortedValues.Count) { $rank = $SortedValues.Count }
    return [double]$SortedValues[$rank - 1]
}

function Get-BenchStats {
    param([Parameter(Mandatory = $true)] [double[]] $Samples)
    $sorted = @($Samples | Sort-Object)
    $count = $sorted.Count
    $median = 0.0
    if ($count -gt 0) {
        if ($count % 2 -eq 1) { $median = [double]$sorted[[int](($count - 1) / 2)] }
        else { $median = ([double]$sorted[$count / 2 - 1] + [double]$sorted[$count / 2]) / 2.0 }
    }
    return [pscustomobject][ordered]@{
        Count   = $count
        MinMs   = if ($count -gt 0) { [double]$sorted[0] } else { 0.0 }
        MedianMs = $median
        P50Ms   = Get-BenchPercentile -SortedValues $sorted -Percent 50
        P95Ms   = Get-BenchPercentile -SortedValues $sorted -Percent 95
        MaxMs   = if ($count -gt 0) { [double]$sorted[$count - 1] } else { 0.0 }
        SamplesMs = $samples
    }
}

function ConvertTo-BenchArgumentString {
    param([Parameter(Mandatory = $true)] [string[]] $Arguments)
    $parts = foreach ($argument in $Arguments) {
        if ($argument -match '[\s"]') {
            '"' + ($argument -replace '"', '\"') + '"'
        }
        else { $argument }
    }
    return ($parts -join ' ')
}

# Runs one of the sibling ops scripts in a child powershell.exe so its `exit`
# statements, console stream and exit code are captured exactly. Returns the
# exit code, the measured wall time and the log path.
function Invoke-BenchChildScript {
    param(
        [Parameter(Mandatory = $true)] [string] $ScriptPath,
        [Parameter(Mandatory = $true)] [string[]] $Arguments,
        [Parameter(Mandatory = $true)] [string] $LogPath
    )
    $logDirectory = Split-Path -Parent $LogPath
    if ($logDirectory) { New-Item -ItemType Directory -Path $logDirectory -Force | Out-Null }
    $powerShellExe = Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'
    if (-not (Test-Path -LiteralPath $powerShellExe -PathType Leaf)) { $powerShellExe = 'powershell.exe' }
    $fullArguments = @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', $ScriptPath) + $Arguments
    $argumentString = ConvertTo-BenchArgumentString -Arguments $fullArguments
    $stopwatch = [System.Diagnostics.Stopwatch]::StartNew()
    $process = Start-Process -FilePath $powerShellExe -ArgumentList $argumentString -NoNewWindow -Wait -PassThru `
        -RedirectStandardOutput $LogPath -RedirectStandardError ($LogPath + '.stderr')
    $stopwatch.Stop()
    return [pscustomobject][ordered]@{
        ExitCode     = $process.ExitCode
        Seconds      = [math]::Round($stopwatch.Elapsed.TotalSeconds, 3)
        LogPath      = $LogPath
        ErrorLogPath = $LogPath + '.stderr'
    }
}

function Get-BenchLogTail {
    param([string] $Path, [int] $Count = 6)
    if (-not $Path -or -not (Test-Path -LiteralPath $Path -PathType Leaf)) { return '' }
    $lines = @(Get-Content -LiteralPath $Path -Tail $Count -ErrorAction SilentlyContinue)
    return ($lines -join ' | ')
}

function Get-BenchFileSha256 {
    param([string] $Path)
    if (-not (Test-Path -LiteralPath $Path -PathType Leaf)) { return $null }
    return (Get-FileHash -LiteralPath $Path -Algorithm SHA256).Hash.ToLowerInvariant()
}

function Get-BenchDirectorySize {
    param([Parameter(Mandatory = $true)] [string] $Path)
    if (-not (Test-Path -LiteralPath $Path -PathType Container)) { return [long]0 }
    $items = @(Get-ChildItem -LiteralPath $Path -Recurse -File -ErrorAction SilentlyContinue)
    $total = [long]0
    foreach ($item in $items) { $total += $item.Length }
    return $total
}

function Get-BenchEnvironmentInfo {
    $environment = [ordered]@{}
    $environment['measuredAtLocal'] = (Get-Date).ToString('yyyy-MM-dd HH:mm:ss zzz')
    $environment['measuredAtUtc'] = Get-OpsUtcTimestamp
    $environment['hostName'] = $env:COMPUTERNAME
    $environment['os'] = [System.Environment]::OSVersion.VersionString
    $environment['powershell'] = $PSVersionTable.PSVersion.ToString()
    $environment['logicalProcessors'] = [System.Environment]::ProcessorCount
    try {
        $cpu = Get-CimInstance -ClassName Win32_Processor -ErrorAction Stop | Select-Object -First 1
        $environment['processor'] = $cpu.Name
    }
    catch { $environment['processor'] = 'unknown' }
    try {
        $computer = Get-CimInstance -ClassName Win32_ComputerSystem -ErrorAction Stop
        $environment['memoryGiB'] = [math]::Round($computer.TotalPhysicalMemory / 1GB, 1)
    }
    catch { $environment['memoryGiB'] = $null }

    $versionLines = @(Get-BenchQueryLines -Sql 'SELECT version()')
    $environment['postgresVersion'] = if ($versionLines.Count -gt 0) { $versionLines[0] } else { 'unknown' }
    $settingsLines = @(Get-BenchQueryLines -Sql @'
SELECT name || '=' || setting FROM pg_settings
WHERE name IN ('shared_buffers','work_mem','maintenance_work_mem','effective_cache_size',
               'max_wal_size','checkpoint_timeout','wal_compression','wal_level','autovacuum',
               'autovacuum_naptime','default_statistics_target','max_connections','data_directory')
ORDER BY name
'@)
    $settings = [ordered]@{}
    foreach ($line in $settingsLines) {
        $separator = $line.IndexOf('=')
        if ($separator -gt 0) { $settings[$line.Substring(0, $separator)] = $line.Substring($separator + 1) }
    }
    $environment['postgresSettings'] = $settings

    $tools = [ordered]@{ psql = Get-OpsToolVersion -ToolPath $script:Psql }
    try { $tools['pg_dump'] = Get-OpsToolVersion -ToolPath (Resolve-OpsTool -ToolName 'pg_dump' -EnvironmentVariable 'AEGIS_PG_DUMP_PATH') }
    catch { $tools['pg_dump'] = 'unavailable' }
    try { $tools['pg_restore'] = Get-OpsToolVersion -ToolPath (Resolve-OpsTool -ToolName 'pg_restore' -EnvironmentVariable 'AEGIS_PG_RESTORE_PATH') }
    catch { $tools['pg_restore'] = 'unavailable' }
    $environment['postgresTools'] = $tools

    $disks = @()
    foreach ($drive in @(Get-PSDrive -PSProvider FileSystem -ErrorAction SilentlyContinue)) {
        if ($null -eq $drive.Free) { continue }
        $disks += [pscustomobject][ordered]@{
            name    = $drive.Name + ':'
            freeGiB = [math]::Round($drive.Free / 1GB, 1)
            usedGiB = [math]::Round($drive.Used / 1GB, 1)
        }
    }
    $environment['disks'] = $disks
    return $environment
}

function Get-BenchSizes {
    $tableSql = @'
SELECT c.relname || '|' || (pg_total_relation_size(c.oid))::text || '|' ||
       (pg_relation_size(c.oid))::text || '|' || (pg_indexes_size(c.oid))::text
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'public' AND c.relkind = 'r'
ORDER BY pg_total_relation_size(c.oid) DESC
'@
    $tables = @()
    $totalDatabaseBytes = [long]0
    foreach ($line in @(Get-BenchQueryLines -Sql $tableSql)) {
        if ($line -match '^([a-z_]+)\|([0-9]+)\|([0-9]+)\|([0-9]+)$') {
            $tables += [pscustomobject][ordered]@{
                name       = $matches[1]
                totalBytes = [long]$matches[2]
                heapBytes  = [long]$matches[3]
                indexBytes = [long]$matches[4]
            }
        }
    }
    $databaseSizeLines = @(Get-BenchQueryLines -Sql "SELECT (pg_database_size(current_database()))::text || '|' || pg_size_pretty(pg_database_size(current_database()))")
    $databasePretty = 'unknown'
    if ($databaseSizeLines.Count -eq 1 -and $databaseSizeLines[0] -match '^([0-9]+)\|(.+)$') {
        $totalDatabaseBytes = [long]$matches[1]
        $databasePretty = $matches[2]
    }
    # Tables outside the generated set (catalog-adjacent) are still listed; the
    # Markdown report only prints the top of this list.
    $topTables = @($tables | Select-Object -First 10)
    return [pscustomobject][ordered]@{
        databaseBytes      = $totalDatabaseBytes
        databasePretty     = $databasePretty
        tableCount         = $tables.Count
        tables             = $tables
        topTables          = $topTables
        totalTableBytes    = [long](($tables | Measure-Object -Property totalBytes -Sum).Sum)
        totalHeapBytes     = [long](($tables | Measure-Object -Property heapBytes -Sum).Sum)
        totalIndexBytes    = [long](($tables | Measure-Object -Property indexBytes -Sum).Sum)
    }
}

function Measure-BenchBackup {
    Write-OpsStage 'b. backup (pg_dump custom format + sha256 + archive verify)'
    $backupDirectory = Join-Path $script:RunDirectory 'backup'
    $script:BackupDirectory = $backupDirectory
    New-Item -ItemType Directory -Path $backupDirectory -Force | Out-Null
    $arguments = @(
        '-Database', $Database,
        '-Host', $DatabaseHost,
        '-Port', [string]$Port,
        '-User', $User,
        '-OutputDir', $backupDirectory
    )
    if ($SslMode) { $arguments += @('-SslMode', $SslMode) }
    $child = Invoke-BenchChildScript -ScriptPath (Join-Path $PSScriptRoot 'backup-postgres.ps1') `
        -Arguments $arguments -LogPath (Join-Path $script:RunDirectory 'logs\backup.log')
    if ($child.ExitCode -ne 0) {
        throw ("backup-postgres.ps1 exited with code " + $child.ExitCode + '; last log: ' + (Get-BenchLogTail -Path $child.LogPath))
    }
    $dumps = @(Get-ChildItem -LiteralPath $backupDirectory -Filter '*.dump' -File -ErrorAction SilentlyContinue |
            Sort-Object LastWriteTime -Descending)
    if ($dumps.Count -eq 0) { throw "backup-postgres.ps1 reported success but no .dump file exists in $backupDirectory" }
    $dump = $dumps[0]
    $sidecar = $dump.FullName + '.sha256'
    $sha256 = $null
    if (Test-Path -LiteralPath $sidecar -PathType Leaf) {
        $sidecarText = [System.IO.File]::ReadAllText($sidecar, $script:Utf8NoBom)
        $token = ($sidecarText.Trim() -split '\s+')[0]
        if ($token -match '^[0-9a-fA-F]{64}$') { $sha256 = $token.ToLowerInvariant() }
    }
    $logText = ''
    if (Test-Path -LiteralPath $child.LogPath -PathType Leaf) { $logText = [System.IO.File]::ReadAllText($child.LogPath, $script:Utf8NoBom) }
    $dumpSeconds = $null
    $archiveTables = $null
    $tocEntries = $null
    if ($logText -match 'duration:\s+([0-9.]+)s') { $dumpSeconds = [double]$matches[1] }
    if ($logText -match 'tables:\s+(\d+) table definitions') { $archiveTables = [int]$matches[1] }
    if ($logText -match 'toc entries:\s+(\d+)') { $tocEntries = [int]$matches[1] }

    $result = [pscustomobject][ordered]@{
        ran             = $true
        totalSeconds    = $child.Seconds
        pgDumpSeconds   = $dumpSeconds
        dumpFile        = $dump.FullName
        dumpBytes       = [long]$dump.Length
        dumpPretty      = Format-OpsByteSize -Bytes ([long]$dump.Length)
        sha256          = $sha256
        archiveTables   = $archiveTables
        tocEntries      = $tocEntries
        compressionNote = 'pg_dump --compress=9; the synthetic log payload is md5-derived hex, so the measured ratio is a lower bound (real build logs usually compress better)'
        logPath         = $child.LogPath
    }
    Write-OpsLog ("backup done in " + $result.totalSeconds + ' s; dump ' + $result.dumpPretty + '; sha256 ' + $sha256)
    return $result
}

function Measure-BenchRestore {
    param([Parameter(Mandatory = $true)] $Backup)
    Write-OpsStage ("c. restore into scratch database '$RestoreDatabase' + verify-schema")
    $restoreArguments = @(
        '-DumpFile', $Backup.dumpFile,
        '-TargetDatabase', $RestoreDatabase,
        '-Host', $DatabaseHost,
        '-Port', [string]$Port,
        '-User', $User,
        '-Force'
    )
    if ($SslMode) { $restoreArguments += @('-SslMode', $SslMode) }
    $restoreChild = Invoke-BenchChildScript -ScriptPath (Join-Path $PSScriptRoot 'restore-postgres.ps1') `
        -Arguments $restoreArguments -LogPath (Join-Path $script:RunDirectory 'logs\restore.log')
    if ($restoreChild.ExitCode -ne 0) {
        throw ("restore-postgres.ps1 exited with code " + $restoreChild.ExitCode + '; last log: ' + (Get-BenchLogTail -Path $restoreChild.LogPath))
    }
    $restoreLogText = ''
    if (Test-Path -LiteralPath $restoreChild.LogPath -PathType Leaf) {
        $restoreLogText = [System.IO.File]::ReadAllText($restoreChild.LogPath, $script:Utf8NoBom)
    }
    $restoredSchema = $null
    $restoredRows = $null
    if ($restoreLogText -match 'schema_migrations:\s+max version=(\d+)') { $restoredSchema = [int]$matches[1] }
    if ($restoreLogText -match 'row summary:\s+(.+)') { $restoredRows = $matches[1].Trim() }

    $verifyArguments = @(
        '-Database', $RestoreDatabase,
        '-Host', $DatabaseHost,
        '-Port', [string]$Port,
        '-User', $User
    )
    if ($restoredSchema) { $verifyArguments += @('-ExpectedVersion', [string]$restoredSchema) }
    if ($SslMode) { $verifyArguments += @('-SslMode', $SslMode) }
    $verifyChild = Invoke-BenchChildScript -ScriptPath (Join-Path $PSScriptRoot 'verify-schema.ps1') `
        -Arguments $verifyArguments -LogPath (Join-Path $script:RunDirectory 'logs\verify-schema.log')
    $verifyText = ''
    if (Test-Path -LiteralPath $verifyChild.LogPath -PathType Leaf) {
        $verifyText = [System.IO.File]::ReadAllText($verifyChild.LogPath, $script:Utf8NoBom)
    }
    $verifyPassCount = $null
    $verifyCheckCount = $null
    if ($verifyText -match 'checks passed:\s+([0-9]+)/([0-9]+)') {
        $verifyPassCount = [int]$matches[1]
        $verifyCheckCount = [int]$matches[2]
    }
    if ($verifyChild.ExitCode -ne 0) {
        throw ("verify-schema.ps1 exited with code " + $verifyChild.ExitCode + '; last log: ' + (Get-BenchLogTail -Path $verifyChild.LogPath))
    }

    $dropped = $false
    $dropSeconds = $null
    if (-not $SkipRestoreCleanup) {
        $dropStopwatch = [System.Diagnostics.Stopwatch]::StartNew()
        Get-BenchQueryLines -Sql ('DROP DATABASE IF EXISTS "' + $RestoreDatabase + '" WITH (FORCE)') | Out-Null
        $dropStopwatch.Stop()
        $dropSeconds = [math]::Round($dropStopwatch.Elapsed.TotalSeconds, 3)
        $dropped = $true
        Write-OpsLog "scratch database '$RestoreDatabase' dropped after verification"
    }
    else {
        Add-BenchWarning ("scratch database '$RestoreDatabase' was kept (-SkipRestoreCleanup)")
    }

    $result = [pscustomobject][ordered]@{
        ran                  = $true
        scratchDatabase      = $RestoreDatabase
        restoreSeconds       = $restoreChild.Seconds
        restoredSchemaVersion = $restoredSchema
        restoredRowSummary   = $restoredRows
        verifySeconds        = $verifyChild.Seconds
        verifySchemaPassed   = $verifyPassCount
        verifySchemaChecks   = $verifyCheckCount
        verifySchemaLog      = $verifyChild.LogPath
        droppedAfterVerify   = $dropped
        dropSeconds          = $dropSeconds
        restoreLog           = $restoreChild.LogPath
    }
    Write-OpsLog ("restore done in " + $result.restoreSeconds + ' s; verify-schema ' + $verifyPassCount + '/' + $verifyCheckCount + ' passed in ' + $result.verifySeconds + ' s')
    return $result
}

function Measure-BenchAnalyze {
    Write-OpsStage 'd. ANALYZE'
    $stopwatch = [System.Diagnostics.Stopwatch]::StartNew()
    Get-BenchQueryLines -Sql 'ANALYZE;' | Out-Null
    $stopwatch.Stop()
    $seconds = [math]::Round($stopwatch.Elapsed.TotalSeconds, 3)
    Write-OpsLog ("ANALYZE done in " + $seconds + ' s')
    return [pscustomobject][ordered]@{ ran = $true; seconds = $seconds }
}

# Query catalogue. Every SQL statement mirrors the backend query it names: the
# admin actor makes the shared project visibility predicate collapse to the
# tenant predicate, and the literals below keep the same parameter shape.
function Get-BenchQueryDefinitions {
    param([Parameter(Mandatory = $true)] $Discovery)
    $tenant = ConvertTo-BenchSqlLiteral -Value $Discovery.tenantId
    $user = ConvertTo-BenchSqlLiteral -Value $Discovery.userId
    $actorUsername = ConvertTo-BenchSqlLiteral -Value $Discovery.username
    $project = ConvertTo-BenchSqlLiteral -Value $Discovery.projectId
    $build = ConvertTo-BenchSqlLiteral -Value $Discovery.buildId
    $auditFrom = ConvertTo-BenchSqlLiteral -Value ([string]$Discovery.auditFromUnix)
    $predicate = "(p.tenant_id=$tenant AND (p.visibility='public' OR true OR p.created_by=$user OR EXISTS (SELECT 1 FROM project_members pm WHERE pm.project_id=p.id AND pm.user_id=$user)))"
    $buildColumns = 'b.id,b.tenant_id,b.project_id,b.build_number,b.status,b.branch,b.command,b.repo_url,b.triggered_by,b.created_at,b.started_at,b.finished_at'
    $projectColumns = 'p.id,p.name,p.description,p.repo_url,p.default_branch,p.build_command,p.status,p.visibility,p.created_by,p.created_at,p.updated_at'
    $queries = New-Object System.Collections.Generic.List[object]

    $queries.Add([pscustomobject]@{
            Key         = 'projects.list.count'
            Description = 'GET /api/v1/projects total count (projects.List count query, status filter empty)'
            Sql         = "SELECT COUNT(*) FROM projects p WHERE ('' = '' OR p.status = '') AND $predicate"
            Optional    = $false
        })
    $queries.Add([pscustomobject]@{
            Key         = 'projects.list.page'
            Description = 'GET /api/v1/projects page, ORDER BY lower(name),id LIMIT 20 OFFSET 0'
            Sql         = "SELECT $projectColumns FROM projects p WHERE ('' = '' OR p.status = '') AND $predicate ORDER BY lower(p.name),p.id LIMIT 20 OFFSET 0"
            Optional    = $false
        })
    $queries.Add([pscustomobject]@{
            Key         = 'builds.list.count'
            Description = 'GET /api/v1/builds total count (builds.List count query, all visible projects)'
            Sql         = "SELECT COUNT(*) FROM builds b JOIN projects p ON p.id=b.project_id WHERE ('' = '' OR b.project_id = '') AND $predicate"
            Optional    = $false
        })
    $queries.Add([pscustomobject]@{
            Key         = 'builds.list.page'
            Description = 'GET /api/v1/builds page, ORDER BY b.created_at DESC,b.id DESC LIMIT 20 OFFSET 0'
            Sql         = "SELECT $buildColumns FROM builds b JOIN projects p ON p.id=b.project_id WHERE ('' = '' OR b.project_id = '') AND $predicate ORDER BY b.created_at DESC,b.id DESC LIMIT 20 OFFSET 0"
            Optional    = $false
        })
    $queries.Add([pscustomobject]@{
            Key         = 'builds.list.project.page'
            Description = 'GET /api/v1/builds?projectId=<sample> page (per-project build history)'
            Sql         = "SELECT $buildColumns FROM builds b JOIN projects p ON p.id=b.project_id WHERE (b.project_id = $project) AND $predicate ORDER BY b.created_at DESC,b.id DESC LIMIT 20 OFFSET 0"
            Optional    = $false
        })
    $queries.Add([pscustomobject]@{
            Key         = 'builds.get'
            Description = 'GET /api/v1/builds/<sample> detail query (builds.Get join + visibility)'
            Sql         = "SELECT $buildColumns FROM builds b JOIN projects p ON p.id=b.project_id WHERE b.id = $build AND $predicate"
            Optional    = $false
        })
    $queries.Add([pscustomobject]@{
            Key         = 'builds.status.page'
            Description = 'status-filtered build page (no current API; measures builds_status_created_idx added in v9 for build history filters)'
            Sql         = "SELECT $buildColumns FROM builds b JOIN projects p ON p.id=b.project_id WHERE b.status='failed' AND $predicate ORDER BY b.created_at DESC,b.id DESC LIMIT 20 OFFSET 0"
            Optional    = $false
        })
    $queries.Add([pscustomobject]@{
            Key         = 'builds.status.counts'
            Description = 'metrics source: SELECT status,COUNT(*) FROM builds GROUP BY status (builds.StatusCounts)'
            Sql         = 'SELECT status, COUNT(*) FROM builds GROUP BY status'
            Optional    = $false
        })
    $queries.Add([pscustomobject]@{
            Key         = 'builds.logs.page'
            Description = 'GET /api/v1/builds/<sample>/logs cursor page, ORDER BY e.id LIMIT 200 (builds.Logs)'
            Sql         = "SELECT e.id,e.build_id,e.stream,e.message,e.created_at FROM build_log_events e JOIN builds b ON b.id=e.build_id JOIN projects p ON p.id=b.project_id WHERE e.build_id = $build AND e.id > 0 AND $predicate ORDER BY e.id LIMIT 200"
            Optional    = $false
        })
    $queries.Add([pscustomobject]@{
            Key         = 'builds.logs.tail'
            Description = 'build log tail page, ORDER BY e.id DESC LIMIT 200 (the "latest output" client query)'
            Sql         = "SELECT e.id,e.build_id,e.stream,e.message,e.created_at FROM build_log_events e JOIN builds b ON b.id=e.build_id JOIN projects p ON p.id=b.project_id WHERE e.build_id = $build AND e.id > 0 AND $predicate ORDER BY e.id DESC LIMIT 200"
            Optional    = $false
        })
    $queries.Add([pscustomobject]@{
            Key         = 'builds.logs.count'
            Description = 'log event count for one build: SELECT count(*) FROM build_log_events WHERE build_id=<sample>'
            Sql         = "SELECT COUNT(*) FROM build_log_events WHERE build_id = $build"
            Optional    = $false
        })
    $queries.Add([pscustomobject]@{
            Key         = 'audit.list.count'
            Description = 'GET /api/v1/audit total count with action+actor+from filters (auth.ListAudit count query)'
            Sql         = "SELECT COUNT(*) FROM auth_audit WHERE tenant_id = $tenant AND action = 'build.trigger' AND (actor_id = $actorUsername OR lower(actor_username) = lower($actorUsername)) AND created_at >= $auditFrom"
            Optional    = $false
        })
    $queries.Add([pscustomobject]@{
            Key         = 'audit.list.page'
            Description = 'GET /api/v1/audit page with the same filters, ORDER BY created_at DESC,id DESC LIMIT 20 OFFSET 0'
            Sql         = "SELECT id,created_at,actor_id,actor_username,action,object_type,object_id,result,detail,request_id FROM auth_audit WHERE tenant_id = $tenant AND action = 'build.trigger' AND (actor_id = $actorUsername OR lower(actor_username) = lower($actorUsername)) AND created_at >= $auditFrom ORDER BY created_at DESC,id DESC LIMIT 20 OFFSET 0"
            Optional    = $false
        })
    $queries.Add([pscustomobject]@{
            Key         = 'reviews.list.count'
            Description = 'GET /api/v1/reviews total count (reviews.ListVisible count, no filters)'
            Sql         = "SELECT COUNT(*) FROM reviews r JOIN projects p ON p.id=r.project_id WHERE ('' = '' OR r.project_id = '') AND ('' = '' OR r.status = '') AND $predicate"
            Optional    = ($Discovery.reviewCount -eq 0)
        })
    $queries.Add([pscustomobject]@{
            Key         = 'reviews.list.page'
            Description = 'GET /api/v1/reviews page with reviewer/decider usernames, ORDER BY r.created_at DESC,r.number DESC,r.id DESC LIMIT 20 OFFSET 0'
            Sql         = "SELECT r.id,r.tenant_id,r.project_id,r.number,r.subject,r.description,r.version,r.external_url,r.status,r.requested_by,COALESCE(ru.username,''),r.decided_by,COALESCE(du.username,''),r.decided_at,r.reason,r.created_at,r.updated_at FROM reviews r JOIN projects p ON p.id=r.project_id LEFT JOIN auth_users ru ON ru.id=r.requested_by AND ru.tenant_id=r.tenant_id LEFT JOIN auth_users du ON du.id=r.decided_by AND du.tenant_id=r.tenant_id WHERE ('' = '' OR r.project_id = '') AND ('' = '' OR r.status = '') AND $predicate ORDER BY r.created_at DESC,r.number DESC,r.id DESC LIMIT 20 OFFSET 0"
            Optional    = ($Discovery.reviewCount -eq 0)
        })
    $queries.Add([pscustomobject]@{
            Key         = 'scans.list.count'
            Description = 'GET /api/v1/scans total count (scans.ListVisible count, no filters)'
            Sql         = "SELECT COUNT(*) FROM scans s JOIN projects p ON p.id=s.project_id WHERE ('' = '' OR s.project_id = '') AND ('' = '' OR s.verdict = '') AND $predicate"
            Optional    = ($Discovery.scanCount -eq 0)
        })
    $queries.Add([pscustomobject]@{
            Key         = 'scans.list.page'
            Description = 'GET /api/v1/scans page, ORDER BY s.received_at DESC,s.id DESC LIMIT 20 OFFSET 0'
            Sql         = "SELECT s.id,s.tenant_id,s.project_id,p.name,s.source,s.tool,s.version,s.verdict,s.summary,s.report_url,s.received_at FROM scans s JOIN projects p ON p.id=s.project_id WHERE ('' = '' OR s.project_id = '') AND ('' = '' OR s.verdict = '') AND $predicate ORDER BY s.received_at DESC,s.id DESC LIMIT 20 OFFSET 0"
            Optional    = ($Discovery.scanCount -eq 0)
        })
    return $queries
}

function Measure-BenchQuery {
    param(
        [Parameter(Mandatory = $true)] $Query,
        [Parameter(Mandatory = $true)] [int] $Repetitions,
        [Parameter(Mandatory = $true)] [string] $ExplainDirectory
    )
    $isSuperuser = $script:Discovery.isSuperuser
    $sessionLines = New-Object System.Collections.Generic.List[string]
    $sessionLines.Add('SET statement_timeout = 300000;')
    if ($isSuperuser) { $sessionLines.Add("SET lc_messages = 'C';") }
    for ($repetition = 0; $repetition -lt $Repetitions; $repetition++) {
        $sessionLines.Add('EXPLAIN (ANALYZE, BUFFERS) ' + $Query.Sql + ';')
    }
    $planLines = @(Get-BenchQueryLines -Sql ($sessionLines -join "`n"))
    $planPath = Join-Path $ExplainDirectory ($Query.Key + '.txt')
    Write-BenchTextFile -Path $planPath -Text (($planLines -join "`r`n") + "`r`n")
    $planText = $planLines -join "`n"
    $executionTimes = @()
    foreach ($match in [regex]::Matches($planText, 'Execution Time:\s*([0-9]+(?:\.[0-9]+)?)\s*ms')) {
        $executionTimes += [double]$match.Groups[1].Value
    }
    $planningTimes = @()
    foreach ($match in [regex]::Matches($planText, 'Planning Time:\s*([0-9]+(?:\.[0-9]+)?)\s*ms')) {
        $planningTimes += [double]$match.Groups[1].Value
    }
    if ($executionTimes.Count -eq 0) {
        throw "EXPLAIN output for '$($Query.Key)' had no Execution Time lines; inspect $planPath"
    }
    $stats = Get-BenchStats -Samples ([double[]]$executionTimes)
    $planningMedian = 0.0
    if ($planningTimes.Count -gt 0) { $planningMedian = (Get-BenchStats -Samples ([double[]]$planningTimes)).MedianMs }
    return [pscustomobject][ordered]@{
        key          = $Query.Key
        description  = $Query.Description
        sql          = $Query.Sql
        repetitions  = $Repetitions
        minMs        = [math]::Round($stats.MinMs, 3)
        medianMs     = [math]::Round($stats.MedianMs, 3)
        maxMs        = [math]::Round($stats.MaxMs, 3)
        planningMedianMs = [math]::Round($planningMedian, 3)
        samplesMs    = @($stats.SamplesMs | ForEach-Object { [math]::Round($_, 3) })
        planFile     = $planPath
    }
}

function Measure-BenchQueries {
    param([Parameter(Mandatory = $true)] $Queries)
    Write-OpsStage ("e. query benchmarks (" + $Queries.Count + ' queries x ' + $QueryRepetitions + ' repetitions)')
    $explainDirectory = Join-Path $script:RunDirectory 'explain'
    New-Item -ItemType Directory -Path $explainDirectory -Force | Out-Null
    $results = @()
    foreach ($query in $Queries) {
        if ($query.Optional) {
            $skip = [pscustomobject][ordered]@{
                key         = $query.Key
                description = $query.Description
                skipped     = $true
                skipReason  = 'no matching rows in the load data set'
            }
            $results += $skip
            Write-OpsLog ('  [skip] ' + $query.Key + ' (no data)')
            continue
        }
        $measured = Measure-BenchQuery -Query $query -Repetitions $QueryRepetitions -ExplainDirectory $explainDirectory
        $results += $measured
        Write-OpsLog ('  ' + $measured.key.PadRight(28) + ' min ' + (Format-BenchMs $measured.minMs).PadLeft(9) +
            ' ms  median ' + (Format-BenchMs $measured.medianMs).PadLeft(9) + ' ms  max ' + (Format-BenchMs $measured.maxMs).PadLeft(9) + ' ms')
    }
    return $results
}

function Measure-BenchTenantExport {
    Write-OpsStage ("f. tenant export (slug '$TenantSlug')")
    $exportParent = Join-Path $script:RunDirectory 'tenant-export'
    New-Item -ItemType Directory -Path $exportParent -Force | Out-Null
    $arguments = @(
        '-TenantSlug', $TenantSlug,
        '-Database', $Database,
        '-Host', $DatabaseHost,
        '-Port', [string]$Port,
        '-User', $User,
        '-OutputDir', $exportParent
    )
    if ($SslMode) { $arguments += @('-SslMode', $SslMode) }
    $child = Invoke-BenchChildScript -ScriptPath (Join-Path $PSScriptRoot 'export-tenant.ps1') `
        -Arguments $arguments -LogPath (Join-Path $script:RunDirectory 'logs\export-tenant.log')
    if ($child.ExitCode -ne 0) {
        throw ("export-tenant.ps1 exited with code " + $child.ExitCode + '; last log: ' + (Get-BenchLogTail -Path $child.LogPath))
    }
    $directories = @(Get-ChildItem -LiteralPath $exportParent -Directory -ErrorAction SilentlyContinue |
            Sort-Object LastWriteTime -Descending)
    if ($directories.Count -eq 0) { throw "export-tenant.ps1 reported success but no export directory exists in $exportParent" }
    $exportDirectory = $directories[0].FullName
    $script:TenantExportDirectory = $exportDirectory
    $exportBytes = Get-BenchDirectorySize -Path $exportDirectory
    $fileCount = @(Get-ChildItem -LiteralPath $exportDirectory -Recurse -File -ErrorAction SilentlyContinue).Count
    $manifest = $null
    $manifestPath = Join-Path $exportDirectory 'manifest.json'
    if (Test-Path -LiteralPath $manifestPath -PathType Leaf) {
        try {
            $manifest = [System.IO.File]::ReadAllText($manifestPath, $script:Utf8NoBom) | ConvertFrom-Json
        }
        catch { Add-BenchWarning ("could not parse the tenant export manifest: " + $_.Exception.Message) }
    }
    $topTables = @()
    if ($null -ne $manifest -and $null -ne $manifest.tables) {
        $sortedTables = @($manifest.tables | Sort-Object -Property bytes -Descending)
        foreach ($table in @($sortedTables | Select-Object -First 8)) {
            $topTables += [pscustomobject][ordered]@{ name = $table.name; rows = [long]$table.rows; bytes = [long]$table.bytes }
        }
    }
    $cleaned = $false
    if (-not $SkipTenantExportCleanup) {
        Remove-Item -LiteralPath $exportDirectory -Recurse -Force -ErrorAction SilentlyContinue
        $cleaned = $true
        Write-OpsLog 'tenant export directory removed after measuring'
    }
    else {
        Add-BenchWarning ("tenant export directory was kept (-SkipTenantExportCleanup): $exportDirectory")
    }
    $totalRows = $null
    $schemaVersion = $null
    if ($null -ne $manifest) {
        if ($null -ne $manifest.totalRows) { $totalRows = [long]$manifest.totalRows }
        if ($null -ne $manifest.schemaVersion) { $schemaVersion = [int]$manifest.schemaVersion }
    }
    $result = [pscustomobject][ordered]@{
        ran             = $true
        tenantSlug      = $TenantSlug
        seconds         = $child.Seconds
        exportDirectory = $exportDirectory
        bytes           = $exportBytes
        pretty          = Format-OpsByteSize -Bytes $exportBytes
        fileCount       = $fileCount
        manifestRows    = $totalRows
        manifestSchema  = $schemaVersion
        topTables       = $topTables
        cleanedAfterMeasure = $cleaned
        logPath         = $child.LogPath
    }
    Write-OpsLog ("export done in " + $result.seconds + ' s; ' + $result.pretty + '; ' + $fileCount + ' files; manifest rows ' + $totalRows)
    return $result
}

function Get-BenchRandomBytesBase64 {
    param([int] $ByteCount)
    $generator = [System.Security.Cryptography.RandomNumberGenerator]::Create()
    try {
        $bytes = New-Object byte[] $ByteCount
        $generator.GetBytes($bytes)
        return [Convert]::ToBase64String($bytes)
    }
    finally { $generator.Dispose() }
}

function Get-BenchRandomHex {
    param([int] $ByteCount)
    $generator = [System.Security.Cryptography.RandomNumberGenerator]::Create()
    try {
        $bytes = New-Object byte[] $ByteCount
        $generator.GetBytes($bytes)
        return (($bytes | ForEach-Object { $_.ToString('x2') }) -join '')
    }
    finally { $generator.Dispose() }
}

function Stop-BenchServer {
    if ($null -ne $script:ServerProcess) {
        try {
            if (-not $script:ServerProcess.HasExited) {
                Stop-Process -Id $script:ServerProcess.Id -Force -ErrorAction SilentlyContinue
                $script:ServerProcess.WaitForExit(10000) | Out-Null
            }
        }
        catch { }
        $script:ServerProcess = $null
    }
}

function Measure-BenchServerApi {
    Write-OpsStage 'g. API latency (optional)'
    if ($SkipServerBench) {
        Add-BenchWarning 'server API latency stage skipped (-SkipServerBench)'
        return [pscustomobject][ordered]@{ ran = $false; skipReason = 'skipped by -SkipServerBench' }
    }
    $executable = $ServerExecutable
    if (-not $executable) { $executable = $env:AEGIS_BENCH_SERVER_EXE }
    if (-not $executable -or -not (Test-Path -LiteralPath $executable -PathType Leaf)) {
        Add-BenchWarning 'server API latency stage skipped: no -ServerExecutable (or AEGIS_BENCH_SERVER_EXE) points at a server binary'
        return [pscustomobject][ordered]@{ ran = $false; skipReason = 'server binary not provided' }
    }
    $password = $AdminPassword
    if (-not $password) { $password = $env:AEGIS_BENCH_ADMIN_PASSWORD }
    if (-not $password) {
        Add-BenchWarning 'server API latency stage skipped: no -AdminPassword/AEGIS_BENCH_ADMIN_PASSWORD for the bootstrap admin'
        return [pscustomobject][ordered]@{ ran = $false; skipReason = 'admin password not provided' }
    }

    $baseUrl = 'http://127.0.0.1:' + $ServerPort
    # Windows PowerShell 5.1 may not have System.Net.Http loaded until asked.
    try { Add-Type -AssemblyName System.Net.Http -ErrorAction Stop } catch { }
    if ($ServerDatabaseUrl) { $databaseUrl = $ServerDatabaseUrl }
    else { $databaseUrl = 'postgres://' + $User + '@' + $DatabaseHost + ':' + $Port + '/' + $Database + '?sslmode=disable' }
    $serverEnvironment = [ordered]@{
        AEGIS_HTTP_ADDR                = '127.0.0.1:' + $ServerPort
        AEGIS_DATABASE_URL             = $databaseUrl
        AEGIS_REDIS_URL                = $RedisURL
        AEGIS_REDIS_NAMESPACE          = 'aegisflow-bench-api'
        AEGIS_JWT_SECRET               = Get-BenchRandomBytesBase64 -ByteCount 48
        AEGIS_SECRET_KEY               = Get-BenchRandomBytesBase64 -ByteCount 32
        AEGIS_INGEST_WEBHOOK_SECRET    = Get-BenchRandomHex -ByteCount 24
        AEGIS_REVIEW_WEBHOOK_SECRET    = Get-BenchRandomHex -ByteCount 24
        AEGIS_BUILD_SANDBOX            = 'none'
        AEGIS_COOKIE_SECURE            = 'false'
        AEGIS_LOGIN_RATE_LIMIT         = '100'
        AEGIS_ALLOWED_ORIGINS          = 'http://127.0.0.1:' + $ServerPort
    }
    $savedEnvironment = @{}
    foreach ($key in $serverEnvironment.Keys) {
        $savedEnvironment[$key] = [System.Environment]::GetEnvironmentVariable($key, 'Process')
        [System.Environment]::SetEnvironmentVariable($key, [string]$serverEnvironment[$key], 'Process')
    }
    $serverLogPath = Join-Path $script:RunDirectory 'logs\server.log'
    $readyMilliseconds = $null
    $loginMilliseconds = $null
    $client = $null
    try {
        $startStopwatch = [System.Diagnostics.Stopwatch]::StartNew()
        $script:ServerProcess = Start-Process -FilePath $executable -NoNewWindow -PassThru `
            -RedirectStandardOutput $serverLogPath -RedirectStandardError ($serverLogPath + '.stderr')
        $ready = $false
        for ($attempt = 0; $attempt -lt 240; $attempt++) {
            Start-Sleep -Milliseconds 250
            if ($script:ServerProcess.HasExited) { break }
            try {
                $response = Invoke-WebRequest -Uri ($baseUrl + '/readyz') -UseBasicParsing -TimeoutSec 2 -ErrorAction Stop
                if ($response.StatusCode -eq 200) { $ready = $true; break }
            }
            catch { }
        }
        $startStopwatch.Stop()
        if (-not $ready) {
            throw ('server did not answer /readyz at ' + $baseUrl + '; last log: ' + (Get-BenchLogTail -Path $serverLogPath))
        }
        $readyMilliseconds = [math]::Round($startStopwatch.Elapsed.TotalMilliseconds, 1)
        Write-OpsLog ("server ready on $baseUrl after " + $readyMilliseconds + ' ms')

        $client = [System.Net.Http.HttpClient]::new()
        $client.Timeout = [TimeSpan]::FromSeconds(30)
        # The auth routes (POST /api/v1/auth/*) require exactly one allowed Origin
        # header (the app-wide CSRF rule); the isolated server is configured with
        # the same origin below. Non-browser clients keep Sec-Fetch-Site absent.
        $client.DefaultRequestHeaders.Add('Origin', $baseUrl)
        $loginBody = '{"username":' + (ConvertTo-Json -InputObject $AdminUsername -Compress) +
            ',"password":' + (ConvertTo-Json -InputObject $password -Compress) + ',"remember":false}'
        $loginContent = [System.Net.Http.StringContent]::new($loginBody, [System.Text.Encoding]::UTF8, 'application/json')
        $loginStopwatch = [System.Diagnostics.Stopwatch]::StartNew()
        $loginResponse = $client.PostAsync($baseUrl + '/api/v1/auth/login', $loginContent).GetAwaiter().GetResult()
        $loginBodyText = $loginResponse.Content.ReadAsStringAsync().GetAwaiter().GetResult()
        $loginStopwatch.Stop()
        $loginMilliseconds = [math]::Round($loginStopwatch.Elapsed.TotalMilliseconds, 2)
        if ([int]$loginResponse.StatusCode -ne 200) {
            throw ('admin login failed with HTTP ' + [int]$loginResponse.StatusCode + ': ' + $loginBodyText)
        }
        $token = ($loginBodyText | ConvertFrom-Json).data.accessToken
        if (-not $token) { throw 'admin login succeeded but the response contained no accessToken' }
        $client.DefaultRequestHeaders.Authorization = [System.Net.Http.Headers.AuthenticationHeaderValue]::new('Bearer', $token)

        $endpoints = @(
            [pscustomobject]@{ name = 'GET /api/v1/projects'; url = '/api/v1/projects?limit=20&offset=0' },
            [pscustomobject]@{ name = 'GET /api/v1/builds'; url = '/api/v1/builds?limit=20&offset=0' },
            [pscustomobject]@{ name = 'GET /api/v1/audit'; url = '/api/v1/audit?limit=20&offset=0' }
        )
        $endpointResults = @()
        foreach ($endpoint in $endpoints) {
            for ($warmup = 0; $warmup -lt 2; $warmup++) {
                $warmupResponse = $client.GetAsync($baseUrl + $endpoint.url).GetAwaiter().GetResult()
                $warmupResponse.Content.ReadAsStringAsync().GetAwaiter().GetResult() | Out-Null
            }
            $samples = @()
            $statusCodes = @()
            for ($request = 0; $request -lt $ApiRequestCount; $request++) {
                $requestStopwatch = [System.Diagnostics.Stopwatch]::StartNew()
                $response = $client.GetAsync($baseUrl + $endpoint.url).GetAwaiter().GetResult()
                $response.Content.ReadAsStringAsync().GetAwaiter().GetResult() | Out-Null
                $requestStopwatch.Stop()
                $statusCodes += [int]$response.StatusCode
                $samples += [double]$requestStopwatch.Elapsed.TotalMilliseconds
            }
            $badStatuses = @($statusCodes | Where-Object { $_ -ne 200 })
            if ($badStatuses.Count -gt 0) {
                throw ($endpoint.name + ' returned non-200 status codes: ' + (($badStatuses | Select-Object -Unique) -join ', '))
            }
            $stats = Get-BenchStats -Samples ([double[]]$samples)
            $endpointResults += [pscustomobject][ordered]@{
                name      = $endpoint.name
                url       = $endpoint.url
                requests  = $ApiRequestCount
                minMs     = [math]::Round($stats.MinMs, 2)
                medianMs  = [math]::Round($stats.MedianMs, 2)
                p50Ms     = [math]::Round($stats.P50Ms, 2)
                p95Ms     = [math]::Round($stats.P95Ms, 2)
                maxMs     = [math]::Round($stats.MaxMs, 2)
                samplesMs = @($samples | ForEach-Object { [math]::Round($_, 2) })
            }
            Write-OpsLog ('  ' + $endpoint.name.PadRight(26) + ' p50 ' + (Format-BenchMs ([double]$stats.P50Ms)).PadLeft(9) +
                ' ms  p95 ' + (Format-BenchMs ([double]$stats.P95Ms)).PadLeft(9) + ' ms  max ' + (Format-BenchMs ([double]$stats.MaxMs)).PadLeft(9) + ' ms')
        }
        $result = [pscustomobject][ordered]@{
            ran                = $true
            executable         = $executable
            baseUrl            = $baseUrl
            adminUsername      = $AdminUsername
            readyMilliseconds  = $readyMilliseconds
            loginMilliseconds  = $loginMilliseconds
            requestCount       = $ApiRequestCount
            endpoints          = $endpointResults
            serverLog          = $serverLogPath
            note               = 'PowerShell HttpClient round-trip time; server may mark synthetic running builds interrupted on startup (normal restart recovery)'
        }
        return $result
    }
    finally {
        if ($null -ne $client) { try { $client.Dispose() } catch { } }
        Stop-BenchServer
        foreach ($key in $savedEnvironment.Keys) {
            [System.Environment]::SetEnvironmentVariable($key, $savedEnvironment[$key], 'Process')
        }
    }
}

function Remove-BenchScratchDatabase {
    if ($SkipRestoreCleanup) { return }
    # Nothing to clean (and no psql configured yet) when a preflight check failed
    # before the run directory/connection was initialized.
    if (-not $script:Psql -or -not $script:RunDirectory) { return }
    if ($RestoreDatabase -eq $Database) { return }
    try {
        $existsLines = @(Get-BenchQueryLines -Sql ("SELECT count(*)::text FROM pg_database WHERE datname = " + (ConvertTo-BenchSqlLiteral -Value $RestoreDatabase)))
        if ($existsLines.Count -eq 1 -and [int]$existsLines[0] -gt 0) {
            Get-BenchQueryLines -Sql ('DROP DATABASE IF EXISTS "' + $RestoreDatabase + '" WITH (FORCE)') | Out-Null
            Write-OpsLog "dropped leftover scratch database '$RestoreDatabase'"
        }
    }
    catch { Write-OpsWarn ("could not drop leftover scratch database '$RestoreDatabase': " + $_.Exception.Message) }
}

function Write-BenchJson {
    param([Parameter(Mandatory = $true)] [string] $Path)
    $json = $script:Result | ConvertTo-Json -Depth 12
    Write-BenchTextFile -Path $Path -Text ($json + "`n")
}

function Write-BenchMarkdown {
    param([Parameter(Mandatory = $true)] [string] $Path)
    $result = $script:Result
    $lines = New-Object System.Collections.Generic.List[string]
    $lines.Add('# AegisFlow load benchmark results')
    $lines.Add('')
    $lines.Add('- Measured at (local): ' + $result.environment.measuredAtLocal)
    $lines.Add('- Measured at (UTC): ' + $result.environment.measuredAtUtc)
    $lines.Add('- Host: ' + $result.environment.hostName + '; ' + $result.environment.os + '; PowerShell ' + $result.environment.powershell)
    $lines.Add('- CPU: ' + $result.environment.processor + '; logical processors ' + $result.environment.logicalProcessors + '; memory ' + $result.environment.memoryGiB + ' GiB')
    $lines.Add('- PostgreSQL: ' + $result.environment.postgresVersion)
    $lines.Add('- Database: ' + $result.database + ' (schema v' + $result.schemaVersion + ')')
    $lines.Add('- Script: ' + $result.tool + ' v' + $result.toolVersion)
    $lines.Add('')
    if ($null -ne $result.environment.disks) {
        $lines.Add('## Disks')
        $lines.Add('')
        $lines.Add('| Drive | Free | Used |')
        $lines.Add('| --- | --- | --- |')
        foreach ($disk in $result.environment.disks) {
            $lines.Add('| ' + $disk.name + ' | ' + $disk.freeGiB + ' GiB | ' + $disk.usedGiB + ' GiB |')
        }
        $lines.Add('')
    }
    $lines.Add('## Data set')
    $lines.Add('')
    $lines.Add('| Item | Value |')
    $lines.Add('| --- | --- |')
    $lines.Add('| pg_database_size | ' + $result.sizes.databasePretty + ' (' + $result.sizes.databaseBytes + ' bytes) |')
    $lines.Add('| tables + indexes | ' + (Format-OpsByteSize -Bytes $result.sizes.totalTableBytes) + ' |')
    $lines.Add('| user tables | ' + $result.sizes.tableCount + ' |')
    foreach ($key in @('projects', 'builds', 'build_log_events', 'auth_audit', 'reviews', 'scans')) {
        if ($result.counts.Contains($key)) {
            $lines.Add('| ' + $key + ' rows | ' + $result.counts[$key] + ' |')
        }
    }
    $lines.Add('')
    $lines.Add('## Table and index sizes (top 10)')
    $lines.Add('')
    $lines.Add('| Table | Total | Heap | Indexes |')
    $lines.Add('| --- | --- | --- | --- |')
    foreach ($table in $result.sizes.topTables) {
        $lines.Add('| ' + $table.name + ' | ' + (Format-OpsByteSize -Bytes $table.totalBytes) + ' | ' +
            (Format-OpsByteSize -Bytes $table.heapBytes) + ' | ' + (Format-OpsByteSize -Bytes $table.indexBytes) + ' |')
    }
    $lines.Add('')
    $lines.Add('## Backup / restore / tenant export / ANALYZE')
    $lines.Add('')
    $lines.Add('| Stage | Measured wall time | Other measured values |')
    $lines.Add('| --- | --- | --- |')
    if ($null -ne $result.backup -and $result.backup.ran) {
        $lines.Add('| full backup (pg_dump -Fc --compress=9 + SHA-256 + archive verify) | ' + (Format-BenchSeconds $result.backup.totalSeconds) +
            ' | dump ' + $result.backup.dumpPretty + '; sha256 ' + $result.backup.sha256 + '; ' + $result.backup.archiveTables + ' tables / ' + $result.backup.tocEntries + ' TOC entries |')
    }
    else {
        $lines.Add('| full backup | skipped | - |')
    }
    if ($null -ne $result.restore -and $result.restore.ran) {
        $lines.Add('| restore (pg_restore --single-transaction) | ' + (Format-BenchSeconds $result.restore.restoreSeconds) +
            ' | target ' + $result.restore.scratchDatabase + '; schema v' + $result.restore.restoredSchemaVersion + '; row summary ' + $result.restore.restoredRowSummary + ' |')
        $lines.Add('| verify-schema checks | ' + (Format-BenchSeconds $result.restore.verifySeconds) + ' | ' +
            $result.restore.verifySchemaPassed + '/' + $result.restore.verifySchemaChecks + ' PASS; restore database dropped=' + $result.restore.droppedAfterVerify + ' |')
    }
    else {
        $lines.Add('| restore / verify-schema | skipped | - |')
    }
    if ($null -ne $result.analyze -and $result.analyze.ran) {
        $lines.Add('| ANALYZE | ' + (Format-BenchSeconds $result.analyze.seconds) + ' | database-wide statistics refresh |')
    }
    if ($null -ne $result.tenantExport -and $result.tenantExport.ran) {
        $lines.Add('| tenant export (export-tenant.ps1) | ' + (Format-BenchSeconds $result.tenantExport.seconds) +
            ' | directory ' + $result.tenantExport.pretty + '; ' + $result.tenantExport.fileCount + ' files; manifest rows ' + $result.tenantExport.manifestRows + '; removed=' + $result.tenantExport.cleanedAfterMeasure + ' |')
    }
    else {
        $lines.Add('| tenant export | skipped | - |')
    }
    $lines.Add('')
    $lines.Add('## Query benchmarks (EXPLAIN ANALYZE, ' + $result.queryRepetitions + ' repetitions each)')
    $lines.Add('')
    $lines.Add('| Query | Description | Min | Median | Max | Planning median |')
    $lines.Add('| --- | --- | --- | --- | --- | --- |')
    foreach ($query in $result.queries) {
        if ($query.PSObject.Properties.Name -contains 'skipped' -and $query.skipped) {
            $lines.Add('| ' + $query.key + ' | skipped: ' + $query.skipReason + ' | - | - | - | - |')
            continue
        }
        $lines.Add('| ' + $query.key + ' | ' + $query.description + ' | ' + (Format-BenchMs $query.minMs) + ' ms | ' +
            (Format-BenchMs $query.medianMs) + ' ms | ' + (Format-BenchMs $query.maxMs) + ' ms | ' + (Format-BenchMs $query.planningMedianMs) + ' ms |')
    }
    $lines.Add('')
    $lines.Add('Full plans: `' + $result.artifacts.explainDirectory + '` (one file per query with every EXPLAIN (ANALYZE, BUFFERS) repetition).')
    $lines.Add('')
    $lines.Add('## API latency (optional live server)')
    $lines.Add('')
    if ($null -ne $result.serverApi -and $result.serverApi.ran) {
        $lines.Add('- server binary: ' + $result.serverApi.executable + ' on ' + $result.serverApi.baseUrl)
        $lines.Add('- start to /readyz 200: ' + $result.serverApi.readyMilliseconds + ' ms; admin login: ' + $result.serverApi.loginMilliseconds + ' ms')
        $lines.Add('')
        $lines.Add('| Endpoint | Requests | Min | Median | p50 | p95 | Max |')
        $lines.Add('| --- | --- | --- | --- | --- | --- | --- |')
        foreach ($endpoint in $result.serverApi.endpoints) {
            $lines.Add('| ' + $endpoint.name + ' | ' + $endpoint.requests + ' | ' + $endpoint.minMs + ' ms | ' + $endpoint.medianMs +
                ' ms | ' + $endpoint.p50Ms + ' ms | ' + $endpoint.p95Ms + ' ms | ' + $endpoint.maxMs + ' ms |')
        }
        $lines.Add('')
        $lines.Add('Note: ' + $result.serverApi.note + '.')
    }
    else {
        $reason = 'not run'
        if ($null -ne $result.serverApi -and $result.serverApi.skipReason) { $reason = $result.serverApi.skipReason }
        $lines.Add('Skipped: ' + $reason)
    }
    $lines.Add('')
    $lines.Add('## Warnings')
    $lines.Add('')
    if ($result.warnings.Count -eq 0) { $lines.Add('None.') }
    else { foreach ($warning in $result.warnings) { $lines.Add('- ' + $warning) } }
    $lines.Add('')
    $lines.Add('## Artifacts')
    $lines.Add('')
    $lines.Add('- run directory: `' + $result.artifacts.runDirectory + '`')
    $lines.Add('- results JSON: `' + $result.artifacts.resultsJson + '`')
    $lines.Add('- this Markdown: `' + $result.artifacts.resultsMarkdown + '`')
    $lines.Add('- logs: `' + $result.artifacts.logDirectory + '`')
    $lines.Add('- query plans: `' + $result.artifacts.explainDirectory + '`')
    Write-BenchTextFile -Path $Path -Text (($lines -join "`n") + "`n")
}

function Invoke-BenchmarkMain {
    Assert-OpsDatabaseName -Name $Database -ParameterName 'Database'
    Assert-OpsDatabaseName -Name $RestoreDatabase -ParameterName 'RestoreDatabase'
    if ($script:ReservedDatabaseNames -contains $RestoreDatabase.ToLowerInvariant()) {
        throw "refusing to use reserved database '$RestoreDatabase' as the restore target"
    }
    if ($RestoreDatabase -eq $Database) {
        throw 'RestoreDatabase must differ from Database: the restore step drops and recreates its target'
    }
    Assert-OpsConnectionSettings -DatabaseHost $DatabaseHost -Port $Port -UserName $User
    Set-OpsPgEnvironment -SslMode $SslMode -AppName 'aegisflow-benchmark'

    $script:Psql = Resolve-OpsTool -ToolName 'psql' -ExplicitPath $PsqlPath -EnvironmentVariable 'AEGIS_PSQL_PATH'
    $resolvedOutputDir = Resolve-OpsPath -Path $OutputDir
    if (-not (Test-Path -LiteralPath $resolvedOutputDir -PathType Container)) {
        New-Item -ItemType Directory -Path $resolvedOutputDir -Force | Out-Null
    }
    $timestamp = Get-OpsLocalTimestamp
    $script:RunDirectory = Join-Path $resolvedOutputDir ($RunLabel + '-' + $Database + '-' + $timestamp)
    if (Test-Path -LiteralPath $script:RunDirectory) { throw "run directory already exists: $($script:RunDirectory)" }
    New-Item -ItemType Directory -Path $script:RunDirectory | Out-Null
    New-Item -ItemType Directory -Path (Join-Path $script:RunDirectory 'logs') -Force | Out-Null
    New-Item -ItemType Directory -Path (Join-Path $script:RunDirectory 'explain') -Force | Out-Null

    $script:Result = [ordered]@{
        tool             = 'benchmark.ps1'
        toolVersion      = $script:OpsToolVersion
        startedAtUtc     = Get-OpsUtcTimestamp
        database         = $Database
        host             = $DatabaseHost
        port             = $Port
        user             = $User
        schemaVersion    = $null
        tenantSamples    = $null
        queryRepetitions = $QueryRepetitions
        environment      = $null
        counts           = [ordered]@{}
        sizes            = $null
        backup           = [ordered]@{ ran = $false; skipReason = 'skipped by -SkipBackupRestore' }
        restore          = [ordered]@{ ran = $false; skipReason = 'skipped by -SkipBackupRestore' }
        analyze          = $null
        queries          = @()
        tenantExport     = [ordered]@{ ran = $false; skipReason = 'skipped by -SkipTenantExport' }
        serverApi        = [ordered]@{ ran = $false; skipReason = 'not attempted' }
        warnings         = New-Object System.Collections.Generic.List[string]
        artifacts        = $null
        cleanup          = [ordered]@{}
        success          = $false
        failure          = $null
        durationSeconds  = $null
    }

    Write-OpsStage '0. environment and data discovery'
    Write-OpsLog "database:   $Database host=${DatabaseHost}:$Port user=$User"
    Write-OpsLog "run dir:    $($script:RunDirectory)"
    Write-OpsLog "psql:       $script:Psql ($(Get-OpsToolVersion -ToolPath $script:Psql))"

    $identityLines = @(Get-BenchQueryLines -Sql "SELECT current_database() || '|' || COALESCE((SELECT MAX(version)::text FROM schema_migrations),'0')")
    if ($identityLines.Count -ne 1 -or $identityLines[0] -notmatch '^(.+)\|([0-9]+)$') {
        throw "could not read the database identity/schema version from '$Database'; is it a migrated AegisFlow database?"
    }
    if ($matches[1] -ne $Database) { throw "connected to '$($matches[1])' instead of '$Database'" }
    $schemaVersion = [int]$matches[2]
    $script:Result.schemaVersion = $schemaVersion
    Write-OpsLog "schema:     version $schemaVersion"

    $adminLines = @(Get-BenchQueryLines -Sql "SELECT id || '|' || username || '|' || tenant_id FROM auth_users WHERE role='admin' ORDER BY created_at, id LIMIT 1")
    if ($adminLines.Count -eq 0 -or [string]::IsNullOrWhiteSpace($adminLines[0])) {
        throw "database '$Database' has no administrator account; start the server once to bootstrap one"
    }
    $adminParts = @($adminLines[0] -split '\|', 3)
    if ($adminParts.Count -ne 3) { throw "unexpected administrator row: $($adminLines[0])" }
    $adminId = $adminParts[0]
    $adminUsername = $adminParts[1]
    $tenantId = $adminParts[2]
    Write-OpsLog "admin:      id=$adminId username=$adminUsername tenant=$tenantId"

    $countSelects = @(
        "SELECT 'projects|' || count(*)::text FROM projects",
        "SELECT 'builds|' || count(*)::text FROM builds",
        "SELECT 'build_log_events|' || count(*)::text FROM build_log_events",
        "SELECT 'auth_audit|' || count(*)::text FROM auth_audit",
        "SELECT 'reviews|' || count(*)::text FROM reviews",
        "SELECT 'scans|' || count(*)::text FROM scans",
        "SELECT 'tenants|' || count(*)::text FROM tenants",
        "SELECT 'auth_users|' || count(*)::text FROM auth_users"
    )
    $countLines = @(Get-BenchQueryLines -Sql ($countSelects -join "`nUNION ALL`n"))
    $counts = [ordered]@{}
    foreach ($line in $countLines) {
        if ($line -match '^([a-z_]+)\|([0-9]+)$') { $counts[$matches[1]] = [long]$matches[2] }
    }
    if ($counts.Count -ne $countSelects.Count) { throw 'could not read the key row counts from the target database' }
    $script:Result.counts = $counts
    foreach ($key in $counts.Keys) { Write-OpsLog ('  ' + $key.PadRight(22) + ([string]$counts[$key]).PadLeft(12)) }

    $projectLines = @(Get-BenchQueryLines -Sql ("SELECT id FROM projects WHERE tenant_id=" + (ConvertTo-BenchSqlLiteral -Value $tenantId) + ' ORDER BY lower(name), id LIMIT 1'))
    $buildLines = @(Get-BenchQueryLines -Sql ("SELECT b.id FROM builds b JOIN projects p ON p.id=b.project_id WHERE p.tenant_id=" + (ConvertTo-BenchSqlLiteral -Value $tenantId) + ' ORDER BY b.created_at DESC, b.id DESC LIMIT 1'))
    if ($projectLines.Count -eq 0) { throw "database '$Database' has no projects; generate load data first (generate-load.ps1)" }
    if ($buildLines.Count -eq 0) { throw "database '$Database' has no builds; generate load data first (generate-load.ps1)" }
    $superuserLines = @(Get-BenchQueryLines -Sql "SELECT current_setting('is_superuser')")
    $isSuperuser = ($superuserLines.Count -eq 1 -and $superuserLines[0] -eq 'on')
    $now = [DateTimeOffset]::UtcNow.ToUnixTimeSeconds()
    $discovery = [pscustomobject][ordered]@{
        tenantId      = $tenantId
        userId        = $adminId
        username      = $adminUsername
        projectId     = $projectLines[0]
        buildId       = $buildLines[0]
        auditFromUnix = $now - (30 * 86400)
        reviewCount   = [long]$counts['reviews']
        scanCount     = [long]$counts['scans']
        isSuperuser   = $isSuperuser
    }
    $script:Result.tenantSamples = [ordered]@{
        projectId  = $discovery.projectId
        buildId    = $discovery.buildId
        auditFromUnix = $discovery.auditFromUnix
    }
    Write-OpsLog "samples:    project=$($discovery.projectId) build=$($discovery.buildId) auditFrom=$($discovery.auditFromUnix)"

    $script:Result.environment = Get-BenchEnvironmentInfo

    Write-OpsStage 'a. database / table / index sizes'
    $script:Result.sizes = Get-BenchSizes
    $sizes = $script:Result.sizes
    Write-OpsLog ('database:   ' + $sizes.databasePretty + ' (' + $sizes.databaseBytes + ' bytes)')
    Write-OpsLog ('tables:     ' + $sizes.tableCount + ' user tables, ' + (Format-OpsByteSize -Bytes $sizes.totalTableBytes) + ' total')
    foreach ($table in $sizes.topTables) {
        Write-OpsLog ('  ' + $table.name.PadRight(28) + (Format-OpsByteSize -Bytes $table.totalBytes).PadLeft(12) +
            '  (heap ' + (Format-OpsByteSize -Bytes $table.heapBytes) + ', indexes ' + (Format-OpsByteSize -Bytes $table.indexBytes) + ')')
    }

    $backup = $null
    if (-not $SkipBackupRestore) {
        $backup = Measure-BenchBackup
        $script:Result.backup = $backup
        $script:Result.restore = Measure-BenchRestore -Backup $backup
    }
    else {
        Add-BenchWarning 'backup + restore stages skipped (-SkipBackupRestore)'
    }

    if (-not $SkipQueryBench) {
        $script:Result.analyze = Measure-BenchAnalyze
        $queries = Get-BenchQueryDefinitions -Discovery $discovery
        $script:Result.queries = Measure-BenchQueries -Queries $queries
    }
    else {
        Add-BenchWarning 'query benchmark and ANALYZE stages skipped (-SkipQueryBench)'
    }

    if (-not $SkipTenantExport) {
        $script:Result.tenantExport = Measure-BenchTenantExport
    }
    else {
        Add-BenchWarning 'tenant export stage skipped (-SkipTenantExport)'
    }

    if (-not $SkipServerBench) {
        $script:Result.serverApi = Measure-BenchServerApi
    }
    else {
        Add-BenchWarning 'server API latency stage skipped (-SkipServerBench)'
    }

    $script:Result.artifacts = [ordered]@{
        runDirectory      = $script:RunDirectory
        resultsJson       = Join-Path $script:RunDirectory 'benchmark-results.json'
        resultsMarkdown   = Join-Path $script:RunDirectory 'benchmark-results.md'
        logDirectory      = Join-Path $script:RunDirectory 'logs'
        explainDirectory  = Join-Path $script:RunDirectory 'explain'
    }
    Write-BenchJson -Path $script:Result.artifacts.resultsJson
    Write-BenchMarkdown -Path $script:Result.artifacts.resultsMarkdown
    $script:Result.success = $true
    Write-OpsStage 'benchmark result'
    Write-OpsLog "results JSON:  $($script:Result.artifacts.resultsJson)"
    Write-OpsLog "results MD:    $($script:Result.artifacts.resultsMarkdown)"
    Write-OpsLog 'benchmark: OK'
}

$totalStopwatch = [System.Diagnostics.Stopwatch]::StartNew()
$exitCode = 0
try {
    Invoke-BenchmarkMain
}
catch {
    $exitCode = 1
    Write-OpsError ('benchmark failed: ' + $_.Exception.Message)
    if ($null -ne $script:Result) {
        $script:Result.success = $false
        $script:Result.failure = $_.Exception.Message
    }
}
finally {
    Stop-BenchServer
    if (-not $SkipRestoreCleanup) { Remove-BenchScratchDatabase }
    if (-not $SkipBackupCleanup -and $script:BackupDirectory -and (Test-Path -LiteralPath $script:BackupDirectory)) {
        Remove-Item -LiteralPath $script:BackupDirectory -Recurse -Force -ErrorAction SilentlyContinue
    }
    if (-not $SkipTenantExportCleanup -and $script:TenantExportDirectory -and (Test-Path -LiteralPath $script:TenantExportDirectory)) {
        Remove-Item -LiteralPath $script:TenantExportDirectory -Recurse -Force -ErrorAction SilentlyContinue
    }
    $totalStopwatch.Stop()
    if ($null -ne $script:Result) {
        $script:Result.durationSeconds = [math]::Round($totalStopwatch.Elapsed.TotalSeconds, 1)
        $script:Result.cleanup = [ordered]@{
            restoreDatabaseDropped = $script:RestoreDatabase -ne $Database -and -not $SkipRestoreCleanup
            backupDirectoryRemoved = -not $SkipBackupCleanup
            tenantExportRemoved    = -not $SkipTenantExportCleanup
        }
        try {
            $runDirectoryCreated = ($script:RunDirectory -and (Test-Path -LiteralPath $script:RunDirectory -PathType Container))
            if ($runDirectoryCreated -and $null -eq $script:Result.artifacts) {
                $script:Result.artifacts = [ordered]@{
                    runDirectory     = $script:RunDirectory
                    resultsJson      = Join-Path $script:RunDirectory 'benchmark-results.json'
                    resultsMarkdown  = Join-Path $script:RunDirectory 'benchmark-results.md'
                    logDirectory     = Join-Path $script:RunDirectory 'logs'
                    explainDirectory = Join-Path $script:RunDirectory 'explain'
                }
            }
            if ($runDirectoryCreated) {
                Write-BenchJson -Path $script:Result.artifacts.resultsJson
                Write-BenchMarkdown -Path $script:Result.artifacts.resultsMarkdown
                Write-OpsLog ''
                Write-OpsLog ("total benchmark wall time: " + $totalStopwatch.Elapsed.TotalSeconds.ToString('0.0') + ' s')
                Write-OpsLog "results: $($script:Result.artifacts.resultsMarkdown)"
            }
            else {
                Write-OpsLog ("total benchmark wall time: " + $totalStopwatch.Elapsed.TotalSeconds.ToString('0.0') + ' s')
            }
        }
        catch {
            Write-OpsWarn ('could not write the final results files: ' + $_.Exception.Message)
        }
    }
}
exit $exitCode
