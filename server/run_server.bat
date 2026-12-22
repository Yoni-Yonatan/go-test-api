@echo off
setlocal
cd /d "%~dp0"

echo ============================================================
echo  Chapa Payment Server  -  http://localhost:8080
echo ------------------------------------------------------------
echo  server.exe is a GUI-subsystem build: this machine's Smart
echo  App Control policy blocks newly built executables, and this
echo  already-approved one only exists as a GUI binary. Windows
echo  gives a GUI process no console, which is why it used to
echo  start silently. It is launched here with its output
echo  redirected into server.log, and this window streams it.
echo.
echo  Full log file:  %~dp0server.log
echo  Stop server:    stop_server.bat   (or just close this window)
echo ============================================================
echo.

rem A leftover instance holds port 8080 and the new process would fail with
rem "address already in use" - a failure that used to be completely invisible.
call ".\stop_server.bat" /quiet

echo.>> "server.log"
echo ===== server start %DATE% %TIME% =====>> "server.log"

rem Bare names are deliberately avoided: with NoDefaultCurrentDirectoryInExePath
rem set (as Git Bash does), cmd.exe would not look for these in the current
rem directory.
rem
rem The server must be backgrounded through "start": cmd.exe WAITS for a
rem process whose output it has redirected - even a GUI-subsystem one - so
rem running it in the foreground here would block this script forever and the
rem log stream below would never be reached. The child cmd owns the
rem redirection, and server.exe inherits that handle, so the log keeps being
rem written for as long as the server runs.
start "" /b cmd /c ".\server.exe >> server.log 2>&1"

powershell -NoProfile -ExecutionPolicy Bypass -Command "$log = Join-Path $PWD 'server.log'; for ($i = 0; $i -lt 50; $i++) { if ((Test-Path -LiteralPath $log) -and ((Get-Item -LiteralPath $log).Length -gt 0)) { break }; Start-Sleep -Milliseconds 100 }; $r = $null; try { $r = Invoke-WebRequest -Uri 'http://localhost:8080/health' -UseBasicParsing -TimeoutSec 3 } catch { }; if ($r) { Write-Host ('Server is up: ' + $r.Content) } else { Write-Host 'Server did NOT answer on http://localhost:8080 - see the log below.' }"

echo.
echo --- live server log (Ctrl+C stops watching; stops the whole session) ---
powershell -NoProfile -ExecutionPolicy Bypass -Command "Get-Content -LiteralPath (Join-Path $PWD 'server.log') -Wait"

echo.
echo Stopping the server...
call ".\stop_server.bat" /quiet
echo Done. Closing this window is safe.
pause
endlocal
