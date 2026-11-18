@echo off
rem Windows entry point for the agent CLI (bin\tqt-agent.exe, built by bootstrap.bat).
rem Usage: agent.bat help
setlocal
if not exist "%~dp0bin\tqt-agent.exe" (
    echo agent: %~dp0bin\tqt-agent.exe is missing; run bootstrap.bat first 1>&2
    exit /b 2
)
set "AGENT_ROOT=%~dp0."
set "AGENT_PROG=agent.bat"
"%~dp0bin\tqt-agent.exe" %*
exit /b %ERRORLEVEL%
