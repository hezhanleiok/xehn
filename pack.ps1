# pack.ps1 — assemble the portable XEHN ZIP (v2rayN-style layout).
#
#   .\pack.ps1 [-MihomoPath <path>] [-PsiphonExePath <path>] [-PsiphonConfigPath <path>]
#              [-Version <tag>] [-SkipBuild]
#
# Layout produced in dist\:
#   XEHN\
#   ├── xehn.exe          ← the only program file: double-click opens the GUI;
#   │                       arguments run the CLI in the calling terminal
#   ├── core\
#   │   ├── mihomo.exe    ← the Clash core, updatable independently
#   │   ├── psiphon.exe   ← optional: the Psiphon exit sidecar (GPL-3.0)
#   │   ├── client.config ← optional: official Psiphon credentials (needed with psiphon.exe)
#   │   └── server_list.dat ← optional: initial Psiphon server list
#   ├── licenses\
#   │   └── GPL-3.0.txt   ← license text for the bundled mihomo + Psiphon
#   ├── THIRD_PARTY_NOTICES.md
#   └── README.txt
#
# Everything else (account, scan cache, state, config.yaml, logs) is created at
# runtime next to the exe thanks to portable-mode auto-anchoring. The staging
# tree is verified below and packaging aborts if any account or runtime state
# file sneaks in, so a fresh extraction starts with no credentials and its
# first connect/scan registers a new WARP device for that machine.
param(
    [string]$MihomoPath = "",
    [string]$PsiphonExePath = "",
    [string]$PsiphonConfigPath = "",
    [string]$Version = "",
    [switch]$SkipBuild
)

$ErrorActionPreference = 'Stop'
$here = Split-Path -Parent $MyInvocation.MyCommand.Path
$dist = Join-Path $here 'dist'
$buildDir = Join-Path $dist 'build'
$bin = Join-Path $buildDir 'xehn.exe'
$root = Join-Path $dist 'XEHN'
$stamp = Get-Date -Format 'yyyyMMddHHmmss'
if (-not $Version) { $Version = "0.3.0-$stamp" }

New-Item -ItemType Directory -Force -Path $buildDir | Out-Null

