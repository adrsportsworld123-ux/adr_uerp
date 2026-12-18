@echo off
rem ADR ERP - uninstall. Runs a copy of uninstall.ps1 from %TEMP%, so the
rem installation folder (this one) can be removed while it runs.
set "ERP_UNINSTALL=%TEMP%\adr-erp-uninstall-%RANDOM%.ps1"
copy /y "%~dp0uninstall.ps1" "%ERP_UNINSTALL%" >nul || (echo Could not copy uninstall.ps1 & pause & exit /b 1)
powershell.exe -NoProfile -ExecutionPolicy Bypass -File "%ERP_UNINSTALL%" -InstallDir "%~dp0." %*
