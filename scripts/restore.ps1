param(
    [Parameter(Mandatory = $true)][string]$TargetDatabaseUrl,
    [Parameter(Mandatory = $true)][string]$DumpPath,
    [string]$PgBinDir = "C:\Program Files\PostgreSQL\18\bin"
)

$ErrorActionPreference = "Stop"
$shaFile = "$DumpPath.sha256"
if (Test-Path $shaFile) {
    $expected = ((Get-Content $shaFile -TotalCount 1) -split '\s+')[0].ToLowerInvariant()
    $actual = (Get-FileHash -Algorithm SHA256 -Path $DumpPath).Hash.ToLowerInvariant()
    if ($expected -ne $actual) {
        throw "Checksum mismatch for $DumpPath ($actual != $expected)"
    }
}

& (Join-Path $PgBinDir "pg_restore.exe") --clean --if-exists --no-owner --no-privileges --single-transaction --dbname="$TargetDatabaseUrl" "$DumpPath"
if ($LASTEXITCODE -ne 0) { throw "pg_restore failed with exit code $LASTEXITCODE" }
Write-Output "Database restore completed cleanly."