if (-not $SkipBuild) {
    # Environment: keep Go caches inside the workspace when unset outside.
    # Caches live in the workspace root, next to warp-client/. Resolve them
    # from this script's location so a moved repo or changed drive still builds.
    # Environment: reuse the machine's Go caches. They must NOT be seeded inside
    # the workspace: doing that created a 1.5 GB .gomod/.gocache pair next to the
    # repo on every fresh checkout, which then had to be cleaned up by hand and
    # made the repository look dirty. Go already defaults to a sensible per-user
    # location, so only set GOPROXY here and let Go pick the rest.
    if (-not $env:GOPROXY)    { $env:GOPROXY    = 'https://goproxy.cn,direct' }
    $env:GOOS = 'windows'; $env:GOARCH = 'amd64'; $env:CGO_ENABLED = '0'

    Push-Location $here

    # Regenerate the logo artifacts from the approved borderless brand mark: the
    # embedded PNG the in-app brand + window/taskbar icon render from, and the
    # multi-size .ico rsrc bakes into the exe as the program icon. The mark lives
    # in ui-mockups/ (extracted from the raw square art, white background and
    # watermark removed); a missing source leaves the committed artifacts.
    # The mark is REQUIRED. It used to be optional ("a missing source leaves the
    # committed artifacts"), which silently shipped the old blue XH square into
    # the taskbar for several builds — the exe icon and the Explorer thumbnail
    # must be regenerated from the approved art on every pack, or the icon
    # quietly goes stale. Verify the .ico actually contains the sizes the
    # taskbar and the 256px Explorer view ask for.
    # The design repo is NOT under the client's parent directory on this
    # machine: the client lives in D:\work\xhwarp\warp-client while the mocks
    # live in D:\xhwarp\ui-redesign-v2. The old '..\ui-redesign-v2' spelling
    # therefore pointed at a directory that has never existed, so mklogo failed
    # on every pack and the taskbar kept the old blue XH square. Probe the
    # plausible locations in order and fail loudly if none is found.
    $candidates = @(
        (Join-Path (Split-Path -Parent $here) 'ui-redesign-v2\web\logo.png'),
        (Join-Path $here '..\ui-redesign-v2\web\logo.png'),
        'D:\xhwarp\ui-redesign-v2\web\logo.png',
        (Join-Path $here 'ui-mockups\logo-mark.png')
    )
    $logoSrc = $null
    foreach ($c in $candidates) {
        if (Test-Path $c) { $logoSrc = $c; break }
    }
    if (-not $logoSrc) {
        Pop-Location
        throw ("brand mark not found; tried:`n  " + ($candidates -join "`n  ") + "`nrefusing to pack with a stale icon")
    }
    go run ./tools/mklogo -src $logoSrc -png cmd/xehn/assets/logo.png -ico cmd/xehn/logo.ico
    if ($LASTEXITCODE -ne 0) { Pop-Location; throw "mklogo failed to build the logo artifacts" }
    $icoBytes = Get-Item (Join-Path $here 'cmd\xehn\logo.ico')
    # -Encoding Byte is the 5.1 spelling; -AsByteStream only exists in 6+.
    $icoHead = Get-Content $icoBytes.FullName -Encoding Byte -TotalCount 6
    $icoCount = [int]$icoHead[4] + ([int]$icoHead[5] * 256)
    Write-Output ("logo.ico: {0:N0} bytes, {1} sizes, from {2}" -f $icoBytes.Length, $icoCount, (Split-Path $logoSrc -Leaf))
    if ($icoCount -lt 5) {
        Pop-Location
        throw ("logo.ico has only {0} sizes; the taskbar needs 16/24/32/48 and Explorer 256" -f $icoCount)
    }
    if ($icoBytes.LastWriteTime -lt (Get-Date).AddSeconds(-60)) {
        Write-Output "WARNING: logo.ico was not rewritten by this pack"
    }

    # Embed the Win32 manifest (comctl32 v6 + PerMonitorV2 DPI) and the app icon
    # (.ico -> the exe's program/taskbar-group icon). walk's native widgets
    # require themed common controls or NewMainWindow fails with
    # "TTM_ADDTOOL failed" at startup. rsrc is installed via
    #   go install github.com/akavel/rsrc@latest
    # rsrc is resolved from wherever go install put it (the per-user GOPATH). It
    # is installed on demand below; it is never optional, because skipping it
    # means linking the previous pack's icon resources.
    $goBin = (& go env GOPATH 2>$null | Select-Object -First 1)
    $rsrc = if ($goBin) { Join-Path $goBin 'bin\rsrc.exe' } else { '' }
    $syso = Join-Path $here 'cmd\xehn\rsrc_windows_amd64.syso'
    $icoArgs = @()
    if (Test-Path (Join-Path $here 'cmd\xehn\logo.ico')) { $icoArgs = @('-ico', (Join-Path $here 'cmd\xehn\logo.ico')) }
    if (-not (Test-Path $rsrc)) {
        # Install it rather than silently reusing a stale .syso. Reusing it is
        # exactly how the taskbar kept an icon from 2025-11-12 across a dozen
        # builds: logo.ico was regenerated, rsrc was missing, and the old
        # resource object was linked as-is with no warning.
        Write-Output "rsrc.exe missing; installing github.com/akavel/rsrc"
        & go install 'github.com/akavel/rsrc@latest' 2>&1 | Out-Null
        if (-not (Test-Path $rsrc)) {
            Pop-Location
            throw "rsrc.exe unavailable after go install; cannot embed the app icon"
        }
    }
    & $rsrc -manifest (Join-Path $here 'cmd\xehn\app.manifest') @icoArgs -o $syso -arch amd64
    if ($LASTEXITCODE -ne 0) { Pop-Location; throw "rsrc failed to embed manifest/icon" }
    # The .syso must be NEWER than the .ico it was built from, or the icon in the
    # exe is a previous pack's.
    $icoFile = Get-Item (Join-Path $here 'cmd\xehn\logo.ico')
    $sysoFile = Get-Item $syso
    if ($sysoFile.LastWriteTime -lt $icoFile.LastWriteTime) {
        Pop-Location
        throw ("rsrc produced a .syso older than logo.ico ({0} < {1})" -f $sysoFile.LastWriteTime, $icoFile.LastWriteTime)
    }
    Write-Output ("resource object: {0:N0} bytes, newer than logo.ico" -f $sysoFile.Length)

    # ONE program file. The windowsgui subsystem keeps a double-click free of a
    # console window; CLI subcommands dispatch through the same exe and attach
    # to the caller's terminal at startup, so the old console twin is gone.
    go build -trimpath -ldflags "-s -w -H windowsgui -X main.version=$Version -X main.windowsGUIBuild=1 -X main.buildStamp=$stamp" -o $bin ./cmd/xehn
    if ($LASTEXITCODE -ne 0) { Pop-Location; throw "single windowsgui build failed" }

    Pop-Location
    Write-Host "built xehn.exe ($Version)"
} elseif (-not (Test-Path $bin)) {
    throw "-SkipBuild given but $bin is missing; run pack.ps1 without -SkipBuild first"
}

