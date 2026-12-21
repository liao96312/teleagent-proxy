@echo off
rem start-shim-go.cmd - start the Go shim (recommended: same Go version as the kernel).
rem
rem Default mode: session IDs are generated locally with the reverse-engineered algorithm
rem (no dependency on the running App). Set TA_REAL_SESSION=1 to also create real kernel
rem sessions (requires the App running + session.key).
rem Outbound path: the shim follows the App's current local relay by default
rem (llmBaseUrl in internal-debug.yaml). Set TA_RELAY=0 or TA_GATEWAY_URL=... to force direct.
setlocal
cd /d "%~dp0"

if not exist "teleagent-shim.exe" (
  echo [1/3] teleagent-shim.exe not found, building...
  call "%~dp0go\build.cmd"
  if errorlevel 1 exit /b 1
)

if "%TA_REAL_SESSION%"=="1" (
  set "PY=%USERPROFILE%\.local\share\TeleAgent\runtimes\python\python.exe"
  if not exist "%PY%" set "PY=python"
  echo [2/3] TA_REAL_SESSION=1 - fetching kernel local session key...
  "%PY%" "%~dp0get-session-key.py"
) else (
  echo [2/3] default mode: local synthetic session IDs, App not required.
)

echo [3/3] starting Go shim hidden; log goes to shim.log
powershell -NoProfile -Command "Start-Process -FilePath '%~dp0teleagent-shim.exe' -WorkingDirectory '%~dp0' -WindowStyle Hidden -RedirectStandardError '%~dp0shim.log'"
echo.
echo listening -^> http://127.0.0.1:8788/v1
echo models    -^> chat-pro / chat-lite / chat-flash
echo self test -^> curl http://127.0.0.1:8788/v1/models
echo log file  -^> %~dp0shim.log
echo debug     -^> set TA_DEBUG=1 before running this script for per-request scope logs
echo.
