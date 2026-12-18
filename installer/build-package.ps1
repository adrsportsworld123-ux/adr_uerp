<#
  Builds the ADR ERP installation package: a folder (and optionally a .zip)
  that install.ps1 installs from, on a PC with no development tools.

    powershell -ExecutionPolicy Bypass -File installer\build-package.ps1
    powershell -ExecutionPolicy Bypass -File installer\build-package.ps1 -Zip -IncludePostgres

  Needs, on the build PC: Go, Node.js (its node.exe is shipped), Flutter
  (unless -SkipPos) and, for the bundled psql/pg_dump, a local PostgreSQL.

  Package layout (what install.ps1 checks for):
    bin\erp-api.exe, bin\erpctl.exe   the API and its setup tool
    migrations\*.sql                   the database schema
    web\server.js (+ .next-package, public, node_modules)   the web admin
    node\node.exe                      runs the web admin
    pos\erp_pos_app.exe (+ DLLs)       the till (Windows)
    icons\admin.ico
    tools\pgsql\bin\                   psql and pg_dump (a server elsewhere; uninstall's backup)
    prereqs\postgresql-*.exe           only with -IncludePostgres (offline PostgreSQL install)
    install.ps1, Install.cmd, uninstall.ps1, Uninstall.cmd, answers.sample.json, README.txt, version.txt
#>
[CmdletBinding()]
param(
    [string]$OutDir,
    [string]$Version,
    [switch]$SkipPos,
    [switch]$IncludePostgres,
    [string]$PostgresInstallerUrl = "https://get.enterprisedb.com/postgresql/postgresql-16.4-1-windows-x64.exe",
    [switch]$Zip
)

$ErrorActionPreference = "Stop"
$Installer = $PSScriptRoot
$Repo = Split-Path -Parent $Installer
$Core = Join-Path $Repo "erp-core-go"
$Web = Join-Path $Repo "erp-web-admin"
$Pos = Join-Path $Repo "erp-pos-flutter"

function Write-Step([string]$text) { Write-Host ""; Write-Host "==> $text" -ForegroundColor Cyan }

# Runs a program; stops the build when it fails. Windows PowerShell turns a
# native program's stderr into errors, so judge by the exit code instead.
function Invoke-Native([string]$exe, [string[]]$arguments) {
    $eap = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        & $exe @arguments 2>&1 | ForEach-Object { Write-Host "    $_" }
        $code = $LASTEXITCODE
    } finally { $ErrorActionPreference = $eap }
    if ($code -ne 0) { throw "$exe $($arguments -join ' ') failed (exit $code)." }
}

function Copy-Tree([string]$from, [string]$to) {
    New-Item -ItemType Directory -Force -Path $to | Out-Null
    # robocopy: long paths (node_modules) and speed. 0-7 = success.
    & robocopy.exe $from $to /E /NFL /NDL /NJH /NJS /NP /R:1 /W:1 | Out-Null
    if ($LASTEXITCODE -ge 8) { throw "Copying $from to $to failed (robocopy $LASTEXITCODE)." }
    $global:LASTEXITCODE = 0
}

foreach ($tool in @("go", "node")) {
    if (-not (Get-Command $tool -ErrorAction SilentlyContinue)) { throw "$tool isn't on PATH." }
}
if (-not $SkipPos) {
    if (-not (Get-Command flutter -ErrorAction SilentlyContinue)) { throw "flutter isn't on PATH (or use -SkipPos)." }
    # Flutter's Windows build links plugins with symlinks, which needs
    # Developer Mode (or an elevated shell). Say so now, not after the
    # Go and web builds.
    $devMode = (Get-ItemProperty "HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\AppModelUnlock" -ErrorAction SilentlyContinue).AllowDevelopmentWithoutDevLicense
    $elevated = (New-Object Security.Principal.WindowsPrincipal ([Security.Principal.WindowsIdentity]::GetCurrent())).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
    if ($devMode -ne 1 -and -not $elevated) {
        throw "Building the POS for Windows needs Developer Mode (Settings > System > For developers; 'start ms-settings:developers'), or run this from an Administrator shell, or use -SkipPos."
    }
}

if (-not $Version) {
    $Version = (& git -C $Repo describe --tags --always --dirty 2>$null)
    if (-not $Version) { $Version = "dev" }
    $Version = "$Version-$(Get-Date -Format yyyyMMdd)"
}
if (-not $OutDir) { $OutDir = Join-Path $Repo "dist\ADR-ERP-$Version" }
$OutDir = [IO.Path]::GetFullPath($OutDir)
if (Test-Path $OutDir) { Remove-Item $OutDir -Recurse -Force }
New-Item -ItemType Directory -Force -Path $OutDir | Out-Null
Write-Host "ADR ERP package $Version -> $OutDir" -ForegroundColor White