# A release must not carry this machine's WARP identity. Excluding the account
# file is not enough: a stray go:embed or a pasted constant would put the
# private key inside the binary, where no file-level check would ever see it.
# Only secret fields are checked. peer_public_key is deliberately not: it is
# Cloudflare's public peer key (the same constant warp.go compiles in), so
# finding it proves nothing.
$acctFile = Join-Path $here 'warpscout-account.json'
if (Test-Path $acctFile) {
    $acct = Get-Content $acctFile -Raw | ConvertFrom-Json
    $localKeys = @($acct.private_key, $acct.token)
    if ($acct.outer) { $localKeys += @($acct.outer.private_key, $acct.outer.token) }
    if ($acct.masque) { $localKeys += @($acct.masque.private_key, $acct.masque.token) }
    $localKeys = @($localKeys | Where-Object { $_ -and $_.Length -ge 16 })
    if ($localKeys.Count -gt 0) {
        $exeText = [System.Text.Encoding]::ASCII.GetString([System.IO.File]::ReadAllBytes($bin))
        foreach ($k in $localKeys) {
            if ($exeText.Contains($k)) {
                throw "refusing to package: xehn.exe embeds this machine's WARP credentials (a private key or token from warpscout-account.json was found in the binary)"
            }
        }
        Write-Host "verified: no local WARP credentials embedded in the exe"
    }
}

# Older packs wrote a second GUI-named exe into the source tree. Remove that
# stale artifact so the layout cannot be mistaken for a two-program release.
$legacyGUI = Join-Path $here 'warp-client-gui.exe'
if (Test-Path $legacyGUI) {
    Remove-Item $legacyGUI -Force -ErrorAction SilentlyContinue
    if (Test-Path $legacyGUI) {
        Write-Host 'note: warp-client-gui.exe is in use; close it and delete it manually'
    }
}

# Fresh staging tree. Only files copied explicitly below can reach the ZIP.
if (Test-Path $root) { Remove-Item $root -Recurse -Force }
New-Item -ItemType Directory -Force -Path "$root\core" | Out-Null

Copy-Item $bin (Join-Path $root 'xehn.exe')

# Core: a release ZIP without mihomo.exe is the number-one cause of first-run
# "Clash 核心不可用" reports. Default to the core in the source tree and refuse
# to package anything that lacks a real binary.
if (-not $MihomoPath) { $MihomoPath = Join-Path $here 'core\mihomo.exe' }
if (-not (Test-Path $MihomoPath)) {
    throw "mihomo core not found at $MihomoPath; pass -MihomoPath <path>"
}
if ((Get-Item $MihomoPath).Length -lt 1MB) {
    throw "mihomo core at $MihomoPath is too small; refusing to ship a broken core"
}
# download.go's defaultVersion must match this binary's version, otherwise a
# repair download could silently install an older core.
if ($MihomoPath -and (Test-Path $MihomoPath)) {
    Copy-Item $MihomoPath (Join-Path $root 'core\mihomo.exe') -Force
    Write-Host "bundled core: $([math]::Round((Get-Item $MihomoPath).Length/1MB,1)) MB"
} else {
    Write-Host "no -MihomoPath given: core/ stays empty; the GUI offers one-click download"
}

# Geo databases: the "bypass mainland" preset renders GEOSITE,cn / GEOIP,CN,
# and mihomo refuses a config that references geodata it cannot find. Bundling
# them keeps that preset working on a machine that cannot reach GitHub; a
# package without them downloads them on first use instead.
foreach ($g in @('geosite.dat', 'geoip.metadb')) {
    $gp = Join-Path $here "core\$g"
    if (Test-Path $gp) {
        Copy-Item $gp (Join-Path $root "core\$g") -Force
        Write-Host ("bundled geo data: {0} ({1} MB)" -f $g, [math]::Round((Get-Item $gp).Length/1MB,1))
    } else {
        Write-Host "no core\${g}: the bypass preset will download it on first use"
    }
}

