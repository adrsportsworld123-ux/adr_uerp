<#
  ADR ERP - uninstall. Run Uninstall.cmd (in the installation folder, or
  from Start menu > ADR ERP > Uninstall ADR ERP, or Apps & features).

  Removes what install.ps1 put on this PC: the background tasks and their
  programs, firewall rules, shortcuts, the Apps & features entry and the
  program files.

  The database (your business data) is KEPT unless you choose to delete
  it; before deleting, a full backup (pg_dump) is written to
  Public Documents\ADR ERP backups. PostgreSQL itself is never removed.

  Unattended:  Uninstall.cmd -Yes [-DeleteDatabase [-NoBackup]]
               (with -DeleteDatabase the PostgreSQL superuser's password
               comes from the ERP_PG_PASSWORD environment variable)
#>
[CmdletBinding()]
param(
    [string]$InstallDir,
    [switch]$Yes,
    [switch]$DeleteDatabase,
    [switch]$NoBackup,
    [string]$PgUser = "postgres"
)

$ErrorActionPreference = "Stop"
$Product = "ADR ERP"

function Test-Admin {
    $id = [Security.Principal.WindowsIdentity]::GetCurrent()
    (New-Object Security.Principal.WindowsPrincipal $id).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}
function Write-Step([string]$text) { Write-Host ""; Write-Host "==> $text" -ForegroundColor Cyan }
function Write-Ok([string]$text) { Write-Host "    $text" -ForegroundColor Green }
function Write-Note([string]$text) { Write-Host "    $text" -ForegroundColor Yellow }
function Read-YesNo([string]$prompt, [bool]$default) {
    $d = "y/N"
    if ($default) { $d = "Y/n" }
    while ($true) {
        $v = Read-Host "$prompt ($d)"
        if ([string]::IsNullOrWhiteSpace($v)) { return $default }
        switch ($v.Trim().ToLower()) { "y" { return $true } "yes" { return $true } "n" { return $false } "no" { return $false } }
    }
}
function Close-Window { if (-not $Yes) { Read-Host "Press Enter to close" | Out-Null } }

