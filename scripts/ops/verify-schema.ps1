#Requires -Version 5.1
<#
.SYNOPSIS
Verifies the AegisFlow PostgreSQL schema after a migration, restore or import.

.DESCRIPTION
Runs read-only checks against one database and reports each result. The checks
are version-aware: the v19 (multi-tenant isolation) baseline is always checked
for schema >= 19, and the v21-v26 objects are added when the verified version is
new enough:

  * schema_migrations exists, is contiguous from 1 and (optionally) matches
    -ExpectedVersion;
  * v19 baseline (schema >= 19):
    - tenants exists and holds at least one row;
    - all 24 schema-v19 tables exist;
    - the 14 business tables have a NOT NULL tenant_id text column and a
      foreign key to tenants(id);
    - auth_users/auth_sessions/auth_audit have a NOT NULL tenant_id foreign key
      (oidc_login_states keeps its nullable FK);
    - 5 representative tenant-scoped unique indexes exist and are unique;
    - row counts for every table are printed as a summary;
  * v21-v24 structures (schema >= 24):
    - project_repo_credentials, project_build_stages, build_stages,
      project_artifact_paths and build_artifacts exist with their key columns,
      primary keys, ON DELETE CASCADE foreign keys, UNIQUE/CHECK constraints;
    - deployments has the artifact_id/name/path/size/sha256 columns, the
      artifact_id foreign key with ON DELETE SET NULL, and the partial
      deployments_artifact_idx; build_artifacts_build_idx exists;
  * v25 structure (schema >= 25):
    - project_repo_credentials.repo_url is NOT NULL text;
  * v26 structure (schema >= 26):
    - project_cache_paths exists with its NOT NULL text/integer columns,
      primary key (project_id, position) and ON DELETE CASCADE project foreign
      key.

Exit codes:
  0  every applicable check passed and the v21-v24 structures were verified
     (verified version >= 24); when the version is also >= 25/>= 26 the v25
     column / v26 table are checked. Omit -ExpectedVersion to verify whatever
     version the database is at, or pass -ExpectedVersion 26 to gate the current
     release;
  1  at least one check failed (script errors exit 1 as well), including an
     -ExpectedVersion newer than the detected schema version;
  2  skipped / only partially verified: the database (or -ExpectedVersion) is
     older than v19, or the verified version is 19-23 and only the v19 baseline
     was checked. The v21-v26 tables/columns were NOT verified; this is not a
     database failure but it is not the current-release gate either.

A v18 baseline uses the psql checks documented in scripts/ops/README.md; a
database whose detected version is older than a requested -ExpectedVersion FAILS
(exit 1) instead of being skipped.

The script never writes to the database and never prints credentials.

.PARAMETER Database
Database to verify (required).

.PARAMETER ExpectedVersion
Optional migration version the database must be at (the current release schema is
v26). A value that does not match the detected version fails with exit code 1,
including a value newer than the detected version. A value below 24 restricts the
run to the v19 baseline (the v21-v24/v25/v26 checks are skipped) and, when it
still matches the detected version, the script exits with code 2 instead of
claiming the current-release structures were verified. A value below 19 makes the
script skip with exit code 2. Omit to accept any contiguous version and verify
the structures the database's own version should have.

