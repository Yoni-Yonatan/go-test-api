@echo off
setlocal
cd /d "%~dp0"

set "QUIET="
if /i "%~1"=="/quiet" set "QUIET=1"

if not defined QUIET echo Stopping Chapa server instances launched from "%~dp0" ...

rem server.exe is detached from any console, so it cannot be stopped with
rem Ctrl+C. Kill only processes whose executable lives in this project folder,
rem so an unrelated server.exe elsewhere on the machine is left alone.
powershell -NoProfile -ExecutionPolicy Bypass -Command "$dir = '%~dp0'; $procs = @(Get-Process -Name server,server_gui -ErrorAction SilentlyContinue | Where-Object { $_.Path -and $_.Path.StartsWith($dir, [System.StringComparison]::OrdinalIgnoreCase) }); if ($procs.Count -eq 0) { Write-Host 'Nothing was running from this folder.' } else { foreach ($p in $procs) { Write-Host ('  stopping PID ' + $p.Id + '  ' + $p.Path); Stop-Process -Id $p.Id -Force -ErrorAction SilentlyContinue }; Write-Host ('Stopped ' + $procs.Count + ' process(es).') }"

if not defined QUIET pause
endlocal
