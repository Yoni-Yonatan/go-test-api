@echo off
echo ========================================
echo Chapa Payment System - Quick Start
echo ========================================
echo.
echo This will start both Server and Client
echo.

echo Starting Server on port 8080...
start "Chapa Server" cmd /k "cd /d "%~dp0server" && .\run_server.bat"

timeout /t 3 /nobreak >nul

echo Starting Client on port 8081...
start "Chapa Client" cmd /k "cd /d "%~dp0client" && powershell -ExecutionPolicy Bypass -File client.ps1 create-with-merchant 500 USD order-123 http://localhost:8081/webhook"

echo.
echo Both services started!
echo Server: http://localhost:8080
echo   - logs stream live in the "Chapa Server" window
echo   - full log file: server\server.log
echo Client: http://localhost:8081
echo.
echo To stop the server: server\stop_server.bat
echo.
pause