.EXAMPLE
$env:PGPASSWORD = Get-Content C:\secrets\pg.txt
powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/ops/verify-schema.ps1 `
  -Database aegisflow_restore_drill -Host db.internal -Port 5432 -User aegis_backup -ExpectedVersion 26
#>
[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)] [string] $Database,

    [Alias('Host')] [string] $DatabaseHost = '127.0.0.1',

    [ValidateRange(1, 65535)] [int] $Port = 5433,

    [string] $User = 'postgres',

    [int] $ExpectedVersion = 0,

    [string] $PsqlPath,

    [string] $SslMode
)

$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'ops-common.ps1')

$script:Failures = New-Object System.Collections.Generic.List[string]
$script:PassCount = 0
$script:CheckCount = 0
$script:Skipped = $false

# First schema version whose structure this script describes. Older databases
# (v18 baseline) are skipped with exit code 2 instead of reporting a long list of
# [FAIL] lines for columns/indexes that can only exist after v19.
$script:MinimumSupportedVersion = 19
# Version that introduced the complete v21-v24 table/column set: v21 adds
# project_repo_credentials, v22 adds project_build_stages/build_stages and v23
# adds project_artifact_paths/build_artifacts; v24 adds the deployments artifact
# snapshot columns, the FK and the partial index. Below v24 the script only
# checks the v19 baseline and says so explicitly.
$script:V21To24CheckVersion = 24
# Version that added project_repo_credentials.repo_url (security fix F1 / v25).
$script:V25CheckVersion = 25
# Version that added project_cache_paths (build-cache batch 2 / v26).
$script:V26CheckVersion = 26
$script:V21To24Tables = @(
    'project_repo_credentials', 'project_build_stages', 'build_stages',
    'project_artifact_paths', 'build_artifacts'
)

function Add-CheckResult {
    param([bool] $Ok, [string] $Message)
    $script:CheckCount++
    if ($Ok) {
        $script:PassCount++
        Write-OpsLog ('[PASS] ' + $Message)
    }
    else {
        $script:Failures.Add($Message)
        Write-OpsLog ('[FAIL] ' + $Message)
    }
}

function Get-QueryLines {
    param([string] $Sql)
    return @(Invoke-OpsPsqlQuery -PsqlPath $script:Psql -Database $Database -DatabaseHost $DatabaseHost -Port $Port -UserName $User -Sql $Sql)
}

# Structural checks for schema v21-v24 (tables, columns, primary keys, unique
# constraints, foreign keys, indexes and CHECK constraints). Called only when the
# verified schema version is >= 24, after the v19 baseline checks.
function Invoke-V21To24Checks {
    param([string[]] $PresentTables)

    Write-OpsStage 'v21-v24 structures'
    Write-OpsLog 'verifying the tables/columns/keys added by migrations v21-v24'

    # --- tables ------------------------------------------------------------
    foreach ($table in $script:V21To24Tables) {
        Add-CheckResult -Ok ($PresentTables -contains $table) -Message ("schema-v21-v24 table '" + $table + "' exists")
    }

    # --- columns -----------------------------------------------------------
    $expectedColumns = @(
        [pscustomobject]@{ Table = 'project_repo_credentials'; Column = 'project_id'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'project_repo_credentials'; Column = 'kind'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'project_repo_credentials'; Column = 'username'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'project_repo_credentials'; Column = 'ciphertext'; Nullable = 'NO'; DataType = 'bytea' },
        [pscustomobject]@{ Table = 'project_repo_credentials'; Column = 'key_version'; Nullable = 'NO'; DataType = 'integer' },
        [pscustomobject]@{ Table = 'project_repo_credentials'; Column = 'created_by'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'project_repo_credentials'; Column = 'updated_by'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'project_repo_credentials'; Column = 'created_at'; Nullable = 'NO'; DataType = 'bigint' },
        [pscustomobject]@{ Table = 'project_repo_credentials'; Column = 'updated_at'; Nullable = 'NO'; DataType = 'bigint' },
        [pscustomobject]@{ Table = 'project_build_stages'; Column = 'project_id'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'project_build_stages'; Column = 'position'; Nullable = 'NO'; DataType = 'integer' },
        [pscustomobject]@{ Table = 'project_build_stages'; Column = 'name'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'project_build_stages'; Column = 'command'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'build_stages'; Column = 'build_id'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'build_stages'; Column = 'position'; Nullable = 'NO'; DataType = 'integer' },
        [pscustomobject]@{ Table = 'build_stages'; Column = 'name'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'build_stages'; Column = 'command'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'build_stages'; Column = 'status'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'build_stages'; Column = 'started_at'; Nullable = 'YES'; DataType = 'bigint' },
        [pscustomobject]@{ Table = 'build_stages'; Column = 'finished_at'; Nullable = 'YES'; DataType = 'bigint' },
        [pscustomobject]@{ Table = 'build_stages'; Column = 'exit_code'; Nullable = 'YES'; DataType = 'integer' },
        [pscustomobject]@{ Table = 'project_artifact_paths'; Column = 'project_id'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'project_artifact_paths'; Column = 'position'; Nullable = 'NO'; DataType = 'integer' },
        [pscustomobject]@{ Table = 'project_artifact_paths'; Column = 'path'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'build_artifacts'; Column = 'id'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'build_artifacts'; Column = 'build_id'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'build_artifacts'; Column = 'name'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'build_artifacts'; Column = 'path'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'build_artifacts'; Column = 'size'; Nullable = 'NO'; DataType = 'bigint' },
        [pscustomobject]@{ Table = 'build_artifacts'; Column = 'sha256'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'build_artifacts'; Column = 'storage_key'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'build_artifacts'; Column = 'created_at'; Nullable = 'NO'; DataType = 'bigint' },
        [pscustomobject]@{ Table = 'deployments'; Column = 'artifact_id'; Nullable = 'YES'; DataType = 'text' },
        [pscustomobject]@{ Table = 'deployments'; Column = 'artifact_name'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'deployments'; Column = 'artifact_path'; Nullable = 'NO'; DataType = 'text' },
        [pscustomobject]@{ Table = 'deployments'; Column = 'artifact_size'; Nullable = 'NO'; DataType = 'bigint' },
        [pscustomobject]@{ Table = 'deployments'; Column = 'artifact_sha256'; Nullable = 'NO'; DataType = 'text' }
    )
    $columnLines = @(Get-QueryLines -Sql "SELECT table_name || '|' || column_name || '|' || is_nullable || '|' || data_type FROM information_schema.columns WHERE table_schema = 'public' AND table_name IN ('project_repo_credentials','project_build_stages','build_stages','project_artifact_paths','build_artifacts','deployments') ORDER BY table_name, ordinal_position")
    $columnInfo = @{}
    foreach ($line in $columnLines) {
        if ($line -match '^([a-z][a-z0-9_]*)\|([a-z][a-z0-9_]*)\|(YES|NO)\|([a-z0-9 ]+)$') {
            $columnInfo[$matches[1] + '.' + $matches[2]] = [pscustomobject]@{
                Nullable = $matches[3]
                DataType = $matches[4]
            }
        }
    }
    foreach ($expected in $expectedColumns) {
        $key = $expected.Table + '.' + $expected.Column
        $ok = $false
        $actual = ' column is missing'
        if ($columnInfo.ContainsKey($key)) {
            $info = $columnInfo[$key]
            $ok = ($info.Nullable -eq $expected.Nullable -and $info.DataType -eq $expected.DataType)
            $actual = ' actual: nullable=' + $info.Nullable + ' type=' + $info.DataType
        }
        $expectation = if ($expected.Nullable -eq 'NO') { 'NOT NULL ' } else { 'nullable ' }
        Add-CheckResult -Ok $ok -Message ("schema-v21-v24 column " + $key + ' is ' + $expectation + $expected.DataType + $(if (-not $ok) { ';' + $actual } else { '' }))
    }

    # --- primary keys and unique constraints -------------------------------
    $constraintSql = @'
SELECT t.relname || '|' || c.contype::text || '|' || string_agg(a.attname, ',' ORDER BY k.ord)
FROM pg_constraint c
JOIN pg_class t ON t.oid = c.conrelid
JOIN pg_namespace n ON n.oid = t.relnamespace
JOIN LATERAL unnest(c.conkey) WITH ORDINALITY AS k(attnum, ord) ON true
JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.attnum
WHERE n.nspname = 'public' AND c.contype IN ('p','u')
  AND t.relname IN ('project_repo_credentials','project_build_stages','build_stages','project_artifact_paths','build_artifacts')
GROUP BY t.relname, c.conname, c.contype
ORDER BY t.relname, c.contype, c.conname
'@
    $constraintInfo = @{}
    foreach ($line in @(Get-QueryLines -Sql $constraintSql)) {
        if ($line -match '^([a-z][a-z0-9_]*)\|([pu])\|([a-z][a-z0-9_,]*)$') {
            $constraintInfo[$matches[1] + '|' + $matches[2] + '|' + $matches[3]] = $true
        }
    }
    $expectedConstraints = @(
        [pscustomobject]@{ Table = 'project_repo_credentials'; Kind = 'p'; Columns = 'project_id'; Description = 'primary key (project_id)' },
        [pscustomobject]@{ Table = 'project_build_stages'; Kind = 'p'; Columns = 'project_id,position'; Description = 'primary key (project_id, position)' },
        [pscustomobject]@{ Table = 'build_stages'; Kind = 'p'; Columns = 'build_id,position'; Description = 'primary key (build_id, position)' },
        [pscustomobject]@{ Table = 'project_artifact_paths'; Kind = 'p'; Columns = 'project_id,position'; Description = 'primary key (project_id, position)' },
        [pscustomobject]@{ Table = 'build_artifacts'; Kind = 'p'; Columns = 'id'; Description = 'primary key (id)' },
        [pscustomobject]@{ Table = 'build_artifacts'; Kind = 'u'; Columns = 'build_id,path'; Description = 'unique constraint (build_id, path)' }
    )
    foreach ($expected in $expectedConstraints) {
        $key = $expected.Table + '|' + $expected.Kind + '|' + $expected.Columns
        Add-CheckResult -Ok $constraintInfo.ContainsKey($key) -Message ("schema-v21-v24 table '" + $expected.Table + "' has " + $expected.Description)
    }

    # --- foreign keys ------------------------------------------------------
    $foreignKeySql = @'
SELECT t.relname || '|' || a.attname || '|' || r.relname || '|' || ra.attname || '|' || c.confdeltype::text
FROM pg_constraint c
JOIN pg_class t ON t.oid = c.conrelid
JOIN pg_namespace n ON n.oid = t.relnamespace
JOIN LATERAL unnest(c.conkey) WITH ORDINALITY AS k(attnum, ord) ON true
JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.attnum
JOIN pg_class r ON r.oid = c.confrelid
JOIN pg_namespace rn ON rn.oid = r.relnamespace
JOIN LATERAL unnest(c.confkey) WITH ORDINALITY AS rk(attnum, ord) ON rk.ord = k.ord
JOIN pg_attribute ra ON ra.attrelid = c.confrelid AND ra.attnum = rk.attnum
WHERE n.nspname = 'public' AND c.contype = 'f'
  AND t.relname IN ('project_repo_credentials','project_build_stages','build_stages','project_artifact_paths','build_artifacts','deployments')
ORDER BY t.relname, c.conname
'@
    $foreignKeyInfo = @{}
    foreach ($line in @(Get-QueryLines -Sql $foreignKeySql)) {
        if ($line -match '^([a-z][a-z0-9_]*)\|([a-z][a-z0-9_]*)\|([a-z][a-z0-9_]*)\|([a-z][a-z0-9_]*)\|([canr])$') {
            $foreignKeyInfo[$matches[1] + '|' + $matches[2] + '|' + $matches[3] + '|' + $matches[4]] = $matches[5]
        }
    }
    $expectedForeignKeys = @(
        [pscustomobject]@{ Table = 'project_repo_credentials'; Column = 'project_id'; RefTable = 'projects'; RefColumn = 'id'; Action = 'c'; Description = 'project_id -> projects(id) ON DELETE CASCADE' },
        [pscustomobject]@{ Table = 'project_build_stages'; Column = 'project_id'; RefTable = 'projects'; RefColumn = 'id'; Action = 'c'; Description = 'project_id -> projects(id) ON DELETE CASCADE' },
        [pscustomobject]@{ Table = 'build_stages'; Column = 'build_id'; RefTable = 'builds'; RefColumn = 'id'; Action = 'c'; Description = 'build_id -> builds(id) ON DELETE CASCADE' },
        [pscustomobject]@{ Table = 'project_artifact_paths'; Column = 'project_id'; RefTable = 'projects'; RefColumn = 'id'; Action = 'c'; Description = 'project_id -> projects(id) ON DELETE CASCADE' },
        [pscustomobject]@{ Table = 'build_artifacts'; Column = 'build_id'; RefTable = 'builds'; RefColumn = 'id'; Action = 'c'; Description = 'build_id -> builds(id) ON DELETE CASCADE' },
        [pscustomobject]@{ Table = 'deployments'; Column = 'artifact_id'; RefTable = 'build_artifacts'; RefColumn = 'id'; Action = 'n'; Description = 'artifact_id -> build_artifacts(id) ON DELETE SET NULL' }
    )
    foreach ($expected in $expectedForeignKeys) {
        $key = $expected.Table + '|' + $expected.Column + '|' + $expected.RefTable + '|' + $expected.RefColumn
        $ok = ($foreignKeyInfo.ContainsKey($key) -and $foreignKeyInfo[$key] -eq $expected.Action)
        Add-CheckResult -Ok $ok -Message ("schema-v21-v24 foreign key " + $expected.Description + " exists")
    }

    # --- indexes -----------------------------------------------------------
    $indexSql = @'
SELECT i.relname || '|' || t.relname || '|' || ix.indisunique::text || '|' ||
       COALESCE(pg_get_expr(ix.indpred, ix.indrelid), '') || '|' ||
       pg_get_indexdef(ix.indexrelid)
FROM pg_index ix
JOIN pg_class i ON i.oid = ix.indexrelid
JOIN pg_class t ON t.oid = ix.indrelid
JOIN pg_namespace n ON n.oid = t.relnamespace
WHERE n.nspname = 'public'
  AND i.relname IN ('build_artifacts_build_idx','deployments_artifact_idx')
'@
    $indexInfo = @{}
    foreach ($line in @(Get-QueryLines -Sql $indexSql)) {
        $parts = @($line.Split('|'))
        if ($parts.Count -ge 5) {
            $definition = ($parts[4..($parts.Count - 1)] -join '|')
            $indexInfo[$parts[0]] = [pscustomobject]@{
                Table      = $parts[1]
                Unique     = ($parts[2] -eq 'true')
                Predicate  = $parts[3]
                Definition = $definition
            }
        }
    }
    $buildArtifactsIndexOk = $false
    if ($indexInfo.ContainsKey('build_artifacts_build_idx')) {
        $index = $indexInfo['build_artifacts_build_idx']
        $buildArtifactsIndexOk = (-not $index.Unique -and $index.Table -eq 'build_artifacts' -and $index.Definition -match '\(build_id, created_at, id\)')
    }
    Add-CheckResult -Ok $buildArtifactsIndexOk -Message "schema-v21-v24 index 'build_artifacts_build_idx' exists on build_artifacts(build_id, created_at, id)"
    $artifactIndexOk = $false
    if ($indexInfo.ContainsKey('deployments_artifact_idx')) {
        $index = $indexInfo['deployments_artifact_idx']
        $artifactIndexOk = (-not $index.Unique -and $index.Table -eq 'deployments' -and $index.Predicate -match 'artifact_id IS NOT NULL')
    }
    Add-CheckResult -Ok $artifactIndexOk -Message "schema-v21-v24 partial index 'deployments_artifact_idx' exists on deployments(artifact_id) WHERE artifact_id IS NOT NULL"

    # --- CHECK constraints -------------------------------------------------
    $checkSql = @'
SELECT t.relname || '|' || c.conname || '|' || pg_get_constraintdef(c.oid)
FROM pg_constraint c
JOIN pg_class t ON t.oid = c.conrelid
JOIN pg_namespace n ON n.oid = t.relnamespace
WHERE n.nspname = 'public' AND c.contype = 'c'
  AND t.relname IN ('project_repo_credentials','build_stages')
ORDER BY t.relname, c.conname
'@
    $checkDefinitions = @{}
    foreach ($line in @(Get-QueryLines -Sql $checkSql)) {
        if ($line -match '^([a-z][a-z0-9_]*)\|([a-z0-9_]+)\|(.*)$') {
            $table = $matches[1]
            if (-not $checkDefinitions.ContainsKey($table)) {
                $checkDefinitions[$table] = New-Object System.Collections.Generic.List[string]
            }
            $checkDefinitions[$table].Add($matches[3])
        }
    }
    $kindCheckOk = $false
    if ($checkDefinitions.ContainsKey('project_repo_credentials')) {
        foreach ($definition in $checkDefinitions['project_repo_credentials']) {
            if ($definition -match 'kind.*https_token') { $kindCheckOk = $true; break }
        }
    }
    Add-CheckResult -Ok $kindCheckOk -Message "schema-v21-v24 CHECK constraint project_repo_credentials.kind allows only 'https_token'"
    $statusCheckOk = $false
    if ($checkDefinitions.ContainsKey('build_stages')) {
        foreach ($definition in $checkDefinitions['build_stages']) {
            if ($definition -notmatch 'status') { continue }
            $missingStatuses = @()
            foreach ($status in @('queued', 'running', 'succeeded', 'failed', 'cancelled', 'skipped')) {
                if ($definition -notmatch ("'" + $status + "'")) { $missingStatuses += $status }
            }
            if ($missingStatuses.Count -eq 0) { $statusCheckOk = $true; break }
        }
    }
    Add-CheckResult -Ok $statusCheckOk -Message "schema-v21-v24 CHECK constraint build_stages.status allows queued/running/succeeded/failed/cancelled/skipped"
}

# Structural check for schema v25: the repository credential URL binding added by
# the security fix (F1). Called only when the verified schema version is >= 25.
function Invoke-V25Checks {
    Write-OpsStage 'v25 structures'
    Write-OpsLog 'verifying the column added by migration v25'
    $lines = @(Get-QueryLines -Sql "SELECT is_nullable || '|' || data_type FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'project_repo_credentials' AND column_name = 'repo_url'")
    $ok = ($lines.Count -eq 1 -and $lines[0] -eq 'NO|text')
    $actual = '; project_repo_credentials.repo_url is missing'
    if ($lines.Count -eq 1 -and -not $ok) { $actual = '; actual: ' + $lines[0] }
    Add-CheckResult -Ok $ok -Message ("schema-v25 column project_repo_credentials.repo_url is NOT NULL text" + $(if (-not $ok) { $actual } else { '' }))
}

# Structural check for schema v26: the per-project build-cache glob table added
# by the build-cache batch (project_cache_paths). Called only when the verified
# schema version is >= 26. The table is pure configuration; the cache itself is
# directory-only and is not part of the database schema.
function Invoke-V26Checks {
    Write-OpsStage 'v26 structures'
    Write-OpsLog 'verifying the table added by migration v26'
    $lines = @(Get-QueryLines -Sql "SELECT table_name || '|' || column_name || '|' || is_nullable || '|' || data_type FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'project_cache_paths' ORDER BY ordinal_position")
    $columns = @{}
    foreach ($line in $lines) {
        if ($line -match '^([a-z][a-z0-9_]*)\|([a-z][a-z0-9_]*)\|(YES|NO)\|([a-z0-9 ]+)$') {
            $columns[$matches[2]] = [pscustomobject]@{ Nullable = $matches[3]; DataType = $matches[4] }
        }
    }
    foreach ($expected in @(
        [pscustomobject]@{ Column = 'project_id'; DataType = 'text' },
        [pscustomobject]@{ Column = 'position'; DataType = 'integer' },
        [pscustomobject]@{ Column = 'path'; DataType = 'text' }
    )) {
        $ok = ($columns.ContainsKey($expected.Column) -and $columns[$expected.Column].Nullable -eq 'NO' -and $columns[$expected.Column].DataType -eq $expected.DataType)
        Add-CheckResult -Ok $ok -Message ("schema-v26 column project_cache_paths." + $expected.Column + ' is NOT NULL ' + $expected.DataType)
    }
    $constraintLines = @(Get-QueryLines -Sql "SELECT c.conname || '|' || c.contype::text || '|' || string_agg(a.attname, ',' ORDER BY k.ord) FROM pg_constraint c JOIN pg_class t ON t.oid = c.conrelid JOIN pg_namespace n ON n.oid = t.relnamespace JOIN LATERAL unnest(c.conkey) WITH ORDINALITY AS k(attnum, ord) ON true JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.attnum WHERE n.nspname = 'public' AND t.relname = 'project_cache_paths' AND c.contype IN ('p','u') GROUP BY c.conname, c.contype")
    $primaryKeyOk = $false
    foreach ($line in $constraintLines) {
        if ($line -match '^[a-z0-9_]+\|p\|project_id,position$') { $primaryKeyOk = $true }
    }
    Add-CheckResult -Ok $primaryKeyOk -Message 'schema-v26 primary key project_cache_paths(project_id, position)'
    $foreignKeyLines = @(Get-QueryLines -Sql "SELECT a.attname || '|' || r.relname || '|' || ra.attname || '|' || c.confdeltype::text FROM pg_constraint c JOIN pg_class t ON t.oid = c.conrelid JOIN pg_namespace n ON n.oid = t.relnamespace JOIN LATERAL unnest(c.conkey) WITH ORDINALITY AS k(attnum, ord) ON true JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.attnum JOIN pg_class r ON r.oid = c.confrelid JOIN LATERAL unnest(c.confkey) WITH ORDINALITY AS rk(attnum, ord) ON rk.ord = k.ord JOIN pg_attribute ra ON ra.attrelid = c.confrelid AND ra.attnum = rk.attnum WHERE n.nspname = 'public' AND t.relname = 'project_cache_paths' AND c.contype = 'f'")
    $foreignKeyOk = ($foreignKeyLines.Count -eq 1 -and $foreignKeyLines[0] -eq 'project_id|projects|id|c')
    Add-CheckResult -Ok $foreignKeyOk -Message 'schema-v26 foreign key project_cache_paths.project_id -> projects(id) ON DELETE CASCADE'
}

function Invoke-VerifyMain {
    Assert-OpsDatabaseName -Name $Database -ParameterName 'Database'
    Assert-OpsConnectionSettings -DatabaseHost $DatabaseHost -Port $Port -UserName $User
    Set-OpsPgEnvironment -SslMode $SslMode -AppName 'aegisflow-verify-schema'

    $script:Psql = Resolve-OpsTool -ToolName 'psql' -ExplicitPath $PsqlPath -EnvironmentVariable 'AEGIS_PSQL_PATH'

    $businessTables = @(
        'projects', 'builds', 'deployment_targets', 'deployments', 'approvals', 'approval_notifications',
        'reviews', 'review_external_results', 'review_notifications', 'scans', 'security_events',
        'knowledge_docs', 'secrets', 'project_policies'
    )
    $requiredTables = @(
        'schema_migrations', 'tenants',
        'auth_users', 'auth_sessions', 'auth_refresh_tokens', 'auth_audit', 'oidc_login_states',
        'projects', 'project_members', 'builds', 'build_log_events',
        'deployment_targets', 'deployments', 'deployment_events',
        'approvals', 'approval_notifications',
        'reviews', 'review_external_results', 'review_notifications',
        'scans', 'security_events', 'knowledge_docs', 'secrets', 'project_policies'
    )
    $authOwnedTables = @('auth_users', 'auth_sessions', 'auth_audit')
    $expectedIndexes = @(
        [pscustomobject]@{ Name = 'projects_tenant_name_lower_idx'; Table = 'projects' },
        [pscustomobject]@{ Name = 'deployment_targets_tenant_name_lower_idx'; Table = 'deployment_targets' },
        [pscustomobject]@{ Name = 'secrets_tenant_name_key'; Table = 'secrets' },
        [pscustomobject]@{ Name = 'auth_users_tenant_username_lower_idx'; Table = 'auth_users' },
        [pscustomobject]@{ Name = 'reviews_project_number_idx'; Table = 'reviews' }
    )

    Write-OpsStage 'schema verification'
    Write-OpsLog "database: $Database host=${DatabaseHost}:$Port user=$User"
    Write-OpsLog "psql:     $($script:Psql) ($(Get-OpsToolVersion -ToolPath $script:Psql))"
    if ($ExpectedVersion -gt 0) { Write-OpsLog "expected schema version: $ExpectedVersion" }

    # --- migration ledger ---------------------------------------------------
    Write-OpsStage 'migration ledger'
    $ledgerExists = $false
    $ledgerLines = @(Get-QueryLines -Sql "SELECT COALESCE(to_regclass('public.schema_migrations')::text, '')")
    if ($ledgerLines.Count -eq 1 -and $ledgerLines[0] -eq 'schema_migrations') { $ledgerExists = $true }
    Add-CheckResult -Ok $ledgerExists -Message 'schema_migrations table exists'

    # --- version gate -------------------------------------------------------
    # The v19 baseline checks below describe schema v19. A v18 database (or an
    # explicit request below 19) is NOT a failure of the database: skip with exit
    # code 2 instead of emitting dozens of misleading [FAIL] lines for
    # columns/indexes that can only exist after v19.
    if ($ExpectedVersion -gt 0 -and $ExpectedVersion -lt $script:MinimumSupportedVersion) {
        Write-OpsLog '[SKIP] verify-schema supports schema >= 19; for a v18 baseline use the psql checks documented in scripts/ops/README.md'
        Write-OpsLog ("       reason: -ExpectedVersion $ExpectedVersion targets a schema older than v19, but these checks describe v19 columns, foreign keys and indexes")
        $script:Skipped = $true
        return
    }
    $schemaVersion = 0
    $ledgerRows = 0
    if ($ledgerExists) {
        $ledgerParts = @(Get-QueryLines -Sql 'SELECT COALESCE(MAX(version),0)::text || ''|'' || COUNT(*)::text || ''|'' || COALESCE(MIN(version),0)::text FROM schema_migrations')
        if ($ledgerParts.Count -eq 1 -and $ledgerParts[0] -match '^([0-9]+)\|([0-9]+)\|([0-9]+)$') {
            $schemaVersion = [int]$matches[1]
            $ledgerRows = [int]$matches[2]
            $ledgerMin = [int]$matches[3]
            if ($schemaVersion -ge 1 -and $schemaVersion -lt $script:MinimumSupportedVersion) {
                if ($ExpectedVersion -ge $script:MinimumSupportedVersion) {
                    # The operator asked for a newer schema than the database has:
                    # that is a failure, not a v18 baseline skip.
                    throw ("database schema version is $schemaVersion, older than the requested -ExpectedVersion $ExpectedVersion; start the matching server once to apply the migrations, then retry")
                }
                Write-OpsLog '[SKIP] verify-schema supports schema >= 19; for a v18 baseline use the psql checks documented in scripts/ops/README.md'
                Write-OpsLog ("       reason: detected schema version $schemaVersion; record the v18 baseline with psql (max version, tenants seed row, absent tenant_id columns) before upgrading")
                $script:Skipped = $true
                return
            }
            Add-CheckResult -Ok ($schemaVersion -ge 1) -Message ("schema_migrations has at least one applied migration (max version $schemaVersion)")
            Add-CheckResult -Ok ($ledgerRows -eq $schemaVersion -and $ledgerMin -eq 1) -Message ("schema_migrations is contiguous from 1 to $schemaVersion ($ledgerRows rows)")
            if ($ExpectedVersion -gt 0) {
                if ($ExpectedVersion -gt $schemaVersion -and $schemaVersion -gt 0) {
                    Add-CheckResult -Ok $false -Message ("database schema version is $schemaVersion, older than the requested -ExpectedVersion $ExpectedVersion (apply the migrations first)")
                }
                else {
                    Add-CheckResult -Ok ($schemaVersion -eq $ExpectedVersion) -Message ("schema version is $schemaVersion (expected $ExpectedVersion)")
                }
            }
        }
        else {
            Add-CheckResult -Ok $false -Message 'could not read schema_migrations max/count/min version'
        }
    }

    # --- structure branch selection ----------------------------------------
    # Check the structures the verified version should have. An explicit
    # -ExpectedVersion below the detected version caps the checks (the mismatch
    # itself fails above); a version below 24 only verifies the v19 baseline and
    # exits with code 2 after the checks, so a stale invocation cannot claim the
    # v21-v26 objects were verified.
    $checkVersion = $schemaVersion
    if ($ExpectedVersion -gt 0 -and $ExpectedVersion -lt $checkVersion) { $checkVersion = $ExpectedVersion }
    $verifyV21To24 = ($checkVersion -ge $script:V21To24CheckVersion)
    $verifyV25 = ($checkVersion -ge $script:V25CheckVersion)
    $verifyV26 = ($checkVersion -ge $script:V26CheckVersion)
    if ($checkVersion -gt 0) {
        $structureLabel = 'v19 baseline'
        if ($verifyV21To24) { $structureLabel += ' + v21-v24' }
        if ($verifyV25) { $structureLabel += ' + v25' }
        if ($verifyV26) { $structureLabel += ' + v26' }
        Write-OpsLog "structure checks: $structureLabel (verified schema version $checkVersion)"
    }

    # --- required tables ----------------------------------------------------
    Write-OpsStage 'tables'
    $presentTables = @(Get-QueryLines -Sql "SELECT table_name FROM information_schema.tables WHERE table_schema = 'public' ORDER BY table_name")
    $missingTables = @($requiredTables | Where-Object { $presentTables -notcontains $_ })
    Add-CheckResult -Ok ($missingTables.Count -eq 0) -Message ("all " + $requiredTables.Count + ' required schema-v19 tables exist' + $(if ($missingTables.Count -gt 0) { ': missing ' + ($missingTables -join ', ') } else { '' }))

    # --- tenant ownership columns ------------------------------------------
    Write-OpsStage 'tenant ownership columns'
    $columnLines = @(Get-QueryLines -Sql "SELECT table_name || '|' || is_nullable || '|' || data_type FROM information_schema.columns WHERE table_schema = 'public' AND column_name = 'tenant_id' ORDER BY table_name")
    $columnInfo = @{}
    foreach ($line in $columnLines) {
        if ($line -match '^([a-z][a-z0-9_]*)\|(YES|NO)\|([a-z ]+)$') {
            $columnInfo[$matches[1]] = [pscustomobject]@{ Nullable = $matches[2]; DataType = $matches[3] }
        }
    }
    foreach ($table in $businessTables) {
        if (-not $columnInfo.ContainsKey($table)) {
            Add-CheckResult -Ok $false -Message "business table '$table' has a tenant_id column"
        }
        else {
            $info = $columnInfo[$table]
            Add-CheckResult -Ok ($info.Nullable -eq 'NO' -and $info.DataType -eq 'text') -Message "business table '$table'.tenant_id is NOT NULL text"
        }
    }
    foreach ($table in $authOwnedTables) {
        if (-not $columnInfo.ContainsKey($table)) {
            Add-CheckResult -Ok $false -Message "auth table '$table' has a tenant_id column"
        }
        else {
            $info = $columnInfo[$table]
            Add-CheckResult -Ok ($info.Nullable -eq 'NO' -and $info.DataType -eq 'text') -Message "auth table '$table'.tenant_id is NOT NULL text"
        }
    }
    if ($columnInfo.ContainsKey('oidc_login_states')) {
        Add-CheckResult -Ok ($columnInfo['oidc_login_states'].DataType -eq 'text') -Message "oidc_login_states.tenant_id is text (nullable by design)"
    }
    else {
        Add-CheckResult -Ok $false -Message 'oidc_login_states has a tenant_id column'
    }

    # --- tenant foreign keys ------------------------------------------------
    Write-OpsStage 'tenant foreign keys'
    $fkLines = @(Get-QueryLines -Sql "SELECT DISTINCT cl.relname FROM pg_constraint c JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = ANY(c.conkey) JOIN pg_class cl ON cl.oid = c.conrelid JOIN pg_namespace n ON n.oid = cl.relnamespace JOIN pg_class ref ON ref.oid = c.confrelid JOIN pg_namespace rn ON rn.oid = ref.relnamespace WHERE c.contype = 'f' AND a.attname = 'tenant_id' AND n.nspname = 'public' AND ref.relname = 'tenants' AND rn.nspname = 'public' ORDER BY cl.relname")
    $fkTables = @($fkLines | Where-Object { $_ -match '^[a-z][a-z0-9_]*$' })
    foreach ($table in $businessTables) {
        Add-CheckResult -Ok ($fkTables -contains $table) -Message "business table '$table' has a foreign key tenant_id -> tenants(id)"
    }
    foreach ($table in @('auth_users', 'auth_sessions', 'auth_audit', 'oidc_login_states')) {
        Add-CheckResult -Ok ($fkTables -contains $table) -Message "auth table '$table' has a foreign key tenant_id -> tenants(id)"
    }

    # --- tenants table summary ---------------------------------------------
    Write-OpsStage 'tenants'
    if ($presentTables -contains 'tenants') {
        $tenantCountLines = @(Get-QueryLines -Sql 'SELECT count(*)::text FROM tenants')
        $tenantCount = -1
        if ($tenantCountLines.Count -eq 1) { $tenantCount = [int]$tenantCountLines[0] }
        Add-CheckResult -Ok ($tenantCount -ge 1) -Message "tenants table contains at least one tenant (found $tenantCount)"
        if ($tenantCount -ge 1) {
            $tenantLines = @(Get-QueryLines -Sql "SELECT t.slug || '|' || t.status || '|' || count(u.id)::text FROM tenants t LEFT JOIN auth_users u ON u.tenant_id = t.id GROUP BY t.id, t.slug, t.status ORDER BY t.slug")
            foreach ($line in $tenantLines) {
                if ($line -match '^([a-z0-9-]+)\|([a-z]+)\|([0-9]+)$') {
                    Write-OpsLog ("  tenant slug=" + $matches[1] + ' status=' + $matches[2] + ' users=' + $matches[3])
                }
            }
        }
    }
    else {
        Add-CheckResult -Ok $false -Message 'tenants table exists'
    }

    # --- representative unique indexes -------------------------------------
    Write-OpsStage 'unique indexes'
    $indexLines = @(Get-QueryLines -Sql "SELECT i.relname || '|' || t.relname || '|' || ix.indisunique::text FROM pg_index ix JOIN pg_class i ON i.oid = ix.indexrelid JOIN pg_class t ON t.oid = ix.indrelid JOIN pg_namespace n ON n.oid = t.relnamespace WHERE n.nspname = 'public' AND i.relname IN ('projects_tenant_name_lower_idx','deployment_targets_tenant_name_lower_idx','secrets_tenant_name_key','auth_users_tenant_username_lower_idx','reviews_project_number_idx')")
    $indexInfo = @{}
    foreach ($line in $indexLines) {
        if ($line -match '^([a-z0-9_]+)\|([a-z0-9_]+)\|(true|false)$') {
            $indexInfo[$matches[1]] = [pscustomobject]@{ Table = $matches[2]; Unique = ($matches[3] -eq 'true') }
        }
    }
    foreach ($expected in $expectedIndexes) {
        $ok = $false
        if ($indexInfo.ContainsKey($expected.Name)) {
            $info = $indexInfo[$expected.Name]
            $ok = ($info.Unique -and $info.Table -eq $expected.Table)
        }
        Add-CheckResult -Ok $ok -Message ("unique index '" + $expected.Name + "' exists on " + $expected.Table)
    }

    # --- v21-v26 structures ------------------------------------------------
    if ($verifyV21To24) {
        Invoke-V21To24Checks -PresentTables $presentTables
        if ($verifyV25) {
            Invoke-V25Checks
            if ($verifyV26) {
                Invoke-V26Checks
            }
            else {
                Write-OpsStage 'v26 structures'
                Write-OpsLog ("[SKIP] verified schema version $checkVersion is below v26: project_cache_paths was not checked")
                Write-OpsLog '       the current release schema is v26; pass -ExpectedVersion 26 to gate a current-release database'
            }
        }
        else {
            Write-OpsStage 'v25 structures'
            Write-OpsLog ("[SKIP] verified schema version $checkVersion is below v25: project_repo_credentials.repo_url was not checked")
            Write-OpsLog '       the current release schema is v26; pass -ExpectedVersion 26 to gate a current-release database'
        }
    }
    else {
        Write-OpsStage 'v21-v26 structures'
        Write-OpsLog ("[SKIP] verified schema version $checkVersion is below v24: only the v19 baseline structure was checked; v21-v26 tables/columns were NOT verified")
        Write-OpsLog '       the current release schema is v26; pass -ExpectedVersion 26 after the upgrade'
        $script:Skipped = $true
    }

    # --- row-count summary -------------------------------------------------
    Write-OpsStage 'row counts'
    if ($missingTables.Count -eq 0) {
        $countTables = @($requiredTables)
        if ($verifyV21To24) {
            foreach ($table in $script:V21To24Tables) {
                if ($presentTables -contains $table) { $countTables += $table }
            }
        }
        if ($verifyV26 -and $presentTables -contains 'project_cache_paths') { $countTables += 'project_cache_paths' }
        $countSelects = @()
        foreach ($table in $countTables) {
            if ($table -eq 'schema_migrations') { continue }
            $countSelects += "SELECT '$table|' || count(*)::text FROM $table"
        }
        $countLines = @(Get-QueryLines -Sql ($countSelects -join "`nUNION ALL`n"))
        $counts = @{}
        foreach ($line in $countLines) {
            if ($line -match '^([a-z_]+)\|([0-9]+)$') { $counts[$matches[1]] = [long]$matches[2] }
        }
        if ($counts.Count -ne $countSelects.Count) {
            Add-CheckResult -Ok $false -Message "read a row count for every table (got $($counts.Count) of $($countSelects.Count))"
        }
        else {
            Add-CheckResult -Ok $true -Message "read a row count for every table"
            foreach ($table in $countTables) {
                if ($counts.ContainsKey($table)) { Write-OpsLog ('  ' + $table.PadRight(30) + ' ' + ([string]$counts[$table]).PadLeft(10)) }
            }
            Write-OpsLog ('  ' + 'schema_migrations'.PadRight(30) + ' ' + ([string]$ledgerRows).PadLeft(10))
        }
    }

    # --- result ------------------------------------------------------------
    Write-OpsStage 'result'
    if ($script:Failures.Count -gt 0) {
        foreach ($failure in $script:Failures) { Write-OpsLog ('[FAIL] ' + $failure) }
        throw ("verify-schema found " + $script:Failures.Count + ' failed check(s); see [FAIL] lines above')
    }
    if ($script:Skipped) {
        Write-OpsLog ("checks passed: " + $script:PassCount + '/' + $script:CheckCount + ' (v19 baseline only)')
        if ($schemaVersion -gt 0) { Write-OpsLog "schema version: $schemaVersion" }
        Write-OpsLog 'verify-schema: PARTIAL (v19 baseline verified; v21-v26 structures were NOT verified)'
    }
    else {
        Write-OpsLog ("checks passed: " + $script:PassCount + '/' + $script:CheckCount)
        if ($schemaVersion -gt 0) { Write-OpsLog "schema version: $schemaVersion" }
        $structureLabel = 'v19 baseline'
        if ($verifyV21To24) { $structureLabel += ' + v21-v24' }
        if ($verifyV25) { $structureLabel += ' + v25' }
        if ($verifyV26) { $structureLabel += ' + v26' }
        Write-OpsLog ("verify-schema: OK (" + $structureLabel + ')')
    }
}

try {
    Invoke-VerifyMain
}
catch {
    Write-OpsError ('verify-schema failed: ' + $_.Exception.Message)
    exit 1
}
if ($script:Skipped) { exit 2 }
exit 0