# Validate the bundled databases with the bundled core. A truncated
# geosite.dat passes every size check but makes mihomo abort when the bypass
# preset loads geolocation-!cn, which then reads as "TUN cannot start".
$geoCore = Join-Path $root 'core\mihomo.exe'
$geoProbe = Join-Path $root 'core\.geo-probe.yaml'
if ((Test-Path $geoCore) -and (Test-Path (Join-Path $root 'core\geosite.dat'))) {
    @'
mixed-port: 0
mode: rule
log-level: silent
ipv6: false
proxies:
  - name: PROBE
    type: socks5
    server: 127.0.0.1
    port: 9
rules:
  - GEOSITE,cn,DIRECT
  - GEOSITE,geolocation-!cn,PROBE
  - GEOIP,CN,DIRECT
  - MATCH,DIRECT
'@ | Set-Content -Path $geoProbe -Encoding utf8
    $geoOut = & $geoCore -t -d (Join-Path $root 'core') -f $geoProbe 2>&1
    $geoOK = ($LASTEXITCODE -eq 0)
    Remove-Item $geoProbe -Force -ErrorAction SilentlyContinue
    if (-not $geoOK) {
        $geoOut | Select-Object -Last 10 | ForEach-Object { Write-Host $_ }
        throw "geosite.dat 校验失败：mihomo -t 未能加载 geolocation-!cn"
    }
    Write-Host "geo data validated by core (cn + geolocation-!cn)"
}

# Psiphon exit sidecar (V1): bundled when present. Both the executable and the
# official client config are required for `connect --psiphon` — the config carries
# the SponsorId / PropagationChannelId / server-list URLs without which Psiphon
# discovers zero servers. Defaults look in the source core\ dir so a dev tree
# that already has them packs them automatically.
if (-not $PsiphonExePath)    { $PsiphonExePath    = Join-Path $here 'core\psiphon.exe' }
if (-not $PsiphonConfigPath) { $PsiphonConfigPath = Join-Path $here 'core\client.config' }
if (Test-Path $PsiphonExePath) {
    Copy-Item $PsiphonExePath (Join-Path $root 'core\psiphon.exe') -Force
    Write-Host "bundled psiphon sidecar: $([math]::Round((Get-Item $PsiphonExePath).Length/1MB,1)) MB"
} else {
    Write-Host "no psiphon.exe: core\psiphon.exe absent; connect --psiphon will fail until it is placed"
}
if (Test-Path $PsiphonConfigPath) {
    Copy-Item $PsiphonConfigPath (Join-Path $root 'core\client.config') -Force
    Write-Host "bundled psiphon config: $PsiphonConfigPath"
    # The initial server list travels with the config: Psiphon uses it before it
    # has a downloaded list of its own.
    $serverList = Join-Path (Split-Path -Parent $PsiphonConfigPath) 'server_list.dat'
    if (Test-Path $serverList) {
        Copy-Item $serverList (Join-Path $root 'core\server_list.dat') -Force
        Write-Host "bundled psiphon server list: $([math]::Round((Get-Item $serverList).Length/1KB,0)) KB"
    }
} else {
    Write-Host "no client.config: core\client.config absent; connect --psiphon will fail until it is placed"
}

Copy-Item (Join-Path $here 'docs\README-portable.txt') (Join-Path $root 'README.txt')

# Third-party license inventory + the GPL-3.0 text. The ZIP bundles GPL-3.0
# binaries (mihomo, Psiphon), so redistributing it must carry both.
if (Test-Path (Join-Path $here 'THIRD_PARTY_NOTICES.md')) {
    Copy-Item (Join-Path $here 'THIRD_PARTY_NOTICES.md') (Join-Path $root 'THIRD_PARTY_NOTICES.md')
}
$gpl = Join-Path $here 'third_party\GPL-3.0.txt'
if (Test-Path $gpl) {
    New-Item -ItemType Directory -Force -Path (Join-Path $root 'licenses') | Out-Null
    Copy-Item $gpl (Join-Path $root 'licenses\GPL-3.0.txt')
    Write-Host 'bundled licenses\GPL-3.0.txt'
} else {
    Write-Host 'WARNING: third_party\GPL-3.0.txt missing — the ZIP bundles GPL-3.0 binaries and must ship the license'
}

# A release ZIP is handed to other people: it must not carry this machine's
# WARP identity or runtime state. With no warpscout-account.json, ensureAccount()
# registers a new device on the recipient's first connect/scan.
$forbiddenNames = @(
    'warpscout-account.json', 'state.json', 'settings.json', 'cache.json',
    'config.yaml', 'cache.db', 'xehn.log', 'psiphon-regions.json',
    'vpngate-underlay.json', 'vpngate-failed.json', 'vpngate-last.json',
    'vpngate-nodes.json', 'vpngate-nodes-v2.json'
)
$leaks = @(Get-ChildItem $root -Recurse -File | Where-Object {
    ($forbiddenNames -contains $_.Name) -or
    ($_.Name -like 'vpngate-*.json') -or
    ($_.Name -like 'warp-report-*.txt')
})
if ($leaks.Count -gt 0) {
    $names = ($leaks | ForEach-Object { $_.FullName.Substring($root.Length + 1) }) -join ', '
    throw "refusing to package credentials/runtime state: $names"
}

