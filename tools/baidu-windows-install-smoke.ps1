param([Parameter(Mandatory = $true)][string]$InstallerPath)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
if ($env:GITHUB_ACTIONS -ne 'true' -or $env:RUNNER_ENVIRONMENT -ne 'github-hosted') {
    throw 'Run the install smoke test on a fresh GitHub-hosted Windows runner.'
}

# Match Explorer's environment so nested Windows PowerShell processes load
# their own system modules rather than the invoking PowerShell 7 modules.
Remove-Item Env:PSModulePath -ErrorAction SilentlyContinue

$serviceName = 'sing-box-baidu-daemon'
$layoutKey = 'HKLM:\SOFTWARE\iurni\sing-box-baidu'
$installDirectory = Join-Path $env:ProgramFiles 'sing-box Baidu'
$applicationData = Join-Path $env:ProgramData 'sing-box-baidu'
$daemonData = Join-Path $env:ProgramData 'sing-box-baidu-daemon'
$transition = Join-Path $env:ProgramData 'sing-box-baidu-installer\data-transition.json'
$markerName = 'baidu-install-smoke.txt'
$marker = 'retained through update and uninstall'

foreach ($path in @($installDirectory, $applicationData, $daemonData, $layoutKey, $transition)) {
    if (Test-Path -LiteralPath $path) { throw "Expected a fresh runner, found $path" }
}
if (Get-Service -Name $serviceName -ErrorAction SilentlyContinue) {
    throw 'Expected a fresh runner, found the Baidu daemon service.'
}

function Invoke-Installer([string]$Path, [string]$Arguments) {
    $process = Start-Process -FilePath $Path -ArgumentList $Arguments -WindowStyle Hidden -PassThru -Wait
    if ($process.ExitCode -ne 0) {
        foreach ($directory in @($installDirectory, $applicationData, $daemonData)) {
            Write-Host "$directory exists: $(Test-Path -LiteralPath $directory)"
        }
        $service = Get-Service -Name $serviceName -ErrorAction SilentlyContinue
        if ($service) { Write-Host "Baidu daemon service: $($service.Status)" }
        $events = Get-WinEvent -FilterHashtable @{
            LogName = 'Application'; ProviderName = $serviceName; StartTime = (Get-Date).AddMinutes(-10)
        } -MaxEvents 5 -ErrorAction SilentlyContinue
        $events | ForEach-Object { Write-Host $_.Message }
        throw "Installer returned $($process.ExitCode) for $Arguments"
    }
}

function Assert-Installed {
    $service = Get-Service -Name $serviceName
    if ($service.Status -ne 'Running') { throw 'The Baidu daemon service is not running.' }
    $layout = Get-ItemProperty -LiteralPath $layoutKey
    if ($layout.ApplicationDataDirectory -ne $applicationData -or $layout.DaemonDataDirectory -ne $daemonData) {
        throw 'The installer recorded unexpected data directories.'
    }
    if (Test-Path -LiteralPath $transition) { throw 'The installer left an unfinished migration.' }
}

function Assert-RetainedData {
    foreach ($directory in @($applicationData, $daemonData)) {
        if ((Get-Content -LiteralPath (Join-Path $directory $markerName) -Raw) -ne $marker) {
            throw "Installation did not retain test data in $directory"
        }
    }
}

$installer = (Get-Item -LiteralPath $InstallerPath).FullName
$preflight = Join-Path $PSScriptRoot '../clients/desktop/build/installer-preflight.ps1'
& "$env:SystemRoot/System32/WindowsPowerShell/v1.0/powershell.exe" -NoProfile -NonInteractive -ExecutionPolicy Bypass `
    -File $preflight -InstallationDirectory $installDirectory -ApplicationDataDirectory $applicationData -DaemonWorkingDirectory $daemonData
if ($LASTEXITCODE -ne 0) { throw "Fresh runner failed installer path preflight (code $LASTEXITCODE)." }
Invoke-Installer $installer '/S'
Assert-Installed
foreach ($directory in @($applicationData, $daemonData)) {
    [IO.File]::WriteAllText((Join-Path $directory $markerName), $marker)
}

Invoke-Installer $installer '/S --updated'
Assert-Installed
Assert-RetainedData

$uninstaller = @(Get-ChildItem -LiteralPath $installDirectory -File -Filter 'Uninstall*.exe')
if ($uninstaller.Count -ne 1) { throw 'Expected one installed Windows uninstaller.' }
# Copy it out so normal uninstall can remove the installed copy immediately.
$uninstallPath = Join-Path $env:RUNNER_TEMP 'baidu-install-smoke-uninstall.exe'
Copy-Item -LiteralPath $uninstaller[0].FullName -Destination $uninstallPath -Force
try {
    Invoke-Installer $uninstallPath "/S /allusers _?=$installDirectory"
} finally {
    Remove-Item -LiteralPath $uninstallPath -Force -ErrorAction SilentlyContinue
}
if (Get-Service -Name $serviceName -ErrorAction SilentlyContinue) {
    throw 'Uninstall left the Baidu daemon service registered.'
}
if (Test-Path -LiteralPath (Join-Path $installDirectory 'sing-box Baidu.exe')) {
    throw 'Uninstall left the main application executable.'
}
Assert-RetainedData
Write-Host 'Signed installer passed installation, in-place update, and uninstall with retained data.'
