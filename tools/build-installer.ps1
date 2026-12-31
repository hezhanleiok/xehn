param(
    [string]$DistDir = "$PSScriptRoot\..\dist",
    [string]$OutFile = "$PSScriptRoot\..\releases\XEHN-1.1.0-setup-windows-x64.exe"
)

$ErrorActionPreference = "Stop"
$root = Resolve-Path "$PSScriptRoot\.."
$dist = Resolve-Path $DistDir
$outDir = Split-Path -Parent $OutFile
New-Item -ItemType Directory -Force -Path $outDir | Out-Null

Push-Location $root
cargo build --release -p xehnext-installer
if ($LASTEXITCODE -ne 0) { Pop-Location; throw "installer build failed" }
Pop-Location

$setupStub = Join-Path $root "target\release\xehn-setup.exe"
$uninstBin = Join-Path $root "target\release\xehn-uninstall.exe"

$files = @()
Get-ChildItem -LiteralPath $dist -Recurse -File | ForEach-Object {
    $rel = $_.FullName.Substring($dist.Path.Length).TrimStart('\', '/').Replace('\', '/')
    $files += @{ Rel = $rel; Path = $_.FullName }
}
$files += @{ Rel = "uninstall.exe"; Path = $uninstBin }

$fs = [System.IO.File]::Create($OutFile)
try {
    $stubBytes = [System.IO.File]::ReadAllBytes($setupStub)
    $fs.Write($stubBytes, 0, $stubBytes.Length)
    $payloadStart = [uint64]$fs.Position

    $bw = New-Object System.IO.BinaryWriter($fs, [System.Text.Encoding]::UTF8, $true)
    $bw.Write([uint32]$files.Count)

    foreach ($item in $files) {
        $relBytes = [System.Text.Encoding]::UTF8.GetBytes($item.Rel)
        $rawBytes = [System.IO.File]::ReadAllBytes($item.Path)
        $ms = New-Object System.IO.MemoryStream
        $gz = New-Object System.IO.Compression.GZipStream($ms, [System.IO.Compression.CompressionLevel]::Optimal, $true)
        $gz.Write($rawBytes, 0, $rawBytes.Length)
        $gz.Dispose()
        $gzBytes = $ms.ToArray()
        $ms.Dispose()

        $bw.Write([uint16]$relBytes.Length)
        $bw.Write($relBytes)
        $bw.Write([uint64]$rawBytes.LongLength)
        $bw.Write([uint64]$gzBytes.LongLength)
        $fs.Write($gzBytes, 0, $gzBytes.Length)
    }

    $bw.Write($payloadStart)
    $bw.Write([System.Text.Encoding]::ASCII.GetBytes("XEHNINST1"))
    $bw.Flush()
    $bw.Dispose()
} finally {
    $fs.Dispose()
}

$mb = [Math]::Round((Get-Item $OutFile).Length / 1MB, 2)
Write-Host "Built installer: $OutFile ($mb MB, $($files.Count) files)"