$topExes = @(Get-ChildItem $root -File -Filter *.exe)
if ($topExes.Count -ne 1 -or $topExes[0].Name -ne 'xehn.exe') {
    throw "release must expose exactly one top-level program: xehn.exe"
}

# Smart App Control / SmartScreen judge an unsigned exe by its EXACT file hash.
# 1.0.3 / 1.0.4 run on the very same enforced host because those hashes were
# published and indexed by Microsoft; a freshly built 1.0.5 hash has zero
# reputation and is blocked (Code Integrity 3077/3033) until it is indexed.
# Rebuilding overwrites the hash and throws that reputation away, so freeze the
# binary at release time and print the hash that must be kept.
$exeHash = (Get-FileHash -Algorithm SHA256 -LiteralPath (Join-Path $root 'xehn.exe')).Hash
Write-Host "xehn.exe SHA256: $exeHash"
Write-Host "IMPORTANT: publish this exact binary and do NOT rebuild/overwrite it. A new hash resets Microsoft cloud reputation and will be blocked by Smart App Control until indexed again."
# NOTE: core\mihomo.exe and core\psiphon.exe are separate PE images checked by
# SAC at launch as well (xehn.log: "An Application Control policy has blocked
# this file"); keep those binaries fixed for the same reason.

$bundledCore = Join-Path $root 'core\mihomo.exe'
if (-not (Test-Path $bundledCore) -or (Get-Item $bundledCore).Length -lt 1MB) {
    throw "release staging tree is missing core\mihomo.exe"
}

# Zip it. Compress-Archive opens every file without sharing, and a freshly
# written 20 MB exe is often still being scanned by Defender at that moment:
# retry a few times, then fall back to the .NET API, which opens read-only.
$zip = Join-Path $dist "XEHN.$Version.zip"
if (Test-Path $zip) { Remove-Item $zip -Force }
$zipped = $false
for ($i = 1; $i -le 3 -and -not $zipped; $i++) {
    try {
        Compress-Archive -Path $root -DestinationPath $zip -CompressionLevel Optimal -ErrorAction Stop
        $zipped = $true
    } catch {
        Write-Host ("compress attempt {0} failed: {1}" -f $i, $_.Exception.Message)
        Start-Sleep -Seconds 3
        if (Test-Path $zip) { Remove-Item $zip -Force -ErrorAction SilentlyContinue }
    }
}
if (-not $zipped) {
    Write-Host 'falling back to System.IO.Compression'
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    [System.IO.Compression.ZipFile]::CreateFromDirectory($root, $zip, [System.IO.Compression.CompressionLevel]::Optimal, $true)
}

# Verify the archive itself, not only the staging tree: this is the artifact
# that leaves the machine.
Add-Type -AssemblyName System.IO.Compression.FileSystem
$archive = [System.IO.Compression.ZipFile]::OpenRead($zip)
try {
    $entries = @($archive.Entries | ForEach-Object { $_.FullName.Replace('\', '/') })
} finally {
    $archive.Dispose()
}
$leakedEntries = @($entries | Where-Object {
    $_ -match '(^|/)(warpscout-account\.json|state\.json|settings\.json|cache\.json|config\.yaml|cache\.db|xehn\.log|psiphon-regions\.json)$' -or
    $_ -match '(^|/)vpngate-.*\.json$' -or
    $_ -match '(^|/)warp-report-.*\.txt$'
})
if ($leakedEntries.Count -gt 0) {
    throw "archive contains credentials/runtime state: $($leakedEntries -join ', ')"
}
$zipExes = @($entries | Where-Object { $_ -match '^XEHN/[^/]+\.exe$' })
if ($zipExes.Count -ne 1) {
    throw "archive must contain exactly one top-level program, found: $($zipExes -join ', ')"
}
if (-not ($entries -contains 'XEHN/core/mihomo.exe')) {
    throw "archive is missing XEHN/core/mihomo.exe - this build would fail on first launch"
}

Write-Host ""
Write-Host "ZIP ready: $zip ($([math]::Round((Get-Item $zip).Length/1MB,1)) MB)"
Write-Host "One program: xehn.exe (no account data in the archive)"
Write-Host "Layout:"
Get-ChildItem $root -Recurse -File | ForEach-Object {
    Write-Host ("  " + $_.FullName.Substring($root.Length + 1) + "  ($([math]::Round($_.Length/1MB,2)) MB)")
}