# ---- API and erpctl --------------------------------------------------------
Write-Step "Building the API and erpctl (Go)"
$saved = @{ GOOS = $env:GOOS; GOARCH = $env:GOARCH; CGO_ENABLED = $env:CGO_ENABLED }
$env:GOOS = "windows"; $env:GOARCH = "amd64"; $env:CGO_ENABLED = "0"
Push-Location $Core
try {
    foreach ($b in @(@("erp-api.exe", "./cmd/api"), @("erpctl.exe", "./cmd/erpctl"))) {
        Invoke-Native "go" @("build", "-trimpath", "-ldflags", "-s -w", "-o", (Join-Path $OutDir "bin\$($b[0])"), $b[1])
    }
} finally {
    Pop-Location
    foreach ($k in $saved.Keys) { Set-Item "Env:\$k" -Value $saved[$k] -ErrorAction SilentlyContinue; if (-not $saved[$k]) { Remove-Item "Env:\$k" -ErrorAction SilentlyContinue } }
}

Write-Step "Migrations"
New-Item -ItemType Directory -Force -Path (Join-Path $OutDir "migrations") | Out-Null
Copy-Item (Join-Path $Core "migrations\*.sql") (Join-Path $OutDir "migrations")
Write-Host "    $((Get-ChildItem (Join-Path $OutDir 'migrations') -Filter *.sql).Count) files"

# ---- Web admin ---------------------------------------------------------------
Write-Step "Building the web admin (Next.js standalone)"
Push-Location $Web
$savedEnv = @{ ERP_PACKAGE = $env:ERP_PACKAGE; NEXT_PUBLIC_API_BASE_URL = $env:NEXT_PUBLIC_API_BASE_URL; NEXT_TELEMETRY_DISABLED = $env:NEXT_TELEMETRY_DISABLED }
try {
    if (-not (Test-Path "node_modules")) { Invoke-Native "npm.cmd" @("ci") }
    $env:ERP_PACKAGE = "1"
    # The installed copy names its API at run time (public/erp-config.js);
    # this is only the fallback, never a developer's .env value.
    $env:NEXT_PUBLIC_API_BASE_URL = "http://localhost:8080"
    $env:NEXT_TELEMETRY_DISABLED = "1"
    if (Test-Path ".next-package") { Remove-Item ".next-package" -Recurse -Force }
    Invoke-Native "npm.cmd" @("run", "build")
} finally {
    Pop-Location
    foreach ($k in $savedEnv.Keys) { if ($savedEnv[$k]) { Set-Item "Env:\$k" -Value $savedEnv[$k] } else { Remove-Item "Env:\$k" -ErrorAction SilentlyContinue } }
}
$standalone = Join-Path $Web ".next-package\standalone"
if (-not (Test-Path (Join-Path $standalone "server.js"))) { throw "The web build has no standalone server.js (is output: 'standalone' applied with ERP_PACKAGE=1?)." }
$webOut = Join-Path $OutDir "web"
Copy-Tree $standalone $webOut
Copy-Tree (Join-Path $Web ".next-package\static") (Join-Path $webOut ".next-package\static")
Copy-Tree (Join-Path $Web "public") (Join-Path $webOut "public")
# No developer settings or secrets in the package.
Get-ChildItem $webOut -Force -Filter ".env*" | Remove-Item -Force
Get-ChildItem $webOut -Force | Where-Object { $_.Name -in @("e2e", "e2e-tmp", "test-results", ".vercel") } | Remove-Item -Recurse -Force
# The default, empty runtime settings (install.ps1 writes the real ones).
Copy-Item (Join-Path $Web "public\erp-config.js") (Join-Path $webOut "public\erp-config.js") -Force

Write-Step "Node.js runtime"
$node = (Get-Command node).Source
$nodeVersion = (& $node --version).TrimStart("v")
if ([version]$nodeVersion -lt [version]"20.9.0") { throw "Node.js 20.9 or newer is needed for Next.js 16 (found $nodeVersion)." }
New-Item -ItemType Directory -Force -Path (Join-Path $OutDir "node") | Out-Null
Copy-Item $node (Join-Path $OutDir "node\node.exe")
Write-Host "    node $nodeVersion"