if (-not $InstallDir) {
    $InstallDir = (Get-ItemProperty "HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\ADR-ERP" -ErrorAction SilentlyContinue).InstallLocation
}
if (-not $InstallDir) { throw "Where $Product is installed isn't known. Run Uninstall.cmd from its installation folder." }
$InstallDir = [IO.Path]::GetFullPath($InstallDir.TrimEnd('\', '.'))

if (-not (Test-Admin)) {
    Write-Host "Restarting as Administrator ..."
    $again = @("-NoProfile", "-ExecutionPolicy", "Bypass", "-File", "`"$PSCommandPath`"", "-InstallDir", "`"$InstallDir`"", "-PgUser", $PgUser)
    if ($Yes) { $again += "-Yes" }
    if ($DeleteDatabase) { $again += "-DeleteDatabase" }
    if ($NoBackup) { $again += "-NoBackup" }
    Start-Process powershell.exe -Verb RunAs -ArgumentList $again
    exit
}

$infoPath = Join-Path $InstallDir "config\install.json"
if (-not (Test-Path $infoPath)) { throw "$InstallDir has no config\install.json: it isn't an $Product installation." }
$info = Get-Content $infoPath -Raw | ConvertFrom-Json
$pg = $info.postgres

Write-Host "$Product $($info.version) - uninstall" -ForegroundColor White
Write-Host "    Installed in:  $InstallDir"
Write-Host "    Database:      $($pg.database) on $($pg.host):$($pg.port) (kept unless you choose otherwise)"
if (-not $Yes -and -not (Read-YesNo "Uninstall $Product from this PC?" $false)) { Write-Host "Nothing was changed."; Close-Window; exit }

# ---- The database (asked first, so a wrong password stops before anything is removed)
$dropDb = $false
if ($DeleteDatabase) { $dropDb = $true }
elseif (-not $Yes) {
    Write-Host ""
    Write-Note "The database '$($pg.database)' holds all your business data (sales, stock, accounts)."
    $dropDb = Read-YesNo "Delete the database too? (No keeps it, so a reinstall can be pointed at it)" $false
}

$psql = $null
$pgPassword = $null
if ($dropDb) {
    $bins = @()
    $reg = "HKLM:\SOFTWARE\PostgreSQL\Installations"
    if (Test-Path $reg) { foreach ($k in Get-ChildItem $reg) { $b = (Get-ItemProperty $k.PSPath -ErrorAction SilentlyContinue)."Base Directory"; if ($b) { $bins += (Join-Path $b "bin") } } }
    $bins += (Join-Path $InstallDir "tools\pgsql\bin")
    $bin = $bins | Where-Object { (Test-Path (Join-Path $_ "psql.exe")) -and (Test-Path (Join-Path $_ "pg_dump.exe")) } | Select-Object -First 1
    if (-not $bin) { throw "psql and pg_dump weren't found, so the database can't be backed up and deleted. Run again and keep the database." }
    $psql = Join-Path $bin "psql.exe"
    $pgDump = Join-Path $bin "pg_dump.exe"
    if ($env:ERP_PG_PASSWORD) { $pgPassword = $env:ERP_PG_PASSWORD }
    elseif ($Yes) { throw "-DeleteDatabase with -Yes needs the superuser's password in ERP_PG_PASSWORD." }
    else {
        if (-not $PSBoundParameters.ContainsKey("PgUser")) { $u = Read-Host "PostgreSQL superuser name [$PgUser]"; if ($u) { $PgUser = $u.Trim() } }
        $s = Read-Host "PostgreSQL superuser password" -AsSecureString
        $b = [Runtime.InteropServices.Marshal]::SecureStringToBSTR($s)
        try { $pgPassword = [Runtime.InteropServices.Marshal]::PtrToStringBSTR($b) } finally { [Runtime.InteropServices.Marshal]::ZeroFreeBSTR($b) }
    }
}

function Invoke-Pg([string]$exe, [string[]]$arguments) {
    $env:PGPASSWORD = $pgPassword
    $env:PGOPTIONS = "-c client_min_messages=warning"
    $eap = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        $out = & $exe @arguments 2>&1 | ForEach-Object { "$_" }
        $code = $LASTEXITCODE
    } finally {
        $ErrorActionPreference = $eap
        Remove-Item Env:\PGPASSWORD, Env:\PGOPTIONS -ErrorAction SilentlyContinue
    }
    if ($code -ne 0) { throw "PostgreSQL said: $($out -join ' ')" }
    return $out
}
function Invoke-Sql([string]$sql) {
    Invoke-Pg $psql @("-X", "-q", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-h", $pg.host, "-p", "$($pg.port)", "-U", $PgUser, "-d", "postgres", "-c", $sql)
}

if ($dropDb) {
    # Fails here - wrong password, server down - before anything is removed.
    if (("$(Invoke-Sql "SELECT rolsuper FROM pg_roles WHERE rolname = current_user")").Trim() -ne "t") { throw "'$PgUser' isn't a PostgreSQL superuser." }
}

$failures = @()
function Invoke-Step([string]$what, [scriptblock]$do) {
    try { & $do; Write-Ok $what } catch { $script:failures += "$what - $($_.Exception.Message)"; Write-Note "$($what): $($_.Exception.Message)" }
}

Write-Step "Stopping $Product"
Invoke-Step "Background tasks removed" {
    foreach ($t in @("$Product API", "$Product Web")) {
        if (Get-ScheduledTask -TaskName $t -ErrorAction SilentlyContinue) {
            Stop-ScheduledTask -TaskName $t -ErrorAction SilentlyContinue
            Unregister-ScheduledTask -TaskName $t -Confirm:$false
        }
    }
}
Invoke-Step "Programs stopped" {
    # The runners' programs outlive their cmd.exe; stop them by path (the
    # till too, if it's open).
    $roots = @("bin", "node", "pos") | ForEach-Object { (Join-Path $InstallDir $_) + '\' }
    Get-CimInstance Win32_Process | Where-Object { $p = $_.ExecutablePath; $p -and ($roots | Where-Object { $p.StartsWith($_, [StringComparison]::OrdinalIgnoreCase) }) } |
        ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }
    # cmd.exe runners stopped above; give Windows a moment to release files.
    Start-Sleep -Seconds 2
}

if ($dropDb) {
    Write-Step "Database"
    $backupOk = $NoBackup
    if (-not $NoBackup) {
        Invoke-Step "Backup written" {
            $dir = Join-Path ([Environment]::GetFolderPath("CommonDocuments")) "$Product backups"
            New-Item -ItemType Directory -Force -Path $dir | Out-Null
            $file = Join-Path $dir ("{0}-{1}.dump" -f $pg.database, (Get-Date -Format "yyyyMMdd-HHmmss"))
            Invoke-Pg $pgDump @("-h", $pg.host, "-p", "$($pg.port)", "-U", $PgUser, "-d", $pg.database, "-Fc", "-f", $file) | Out-Null
            if (-not (Test-Path $file) -or (Get-Item $file).Length -eq 0) { throw "the backup file is empty" }
            Write-Host "    $file  (restore: pg_restore -d <new database> `"$file`")"
            $script:backupOk = $true
        }
    }
    if ($backupOk) {
        Invoke-Step "Database '$($pg.database)' deleted" { Invoke-Sql "DROP DATABASE IF EXISTS `"$($pg.database)`" WITH (FORCE)" | Out-Null }
        Invoke-Step "Database user '$($pg.app_role)' deleted" { Invoke-Sql "DROP ROLE IF EXISTS `"$($pg.app_role)`"" | Out-Null }
        if ($pg.erp_app_created) {
            # Made by this installation; still used by another database
            # means DROP fails, and it stays (it can't sign in).
            try { Invoke-Sql "DROP ROLE IF EXISTS erp_app" | Out-Null; Write-Ok "Role 'erp_app' deleted" }
            catch { Write-Note "Role 'erp_app' kept: another database still uses it." }
        }
    } else {
        Write-Note "The backup failed, so the database was NOT deleted."
    }
} else {
    Write-Step "Database"
    Write-Ok "Kept: '$($pg.database)' on $($pg.host):$($pg.port) (its user '$($pg.app_role)' too)"
}

Write-Step "Removing $Product"
Invoke-Step "Firewall rules removed" { Get-NetFirewallRule -Group $Product -ErrorAction SilentlyContinue | Remove-NetFirewallRule }
Invoke-Step "Shortcuts removed" {
    $desktop = [Environment]::GetFolderPath("CommonDesktopDirectory")
    foreach ($n in @("ADR ERP Admin.lnk", "ADR POS.lnk")) { Remove-Item (Join-Path $desktop $n) -Force -ErrorAction SilentlyContinue }
    $menu = Join-Path ([Environment]::GetFolderPath("CommonPrograms")) $Product
    if (Test-Path $menu) { Remove-Item $menu -Recurse -Force }
}
Invoke-Step "Apps & features entry removed" {
    $key = "HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\ADR-ERP"
    if (Test-Path $key) { Remove-Item $key -Recurse -Force }
}
Invoke-Step "Program files removed" {
    # Exactly what install.ps1 put there; anything else in the folder stays.
    foreach ($n in @("bin", "migrations", "web", "node", "icons", "pos", "tools", "uninstall.ps1", "Uninstall.cmd", "INSTALLED.txt", "logs", "config")) {
        $p = Join-Path $InstallDir $n
        if (Test-Path $p) { Remove-Item $p -Recurse -Force }
    }
    if ((Test-Path $InstallDir) -and -not (Get-ChildItem $InstallDir -Force)) { Remove-Item $InstallDir -Force }
}

Write-Host ""
if ($failures.Count -eq 0) {
    Write-Host "$Product was uninstalled." -ForegroundColor Green
} else {
    Write-Host "$Product was uninstalled, except:" -ForegroundColor Yellow
    $failures | ForEach-Object { Write-Host "  - $_" -ForegroundColor Yellow }
}
if ($info.postgres.installed_by_us) { Write-Note "PostgreSQL was kept; remove it from Apps & features if nothing else uses it." }
if ($PSCommandPath -like "$env:TEMP\*") { Remove-Item $PSCommandPath -Force -ErrorAction SilentlyContinue }
Close-Window
if ($failures.Count -gt 0) { exit 1 }
