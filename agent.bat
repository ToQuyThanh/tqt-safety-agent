@echo off
rem Windows entry point for agent.ps1 (no execution policy change needed).
rem Usage: agent.bat run "<prompt>" [--workspace DIR] [--input PATH] [--profile P] [--policy P] [--model M]
rem        agent.bat status|logs <task-id>    agent.bat config    agent.bat shell
setlocal
cd /d "%~dp0"

where pwsh >nul 2>nul
if %ERRORLEVEL%==0 (
    pwsh -NoProfile -ExecutionPolicy Bypass -File "%~dp0agent.ps1" %*
) else (
    powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0agent.ps1" %*
)
exit /b %ERRORLEVEL%
