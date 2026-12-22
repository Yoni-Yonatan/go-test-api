@echo off
echo Starting Chapa Client...
echo.

cd /d "%~dp0"
powershell -ExecutionPolicy Bypass -File client.ps1 %*

pause