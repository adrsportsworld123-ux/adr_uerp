<#
  ADR ERP - local installation (one Windows PC: the server, the back office
  and a till). Run Install.cmd as Administrator from the package folder
  that build-package.ps1 made.

  What it does, in order:
    1. PostgreSQL: uses the one on this PC (asks its superuser name and
       password) or installs PostgreSQL 16.
    2. Creates a NEW database (the name you give) and its own login role
       with a random password, runs every migration, and records them in
       erp_schema_migrations. An existing database or role is never changed.
    3. Sets up your business on its subscription plan (erpctl setup): the
       owner (Merchant Admin), the first branch, the plan or its trial,
       and the platform admin who manages plans. The demo data the
       migrations carry is switched off.
    4. Installs the API and the web admin as background tasks that start
       with Windows, and puts "ADR ERP Admin" and "ADR POS" on the desktop.

  Nothing it writes to disk contains your passwords except
  config\erp.env (the API's database password and signing key), which only
  Administrators and SYSTEM can read.
#>
[CmdletBinding()]
param(
    [string]$PostgresInstallerUrl = "https://get.enterprisedb.com/postgresql/postgresql-16.4-1-windows-x64.exe"
)

$ErrorActionPreference = "Stop"
$Package = $PSScriptRoot
$Product = "ADR ERP"

# --------------------------------------------------------------------------
# Helpers
# --------------------------------------------------------------------------

function Test-Admin {
    $id = [Security.Principal.WindowsIdentity]::GetCurrent()
    (New-Object Security.Principal.WindowsPrincipal $id).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

function Write-Step([string]$text) { Write-Host ""; Write-Host "==> $text" -ForegroundColor Cyan }
function Write-Ok([string]$text) { Write-Host "    $text" -ForegroundColor Green }
function Write-Note([string]$text) { Write-Host "    $text" -ForegroundColor Yellow }

function Read-Default([string]$prompt, [string]$default) {
    $suffix = ""
    if ($default) { $suffix = " [$default]" }
    $v = Read-Host "$prompt$suffix"
    if ([string]::IsNullOrWhiteSpace($v)) { return $default }
    return $v.Trim()
}

function Read-YesNo([string]$prompt, [bool]$default) {
    $d = "y/N"
    if ($default) { $d = "Y/n" }
    while ($true) {
        $v = Read-Host "$prompt ($d)"
        if ([string]::IsNullOrWhiteSpace($v)) { return $default }
        switch ($v.Trim().ToLower()) { "y" { return $true } "yes" { return $true } "n" { return $false } "no" { return $false } }
    }
}

function ConvertFrom-Secure([Security.SecureString]$s) {
    $b = [Runtime.InteropServices.Marshal]::SecureStringToBSTR($s)
    try { return [Runtime.InteropServices.Marshal]::PtrToStringBSTR($b) } finally { [Runtime.InteropServices.Marshal]::ZeroFreeBSTR($b) }
}

function Read-Secret([string]$prompt) { ConvertFrom-Secure (Read-Host $prompt -AsSecureString) }

# A new password, typed twice: 8 to 72 characters, no double quotes.
function Read-NewSecret([string]$prompt) {
    while ($true) {
        $a = Read-Secret $prompt
        if ($a.Length -lt 8 -or $a.Length -gt 72) { Write-Note "Use 8 to 72 characters."; continue }
        if ($a.Contains('"')) { Write-Note "Don't use double quotes (`")."; continue }
        $b = Read-Secret "Type it again"
        if ($a -ne $b) { Write-Note "They don't match."; continue }
        return $a
    }
}

function New-RandomText([int]$length) {
    $chars = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789".ToCharArray()
    $bytes = New-Object byte[] $length
    [Security.Cryptography.RandomNumberGenerator]::Create().GetBytes($bytes)
    -join ($bytes | ForEach-Object { $chars[$_ % $chars.Length] })
}

function New-RandomHex([int]$bytesCount) {
    $bytes = New-Object byte[] $bytesCount
    [Security.Cryptography.RandomNumberGenerator]::Create().GetBytes($bytes)
    -join ($bytes | ForEach-Object { $_.ToString("x2") })
}

function Write-TextFile([string]$path, [string]$text) {
    # UTF-8 without a byte-order mark: cmd.exe and the POS read these.
    [IO.File]::WriteAllText($path, $text, (New-Object Text.UTF8Encoding $false))
}

function Test-PortFree([int]$port) {
    $l = Get-NetTCPConnection -LocalPort $port -State Listen -ErrorAction SilentlyContinue
    return -not $l
}

function Get-FreePort([int]$preferred) {
    $p = $preferred
    while (-not (Test-PortFree $p)) { $p++ }
    return $p
}

function Read-Port([string]$what, [int]$preferred) {
    $suggest = Get-FreePort $preferred
    while ($true) {
        $v = Read-Default "$what port" "$suggest"
        $n = 0
        if (-not [int]::TryParse($v, [ref]$n) -or $n -lt 1024 -or $n -gt 65535) { Write-Note "Enter a port from 1024 to 65535."; continue }
        if (-not (Test-PortFree $n)) { Write-Note "Port $n is already in use on this PC."; continue }
        return $n
    }
}

function Wait-Port([int]$port, [int]$seconds) {
    $deadline = (Get-Date).AddSeconds($seconds)
    while ((Get-Date) -lt $deadline) {
        try {
            $c = New-Object Net.Sockets.TcpClient
            $c.Connect("127.0.0.1", $port)
            $c.Close()
            return $true
        } catch { Start-Sleep -Milliseconds 700 }
    }
    return $false
}

# --------------------------------------------------------------------------
# PostgreSQL
# --------------------------------------------------------------------------

function Find-PostgresBin {
    $candidates = @()
    $reg = "HKLM:\SOFTWARE\PostgreSQL\Installations"
    if (Test-Path $reg) {
        foreach ($k in Get-ChildItem $reg) {
            $base = (Get-ItemProperty $k.PSPath -ErrorAction SilentlyContinue)."Base Directory"
            if ($base) { $candidates += (Join-Path $base "bin") }
        }
    }
    $cmd = Get-Command psql.exe -ErrorAction SilentlyContinue
    if ($cmd) { $candidates += (Split-Path $cmd.Source) }
    foreach ($root in @($env:ProgramFiles, ${env:ProgramFiles(x86)})) {
        if ($root -and (Test-Path "$root\PostgreSQL")) {
            Get-ChildItem "$root\PostgreSQL" -Directory | Sort-Object { [double]($_.Name -replace '[^\d.]', '') } -Descending |
                ForEach-Object { $candidates += (Join-Path $_.FullName "bin") }
        }
    }
    foreach ($c in $candidates) { if (Test-Path (Join-Path $c "psql.exe")) { return $c } }
    return $null
}

function Find-PostgresPort {
    $reg = "HKLM:\SOFTWARE\PostgreSQL\Services"
    if (Test-Path $reg) {
        foreach ($k in Get-ChildItem $reg) {
            $p = (Get-ItemProperty $k.PSPath -ErrorAction SilentlyContinue).Port
            if ($p) { return [int]$p }
        }
    }
    return 5432
}

$script:Psql = $null
$script:Pg = @{}

# Runs SQL as the PostgreSQL superuser; returns the output lines. -Database
# defaults to "postgres".
function Invoke-Psql {
    param([string]$Sql, [string]$File, [string]$Database = "postgres", [switch]$Quiet)
    $env:PGPASSWORD = $script:Pg.Password
    $env:PGCLIENTENCODING = "UTF8"
    $env:PGOPTIONS = "-c client_min_messages=warning"   # no NOTICE chatter
    $psqlArgs = @("-X", "-q", "-v", "ON_ERROR_STOP=1", "-A", "-t", "-h", $script:Pg.Host, "-p", "$($script:Pg.Port)", "-U", $script:Pg.User, "-d", $Database)
    if ($File) { $psqlArgs += @("-f", $File) } else { $psqlArgs += @("-c", $Sql) }
    # Windows PowerShell turns a native program's stderr into errors; read
    # it as text and judge by the exit code instead.
    $eap = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        $out = & $script:Psql @psqlArgs 2>&1 | ForEach-Object { "$_" }
        $code = $LASTEXITCODE
    } finally {
        $ErrorActionPreference = $eap
        Remove-Item Env:\PGPASSWORD, Env:\PGOPTIONS -ErrorAction SilentlyContinue
    }
    if ($code -ne 0) { throw "PostgreSQL said: $($out -join ' ')" }
    if (-not $Quiet) { return $out }
}

# The first line of a query's answer, trimmed.
function Get-PsqlValue([string]$Sql, [string]$Database = "postgres") {
    $v = Invoke-Psql -Sql $Sql -Database $Database | Select-Object -First 1
    if ($null -eq $v) { return "" }
    return "$v".Trim()
}

function Install-Postgres([int]$port, [string]$superPassword) {
    $exe = Get-ChildItem (Join-Path $Package "prereqs") -Filter "postgresql-*-windows-x64.exe" -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($exe) {
        $path = $exe.FullName
    } else {
        $path = Join-Path $env:TEMP (Split-Path $PostgresInstallerUrl -Leaf)
        Write-Host "    Downloading PostgreSQL ($PostgresInstallerUrl) ..."
        [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
        try {
            Invoke-WebRequest -Uri $PostgresInstallerUrl -OutFile $path -UseBasicParsing
        } catch {
            throw "Could not download PostgreSQL. Download the Windows x64 installer from https://www.enterprisedb.com/downloads/postgres-postgresql-downloads, put it in the 'prereqs' folder of this package, and run Install.cmd again."
        }
    }
    Write-Host "    Installing PostgreSQL silently (a few minutes) ..."
    $p = Start-Process -FilePath $path -Wait -PassThru -ArgumentList @(
        "--mode", "unattended", "--unattendedmodeui", "minimal",
        "--superaccount", "postgres", "--superpassword", "`"$superPassword`"",
        "--serverport", "$port", "--disable-components", "pgAdmin,stackbuilder")
    if ($p.ExitCode -ne 0) { throw "The PostgreSQL installer stopped with code $($p.ExitCode)." }
}

# --------------------------------------------------------------------------
# Start
# --------------------------------------------------------------------------

if (-not (Test-Admin)) {
    Write-Host "Restarting as Administrator ..."
    Start-Process powershell.exe -Verb RunAs -ArgumentList @("-NoProfile", "-ExecutionPolicy", "Bypass", "-File", "`"$PSCommandPath`"")
    exit
}

foreach ($need in @("bin\erp-api.exe", "bin\erpctl.exe", "migrations", "web\server.js", "node\node.exe")) {
    if (-not (Test-Path (Join-Path $Package $need))) { throw "This package is incomplete: $need is missing. Build it again with build-package.ps1." }
}
$hasPos = Test-Path (Join-Path $Package "pos\erp_pos_app.exe")
$version = "dev"
if (Test-Path (Join-Path $Package "version.txt")) { $version = (Get-Content (Join-Path $Package "version.txt") -Raw).Trim() }

Clear-Host
Write-Host "$Product $version - installation" -ForegroundColor White
Write-Host "Press Enter to accept a value in [brackets]."

# 1. Where -------------------------------------------------------------------
Write-Step "Installation folder"
$InstallDir = Read-Default "Install to" (Join-Path $env:ProgramFiles "ADR ERP")
if (Test-Path (Join-Path $InstallDir "config\install.json")) {
    throw "$Product is already installed in $InstallDir. Uninstall it first, or choose another folder."
}

# 2. PostgreSQL -------------------------------------------------------------
Write-Step "PostgreSQL"
$bin = Find-PostgresBin
$installPg = $false
if ($bin) {
    Write-Ok "Found PostgreSQL tools in $bin"
    $script:Pg.Host = Read-Default "Server" "localhost"
    $script:Pg.Port = [int](Read-Default "Port" "$(Find-PostgresPort)")
    $script:Pg.User = Read-Default "Superuser name" "postgres"
    $script:Pg.Password = Read-Secret "Superuser password"
} else {
    $bundled = Join-Path $Package "tools\pgsql\bin"
    Write-Note "PostgreSQL isn't installed on this PC."
    if (Read-YesNo "Install PostgreSQL 16 now?" $true) {
        $installPg = $true
        $script:Pg.Host = "localhost"
        $script:Pg.Port = Read-Port "PostgreSQL" 5432
        $script:Pg.User = "postgres"
        Write-Host "    Choose the password of PostgreSQL's 'postgres' superuser (keep it safe)."
        $script:Pg.Password = Read-NewSecret "Superuser password"
    } elseif (Test-Path (Join-Path $bundled "psql.exe")) {
        Write-Host "    Using a PostgreSQL server elsewhere (another PC, or Docker)."
        $bin = $bundled
        $script:Pg.Host = Read-Default "Server" "localhost"
        $script:Pg.Port = [int](Read-Default "Port" "5432")
        $script:Pg.User = Read-Default "Superuser name" "postgres"
        $script:Pg.Password = Read-Secret "Superuser password"
    } else {
        throw "PostgreSQL is needed. Install it, or run Install.cmd again and let it install PostgreSQL."
    }
}

# 3. The database --------------------------------------------------------------
Write-Step "Database"
while ($true) {
    $DbName = (Read-Default "New database name" "adr_erp").ToLower()
    if ($DbName -match '^[a-z_][a-z0-9_]{0,50}$') { break }
    Write-Note "Use lower-case letters, digits and _ (start with a letter)."
}

# 4. The business and its subscription ------------------------------------------
Write-Step "Your business"
while ($true) {
    $LegalName = Read-Default "Business legal name" ""
    if ($LegalName) { break }
}
$TradeName = Read-Default "Trade name (optional)" ""
$Gstin = Read-Default "GSTIN (optional)" ""
$slug = ($LegalName.ToLower() -replace '[^a-z0-9]+', '-').Trim('-')
if ($slug.Length -gt 40) { $slug = $slug.Substring(0, 40).Trim('-') }
if ($slug.Length -lt 3) { $slug = "my-shop" }
while ($true) {
    $MerchantCode = (Read-Default "Merchant code (typed when signing in)" $slug).ToLower()
    if ($MerchantCode -match '^[a-z0-9][a-z0-9-]{2,39}$') { break }
    Write-Note "3 to 40 lower-case letters, digits and hyphens."
}
$BranchName = Read-Default "First branch name" "Main"
$BranchCode = (Read-Default "First branch code" "MAIN").ToUpper()

Write-Step "Owner account (Merchant Admin)"
while ($true) {
    $AdminName = Read-Default "Owner's name" ""
    if ($AdminName) { break }
}
while ($true) {
    $AdminEmail = (Read-Default "Owner's email (sign-in)" "").ToLower()
    if ($AdminEmail -match '^[^@\s]+@[^@\s]+\.[^@\s]+$') { break }
    Write-Note "Enter a valid email."
}
$AdminPassword = Read-NewSecret "Owner's password"

Write-Step "Platform admin (manages plans and subscriptions at /platform)"
$PlatformEmail = (Read-Default "Platform admin email" $AdminEmail).ToLower()
if (Read-YesNo "Use the owner's password for the platform admin too?" $false) {
    $PlatformPassword = $AdminPassword
} else {
    $PlatformPassword = Read-NewSecret "Platform admin password"
}

Write-Step "Network"
$ApiPort = Read-Port "API" 8080
$WebPort = Read-Port "Web admin" 3000
$Lan = Read-YesNo "Will other computers or tills on your network connect to this PC?" $false

Write-Host ""
if (-not (Read-YesNo "Ready to install. Continue?" $true)) { Write-Host "Nothing was changed."; exit }

New-Item -ItemType Directory -Force -Path (Join-Path $InstallDir "logs") | Out-Null
Start-Transcript -Path (Join-Path $InstallDir "logs\install.log") -Append | Out-Null

$createdDb = $false
$createdRole = $false
$erpAppExisted = $true
$AppRole = "${DbName}_app"
try {
    # ---- PostgreSQL ----------------------------------------------------------
    if ($installPg) {
        Write-Step "Installing PostgreSQL 16"
        Install-Postgres $script:Pg.Port $script:Pg.Password
        $bin = Find-PostgresBin
        if (-not $bin) { throw "PostgreSQL was installed but its tools weren't found." }
        Write-Ok "Installed ($bin)"
    }
    $script:Psql = Join-Path $bin "psql.exe"
    $ver = Get-PsqlValue "SHOW server_version_num"
    if ([int]$ver -lt 130000) { throw "PostgreSQL 13 or newer is needed (found $ver)." }
    if ((Get-PsqlValue "SELECT rolsuper FROM pg_roles WHERE rolname = current_user") -ne "t") { throw "'$($script:Pg.User)' isn't a PostgreSQL superuser." }
    Write-Ok "Connected to PostgreSQL as $($script:Pg.User)"

    # ---- Database and roles --------------------------------------------------
    Write-Step "Creating database '$DbName'"
    if ((Get-PsqlValue "SELECT count(*) FROM pg_database WHERE datname = '$DbName'") -ne "0") {
        throw "A database named '$DbName' already exists. It was left untouched; run Install.cmd again with another name."
    }
    if ((Get-PsqlValue "SELECT count(*) FROM pg_roles WHERE rolname = '$AppRole'") -ne "0") {
        $AppRole = "${DbName}_app_$((New-RandomText 5).ToLower())"
    }
    $erpAppExisted = ((Get-PsqlValue "SELECT count(*) FROM pg_roles WHERE rolname = 'erp_app'") -ne "0")
    Invoke-Psql -Sql "CREATE DATABASE `"$DbName`" ENCODING 'UTF8' TEMPLATE template0" -Quiet
    $createdDb = $true
    Invoke-Psql -Database $DbName -Quiet -Sql "CREATE TABLE IF NOT EXISTS erp_schema_migrations (filename text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())"

    $files = Get-ChildItem (Join-Path $Package "migrations") -Filter "*.sql" | Sort-Object Name
    $i = 0
    foreach ($f in $files) {
        $i++
        Write-Progress -Activity "Setting up the database" -Status $f.Name -PercentComplete ([int](100 * $i / $files.Count))
        Invoke-Psql -Database $DbName -File $f.FullName -Quiet
        Invoke-Psql -Database $DbName -Quiet -Sql "INSERT INTO erp_schema_migrations (filename) VALUES ('$($f.Name)') ON CONFLICT DO NOTHING"
    }
    Write-Progress -Activity "Setting up the database" -Completed
    Write-Ok "$($files.Count) migrations applied"

    # erp_app holds the API's privileges (migrations/004). Created just now,
    # it can't sign in (it was made with a published password); an erp_app
    # that was already here belongs to another system and is left alone.
    if (-not $erpAppExisted) { Invoke-Psql -Quiet -Sql "ALTER ROLE erp_app NOLOGIN PASSWORD NULL" }
    $AppPassword = New-RandomText 32
    Invoke-Psql -Quiet -Sql "CREATE ROLE `"$AppRole`" LOGIN PASSWORD '$AppPassword' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS NOREPLICATION IN ROLE erp_app"
    $createdRole = $true
    Invoke-Psql -Quiet -Sql "REVOKE CONNECT ON DATABASE `"$DbName`" FROM PUBLIC; GRANT CONNECT ON DATABASE `"$DbName`" TO `"$AppRole`""
    Write-Ok "Database user '$AppRole' created (row-level security applies to it)"

    # ---- Files ---------------------------------------------------------------
    Write-Step "Copying $Product to $InstallDir"
    foreach ($d in @("bin", "migrations", "web", "node", "icons", "pos")) {
        $src = Join-Path $Package $d
        if (Test-Path $src) { Copy-Item $src -Destination $InstallDir -Recurse -Force }
    }
    Copy-Item (Join-Path $Package "uninstall.ps1") -Destination $InstallDir -Force
    Copy-Item (Join-Path $Package "Uninstall.cmd") -Destination $InstallDir -Force
    $configDir = Join-Path $InstallDir "config"
    New-Item -ItemType Directory -Force -Path $configDir | Out-Null

    $dsn = "postgres://${AppRole}:$AppPassword@$($script:Pg.Host):$($script:Pg.Port)/${DbName}?sslmode=disable"
    Write-TextFile (Join-Path $configDir "erp.env") (@(
            "DATABASE_DSN=$dsn",
            "JWT_SECRET=$(New-RandomHex 48)",
            "HTTP_ADDR=:$ApiPort",
            "DEV_AUTH_TOOLS_ENABLED=false"
        ) -join "`r`n")
    # Only Administrators and SYSTEM can read the configuration.
    & icacls.exe $configDir /inheritance:r /grant:r "*S-1-5-32-544:(OI)(CI)F" "*S-1-5-18:(OI)(CI)F" | Out-Null

    # ---- Subscription and business ---------------------------------------------
    Write-Step "Subscription plan"
    $env:DATABASE_DSN = $dsn
    $eap = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    $planLines = & (Join-Path $InstallDir "bin\erpctl.exe") plans 2>&1 | ForEach-Object { "$_" }
    $code = $LASTEXITCODE
    $ErrorActionPreference = $eap
    if ($code -ne 0) { throw "Could not read the plans: $($planLines -join ' ')" }
    $plans = @()
    foreach ($l in $planLines) {
        $p = $l -split "`t"
        if ($p.Count -ge 3) { $plans += [pscustomobject]@{ Code = $p[0]; Name = $p[1]; Trial = [int]$p[2] } }
    }
    for ($n = 0; $n -lt $plans.Count; $n++) {
        $t = ""
        if ($plans[$n].Trial -gt 0) { $t = " ($($plans[$n].Trial)-day free trial available)" }
        Write-Host ("    {0}. {1}{2}" -f ($n + 1), $plans[$n].Name, $t)
    }
    while ($true) {
        $pick = Read-Default "Plan number" "1"
        $k = 0
        if ([int]::TryParse($pick, [ref]$k) -and $k -ge 1 -and $k -le $plans.Count) { break }
    }
    $Plan = $plans[$k - 1]
    $Trial = $false
    if ($Plan.Trial -gt 0) { $Trial = Read-YesNo "Start the $($Plan.Trial)-day free trial of $($Plan.Name)?" $true }

    Write-Step "Setting up $LegalName on $($Plan.Name)"
    $env:ERP_ADMIN_PASSWORD = $AdminPassword
    $env:ERP_PLATFORM_PASSWORD = $PlatformPassword
    $setupArgs = @("setup", "--merchant-code", $MerchantCode, "--legal-name", $LegalName, "--trade-name", $TradeName, "--gstin", $Gstin,
        "--branch-name", $BranchName, "--branch-code", $BranchCode, "--admin-name", $AdminName, "--admin-email", $AdminEmail,
        "--plan", $Plan.Code, "--platform-email", $PlatformEmail, "--trial=$($Trial.ToString().ToLower())")
    $eap = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        $result = & (Join-Path $InstallDir "bin\erpctl.exe") @setupArgs 2>&1 | ForEach-Object { "$_" }
        $code = $LASTEXITCODE
    } finally {
        $ErrorActionPreference = $eap
        Remove-Item Env:\ERP_ADMIN_PASSWORD, Env:\ERP_PLATFORM_PASSWORD, Env:\DATABASE_DSN -ErrorAction SilentlyContinue
    }
    if ($code -ne 0) { throw ($result -join " ") }
    Write-Ok "Business, owner, first branch and subscription created; demo data switched off"

    # ---- Runtime settings for the web admin and the POS ---------------------------
    Write-TextFile (Join-Path $InstallDir "web\public\erp-config.js") (@(
            "// Written by the $Product installer.",
            "window.ERP_API_BASE_URL = `"http://localhost:$ApiPort`";",
            "window.ERP_MERCHANT_CODE = `"$MerchantCode`";"
        ) -join "`r`n")
    if ($hasPos) {
        Write-TextFile (Join-Path $InstallDir "pos\erp_pos.json") "{`"api_base_url`": `"http://localhost:$ApiPort`"}"
    }

    # ---- Background services (start with Windows) -----------------------------------
    Write-Step "Starting the services"
    $binDir = Join-Path $InstallDir "bin"
    Write-TextFile (Join-Path $binDir "run-api.cmd") (@(
            "@echo off",
            "rem $Product API - started by the scheduled task '$Product API'.",
            "cd /d `"%~dp0..`"",
            "for /f `"usebackq tokens=1,* delims==`" %%A in (`"config\erp.env`") do set `"%%A=%%B`"",
            "`"bin\erp-api.exe`" >> `"logs\api.log`" 2>&1"
        ) -join "`r`n")
    Write-TextFile (Join-Path $binDir "run-web.cmd") (@(
            "@echo off",
            "rem $Product web admin - started by the scheduled task '$Product Web'.",
            "cd /d `"%~dp0..\web`"",
            "set PORT=$WebPort",
            "set HOSTNAME=0.0.0.0",
            "set NODE_ENV=production",
            "`"..\node\node.exe`" server.js >> `"..\logs\web.log`" 2>&1"
        ) -join "`r`n")
    $settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable `
        -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) -ExecutionTimeLimit ([TimeSpan]::Zero)
    $principal = New-ScheduledTaskPrincipal -UserId "SYSTEM" -LogonType ServiceAccount -RunLevel Highest
    $trigger = New-ScheduledTaskTrigger -AtStartup
    foreach ($t in @(@("$Product API", "run-api.cmd"), @("$Product Web", "run-web.cmd"))) {
        $action = New-ScheduledTaskAction -Execute "cmd.exe" -Argument "/c `"$(Join-Path $binDir $t[1])`"" -WorkingDirectory $InstallDir
        Register-ScheduledTask -TaskName $t[0] -Action $action -Trigger $trigger -Principal $principal -Settings $settings -Force | Out-Null
        Start-ScheduledTask -TaskName $t[0]
    }
    if (-not (Wait-Port $ApiPort 60)) { throw "The API didn't start. See $InstallDir\logs\api.log" }
    Write-Ok "API on port $ApiPort"
    if (-not (Wait-Port $WebPort 60)) { throw "The web admin didn't start. See $InstallDir\logs\web.log" }
    Write-Ok "Web admin on port $WebPort"

    if ($Lan) {
        foreach ($r in @(@("$Product API", $ApiPort), @("$Product Web", $WebPort))) {
            New-NetFirewallRule -DisplayName $r[0] -Group $Product -Direction Inbound -Protocol TCP -LocalPort $r[1] -Action Allow -Profile Private, Domain | Out-Null
        }
        Write-Ok "Firewall opened for ports $ApiPort and $WebPort (private and domain networks)"
    }

    # ---- Shortcuts -------------------------------------------------------------------
    Write-Step "Desktop and Start menu"
    $shell = New-Object -ComObject WScript.Shell
    $desktop = [Environment]::GetFolderPath("CommonDesktopDirectory")
    $menu = Join-Path ([Environment]::GetFolderPath("CommonPrograms")) $Product
    New-Item -ItemType Directory -Force -Path $menu | Out-Null
    $adminUrl = "http://localhost:$WebPort"
    $edge = @("${env:ProgramFiles(x86)}\Microsoft\Edge\Application\msedge.exe", "$env:ProgramFiles\Microsoft\Edge\Application\msedge.exe") |
        Where-Object { Test-Path $_ } | Select-Object -First 1
    foreach ($dir in @($desktop, $menu)) {
        $s = $shell.CreateShortcut((Join-Path $dir "ADR ERP Admin.lnk"))
        if ($edge) {
            # Its own window, like an app.
            $s.TargetPath = $edge
            $s.Arguments = "--app=$adminUrl"
        } else {
            $s.TargetPath = "$env:WINDIR\explorer.exe"
            $s.Arguments = $adminUrl
        }
        $s.IconLocation = (Join-Path $InstallDir "icons\admin.ico")
        $s.Description = "$Product back office"
        $s.Save()
        if ($hasPos) {
            $s = $shell.CreateShortcut((Join-Path $dir "ADR POS.lnk"))
            $s.TargetPath = (Join-Path $InstallDir "pos\erp_pos_app.exe")
            $s.WorkingDirectory = (Join-Path $InstallDir "pos")
            $s.IconLocation = (Join-Path $InstallDir "pos\erp_pos_app.exe")
            $s.Description = "$Product point of sale"
            $s.Save()
        }
    }
    $s = $shell.CreateShortcut((Join-Path $menu "Uninstall $Product.lnk"))
    $s.TargetPath = (Join-Path $InstallDir "Uninstall.cmd")
    $s.Save()

    # ---- Apps & features, and what was installed ---------------------------------------
    $key = "HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\ADR-ERP"
    New-Item -Path $key -Force | Out-Null
    $props = @{
        DisplayName = $Product; DisplayVersion = $version; Publisher = "ADR"; InstallLocation = $InstallDir
        DisplayIcon = (Join-Path $InstallDir "icons\admin.ico"); UninstallString = "`"$(Join-Path $InstallDir 'Uninstall.cmd')`""
    }
    foreach ($p in $props.GetEnumerator()) { New-ItemProperty -Path $key -Name $p.Key -Value $p.Value -PropertyType String -Force | Out-Null }
    New-ItemProperty -Path $key -Name "NoModify" -Value 1 -PropertyType DWord -Force | Out-Null

    $info = [ordered]@{
        product = $Product; version = $version; installed_at = (Get-Date).ToString("s"); install_dir = $InstallDir
        postgres = [ordered]@{ host = $script:Pg.Host; port = $script:Pg.Port; database = $DbName; app_role = $AppRole; installed_by_us = $installPg; erp_app_created = (-not $erpAppExisted) }
        api_port = $ApiPort; web_port = $WebPort; lan = $Lan; merchant_code = $MerchantCode; plan = $Plan.Code; trial = $Trial
        admin_email = $AdminEmail; platform_email = $PlatformEmail
    }
    Write-TextFile (Join-Path $configDir "install.json") ($info | ConvertTo-Json -Depth 4)

    $summary = @"
$Product $version is installed.

  Back office:       $adminUrl            (desktop: "ADR ERP Admin")
  Merchant code:     $MerchantCode
  Owner sign-in:     $AdminEmail
  Plan:              $($Plan.Name)$(if ($Trial) { " (free trial)" })
  Subscription admin: $adminUrl/platform   ($PlatformEmail)
  API:               http://localhost:$ApiPort
  Database:          $DbName on $($script:Pg.Host):$($script:Pg.Port)
  Installed in:      $InstallDir

First steps:
  1. Open "ADR ERP Admin" and sign in as the owner.
  2. Organization > POS Terminals: add a till and click "Pair" to get a code.
  3. Open "ADR POS" and enter that code to pair this PC as the till.
$(if ($Lan) { "`nOther tills on the network: use http://$($env:COMPUTERNAME):$ApiPort as the server address." })
Logs: $InstallDir\logs
"@
    Write-TextFile (Join-Path $InstallDir "INSTALLED.txt") $summary
    Write-Host ""
    Write-Host $summary -ForegroundColor Green
    if ($edge) { Start-Process $edge "--app=$adminUrl" } else { Start-Process $adminUrl }
}
catch {
    Write-Host ""
    Write-Host "Installation failed: $($_.Exception.Message)" -ForegroundColor Red
    # Undo only what this run created; an existing database or role is never touched.
    try {
        if ($script:Psql) {
            if (-not $erpAppExisted) { Invoke-Psql -Quiet -Sql "DO `$`$ BEGIN IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'erp_app') THEN ALTER ROLE erp_app NOLOGIN PASSWORD NULL; END IF; END `$`$" }
            if ($createdDb) { Invoke-Psql -Quiet -Sql "DROP DATABASE IF EXISTS `"$DbName`" WITH (FORCE)" }
            if ($createdRole) { Invoke-Psql -Quiet -Sql "DROP ROLE IF EXISTS `"$AppRole`"" }
        }
        foreach ($t in @("$Product API", "$Product Web")) { Unregister-ScheduledTask -TaskName $t -Confirm:$false -ErrorAction SilentlyContinue }
    } catch { Write-Note "Cleanup: $($_.Exception.Message)" }
    Write-Note "The log is in $InstallDir\logs\install.log"
    Stop-Transcript | Out-Null
    Read-Host "Press Enter to close"
    exit 1
}
Stop-Transcript | Out-Null
Read-Host "Press Enter to close"
