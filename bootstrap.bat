@echo off
rem Windows entry point: runs bootstrap.ps1 without changing the execution policy.
rem Usage: double-click, or run "bootstrap.bat" from cmd / PowerShell in the repo folder.
setlocal
cd /d "%~dp0"

where pwsh >nul 2>nul
if %ERRORLEVEL%==0 (
    pwsh -NoProfile -ExecutionPolicy Bypass -File "%~dp0bootstrap.ps1" %*
) else (
    powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0bootstrap.ps1" %*
)
set RC=%ERRORLEVEL%

rem Keep the window open when started by double-click from Explorer.
echo %CMDCMDLINE% | find /i "%~nx0" >nul && pause
exit /b %RC%
