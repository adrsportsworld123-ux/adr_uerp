@echo off
rem ADR ERP - double-click to install. Asks for Administrator rights.
rem Unattended: Install.cmd -AnswerFile answers.json
powershell.exe -NoProfile -ExecutionPolicy Bypass -File "%~dp0install.ps1" %*
