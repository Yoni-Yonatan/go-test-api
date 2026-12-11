param(
    [Parameter(Mandatory = $true)][string]$DatabaseUrl,
    [string]$BackupDir = ".\backups",
    [string]$PgBinDir = "C:\Program Files\PostgreSQL\18\bin"
)

$ErrorActionPreference = "Stop"
New-Item -ItemType Directory -Force -Path $BackupDir | Out-Null
$ts = (Get-Date).ToUniversalTime().ToString("yyyyMMddTHHmmssZ")
$dumpPath = Join-Path $BackupDir "payments_$ts.dump"

& (Join-Path $PgBinDir "pg_dump.exe") --format=custom --no-owner --no-privileges --dbname="$DatabaseUrl" --file="$dumpPath"
if ($LASTEXITCODE -ne 0) { throw "pg_dump failed with exit code $LASTEXITCODE" }

$hash = (Get-FileHash -Algorithm SHA256 -Path $dumpPath).Hash.ToLowerInvariant()
Set-Content -Path "$dumpPath.sha256" -Value "$hash  $(Split-Path -Leaf $dumpPath)"
Write-Output "Backup created: $dumpPath (SHA256: $hash)"
