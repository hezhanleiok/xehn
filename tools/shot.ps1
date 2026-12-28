param(
    [Parameter(Mandatory=$true)][string]$Out,
    [string]$Size = "1440x900",
    [string]$Theme = "light",
    [string]$Page = "0",
    [string]$Demo = "connected",
    [string]$Popup = "",
    [string]$ExtraEnv = "",
    [string]$Exe = "D:\work\xhwarp\xehnext\target\debug\xehn.exe",
    [switch]$ClearDemo,
    [int]$WaitMs = 1200
)
Add-Type -AssemblyName System.Drawing
Add-Type @"
using System;
using System.Runtime.InteropServices;
public class Win32 {
    [DllImport("user32.dll")] public static extern bool SetProcessDPIAware();
    [DllImport("user32.dll")] public static extern bool GetWindowRect(IntPtr hWnd, out RECT lpRect);
    [DllImport("user32.dll")] public static extern bool SetForegroundWindow(IntPtr hWnd);
    [DllImport("user32.dll")] public static extern bool SetWindowPos(IntPtr hWnd, IntPtr after, int x, int y, int cx, int cy, uint flags);
    [DllImport("user32.dll")] public static extern bool PrintWindow(IntPtr hWnd, IntPtr hdc, uint flags);
    [StructLayout(LayoutKind.Sequential)] public struct RECT { public int Left, Top, Right, Bottom; }
}
"@
[Win32]::SetProcessDPIAware() | Out-Null
$exe = $Exe
$env:XEHN_SHELL_SIZE = $Size
$env:XEHN_THEME = $Theme
$env:XEHN_START_PAGE = $Page
$env:XEHN_DEMO = $Demo
$env:XEHN_DEMO_POPUP = $Popup
$env:XEHN_SHELL_NO_TRAY = "1"
if ($ClearDemo) { Remove-Item Env:XEHN_DEMO_SETTINGS -ErrorAction SilentlyContinue }
if ($ExtraEnv -ne "") {
    foreach ($pair in $ExtraEnv.Split(";")) {
        if ($pair.Trim() -eq "") { continue }
        $kv = $pair.Split("=", 2)
        Set-Item -Path ("Env:" + $kv[0].Trim()) -Value $kv[1].Trim()
    }
}
$p = Start-Process -FilePath $exe -PassThru
$h = [IntPtr]::Zero
for ($i = 0; $i -lt 100; $i++) {
    Start-Sleep -Milliseconds 100
    $p.Refresh()
    if ($p.MainWindowHandle -ne [IntPtr]::Zero) { $h = $p.MainWindowHandle; break }
}
Start-Sleep -Milliseconds $WaitMs
$p.Refresh()
if ($p.MainWindowHandle -ne [IntPtr]::Zero) { $h = $p.MainWindowHandle }
[Win32]::SetForegroundWindow($h) | Out-Null
[Win32]::SetWindowPos($h, [IntPtr]::Zero, 0, 0, 0, 0, 0x0001 -bor 0x0004) | Out-Null
Start-Sleep -Milliseconds 500
$r = New-Object Win32+RECT
[Win32]::GetWindowRect($h, [ref]$r) | Out-Null
$w = $r.Right - $r.Left
$ht = $r.Bottom - $r.Top
$bmp = New-Object System.Drawing.Bitmap $w, $ht
$g = [System.Drawing.Graphics]::FromImage($bmp)
$hdc = $g.GetHdc()
$ok = [Win32]::PrintWindow($h, $hdc, 2)
$g.ReleaseHdc($hdc)
$dir = Split-Path -Parent $Out
if (!(Test-Path $dir)) { New-Item -ItemType Directory -Path $dir | Out-Null }
$bmp.Save($Out, [System.Drawing.Imaging.ImageFormat]::Png)
$g.Dispose()
$bmp.Dispose()
Stop-Process -Id $p.Id -Force
Write-Output "$Out ${w}x${ht} print=$ok"
