@echo off
setlocal
set "DIR=%~1"
if "%DIR%"=="" set "DIR=%~dp0"
if not exist "%DIR%\core\mihomo.exe" (
  echo [ERROR] mihomo.exe not found in "%DIR%\core"
  echo Drag the XEHN folder onto this .bat, or run:
  echo   diagnose-core.bat "G:\path\to\XEHN"
  pause
  exit /b 1
)

echo ===== XEHN core diagnostics =====
echo Folder: %DIR%
echo.
echo --- Windows ---
wmic os get Caption,Version,BuildNumber /value 2>nul
echo.
echo --- Core file ---
dir "%DIR%\core\mihomo.exe" | findstr /i "mihomo.exe"
certutil -hashfile "%DIR%\core\mihomo.exe" SHA256
echo.
echo --- mihomo -v ---
"%DIR%\core\mihomo.exe" -v
echo ExitCode=%ERRORLEVEL%
echo.
echo --- Antivirus ---
wmic /namespace:\\root\SecurityCenter2 path AntiVirusProduct get displayName,productState /value 2>nul
echo.
echo --- Recent Application errors (mihomo / xehn) ---
powershell -NoProfile -Command "Get-WinEvent -FilterHashtable @{LogName='Application';Level=2;StartTime=(Get-Date).AddHours(-6)} -ErrorAction SilentlyContinue | Where-Object {$_.Message -match 'mihomo|xehn'} | Select-Object -First 5 TimeCreated,ProviderName,Id,Message | Format-List"
echo.
echo Expected good core: size 61247488 bytes
echo Expected SHA256: 1CDE41CFFFD3DE0AEDAD63C0A8515E1CE5EEA507E8133AED0F637D316C93800A
echo ===== done =====
pause