# ---- POS (Windows till) ---------------------------------------------------------
if ($SkipPos) {
    Write-Step "POS skipped (-SkipPos)"
} else {
    Write-Step "Building the POS (Flutter, Windows)"
    Push-Location $Pos
    try {
        Invoke-Native "flutter.bat" @("build", "windows", "--release")
    } finally { Pop-Location }
    $rel = Join-Path $Pos "build\windows\x64\runner\Release"
    if (-not (Test-Path (Join-Path $rel "erp_pos_app.exe"))) { throw "The POS build has no erp_pos_app.exe in $rel." }
    Copy-Tree $rel (Join-Path $OutDir "pos")
    Remove-Item (Join-Path $OutDir "pos\erp_pos.json") -ErrorAction SilentlyContinue
    # A Flutter Windows app needs the Visual C++ runtime, which a fresh
    # Windows may not have: ship it beside the program (app-local).
    foreach ($dll in @("msvcp140.dll", "vcruntime140.dll", "vcruntime140_1.dll")) {
        $src = Join-Path $env:WINDIR "System32\$dll"
        if (Test-Path $src) { Copy-Item $src (Join-Path $OutDir "pos\$dll") -Force }
        else { Write-Host "    $dll not found on this PC; the till PC needs the Visual C++ 2015-2022 runtime." -ForegroundColor Yellow }
    }
}

# ---- Icons, PostgreSQL tools, prerequisites --------------------------------------
Write-Step "Icons and PostgreSQL client tools"
New-Item -ItemType Directory -Force -Path (Join-Path $OutDir "icons") | Out-Null
Copy-Item (Join-Path $Web "app\favicon.ico") (Join-Path $OutDir "icons\admin.ico")

$pgBin = $null
$roots = @("$env:ProgramFiles\PostgreSQL") | Where-Object { Test-Path $_ }
foreach ($r in $roots) {
    $pgBin = Get-ChildItem $r -Directory | Sort-Object { [double]($_.Name -replace '[^\d.]', '') } -Descending |
        ForEach-Object { Join-Path $_.FullName "bin" } | Where-Object { Test-Path (Join-Path $_ "pg_dump.exe") } | Select-Object -First 1
}
if ($pgBin) {
    $toolsOut = Join-Path $OutDir "tools\pgsql\bin"
    New-Item -ItemType Directory -Force -Path $toolsOut | Out-Null
    Copy-Item (Join-Path $pgBin "psql.exe"), (Join-Path $pgBin "pg_dump.exe") $toolsOut
    Copy-Item (Join-Path $pgBin "*.dll") $toolsOut
    Write-Host "    psql and pg_dump from $pgBin"
} else {
    Write-Host "    No local PostgreSQL: the package can't use a PostgreSQL server on another PC." -ForegroundColor Yellow
}

if ($IncludePostgres) {
    Write-Step "PostgreSQL installer (offline install)"
    New-Item -ItemType Directory -Force -Path (Join-Path $OutDir "prereqs") | Out-Null
    [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
    Invoke-WebRequest -Uri $PostgresInstallerUrl -OutFile (Join-Path $OutDir "prereqs\$(Split-Path $PostgresInstallerUrl -Leaf)") -UseBasicParsing
}

# ---- Installer scripts ----------------------------------------------------------
Write-Step "Installer"
foreach ($f in @("install.ps1", "Install.cmd", "uninstall.ps1", "Uninstall.cmd", "answers.sample.json", "README.txt")) {
    Copy-Item (Join-Path $Installer $f) $OutDir
}
[IO.File]::WriteAllText((Join-Path $OutDir "version.txt"), $Version, (New-Object Text.UTF8Encoding $false))

# What install.ps1 refuses to run without.
foreach ($need in @("bin\erp-api.exe", "bin\erpctl.exe", "migrations", "web\server.js", "node\node.exe", "uninstall.ps1", "Uninstall.cmd")) {
    if (-not (Test-Path (Join-Path $OutDir $need))) { throw "The package is missing $need." }
}

$size = (Get-ChildItem $OutDir -Recurse -File | Measure-Object Length -Sum).Sum / 1MB
Write-Host ""
Write-Host ("Package ready: {0} ({1:N0} MB)" -f $OutDir, $size) -ForegroundColor Green
if ($Zip) {
    $zipPath = "$OutDir.zip"
    if (Test-Path $zipPath) { Remove-Item $zipPath -Force }
    # Windows' own tar (bsdtar) writes zips and copes with node_modules'
    # long paths, which Compress-Archive in Windows PowerShell does not.
    Invoke-Native "tar.exe" @("-a", "-c", "-f", $zipPath, "-C", $OutDir, ".")
    Write-Host "Zip: $zipPath" -ForegroundColor Green
}
Write-Host "Install on the shop PC: run Install.cmd as Administrator."
