[CmdletBinding()]
param(
    [string] $LightAgent = (Join-Path $PSScriptRoot '../../../light-agent'),
    [string] $OutputDir = (Join-Path $PSScriptRoot '../../dist/windows'),
    [string] $StagingRoot = $env:TEMP,
    [string] $PostgresZip,
    [string] $ChineseMessages,
    [string] $Go = 'go.exe',
    [string] $InnoCompiler = (Join-Path $env:LOCALAPPDATA 'Programs/Inno Setup 6/ISCC.exe'),
    # Inno limits the installer ProductVersion resource to 50 characters.
    [ValidateLength(1, 50)]
    [ValidateScript({
        $version = [regex]::Match($_, '\A(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)(?:-(?<pre>[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?\z')
        if (-not $version.Success -or $version.Groups['pre'].Value -match '(^|\.)0[0-9]+(\.|$)') {
            throw 'AppVersion must be a semantic version without a leading v.'
        }
        $true
    })]
    [string] $AppVersion
)

$ErrorActionPreference = 'Stop'
if ([Environment]::OSVersion.Platform -ne [PlatformID]::Win32NT -or
    [Runtime.InteropServices.RuntimeInformation]::OSArchitecture -ne 'X64') {
    throw 'Run this build on Windows x64.'
}

$root = (Resolve-Path (Join-Path $PSScriptRoot '../..')).Path
$companion = (Resolve-Path -LiteralPath $LightAgent).Path
$backend = Join-Path $companion 'backend'
if (-not (Select-String -LiteralPath (Join-Path $backend 'tools/desktop.cc') -SimpleMatch 'LIGHT_AGENT_EVOLVER_BUNDLE' -Quiet)) {
    throw 'Build Light Agent from the feat/agent-evolver-integration branch with bundle support.'
}
$out = (New-Item -ItemType Directory -Path $OutputDir -Force).FullName
$stage = (New-Item -ItemType Directory -Path (Join-Path $StagingRoot ('light-agent-evolver-build-' + [guid]::NewGuid().ToString('N')))).FullName
$payload = (New-Item -ItemType Directory -Path (Join-Path $stage 'payload')).FullName

function Invoke-BuildTool([string] $Program, [string[]] $Arguments) {
    & $Program @Arguments
    if ($LASTEXITCODE -ne 0) { throw "$Program failed ($LASTEXITCODE)." }
}

function Get-PinnedInput([string] $Path, [string] $FileName, [string] $Url, [string] $Hash) {
    if (-not $Path) {
        $Path = Join-Path $stage $FileName
        Invoke-BuildTool 'curl.exe' @('--location', '--fail', '--retry', '2', '--silent', '--show-error', '--output', $Path, $Url)
    }
    $resolved = (Resolve-Path -LiteralPath $Path).Path
    if ((Get-FileHash -LiteralPath $resolved -Algorithm SHA256).Hash -ne $Hash) {
        throw "Checksum did not match the pinned build input $FileName."
    }
    return $resolved
}

if (-not (Test-Path -LiteralPath $InnoCompiler -PathType Leaf)) {
    $InnoCompiler = Join-Path ${env:ProgramFiles(x86)} 'Inno Setup 6/ISCC.exe'
}
if (-not (Test-Path -LiteralPath $InnoCompiler -PathType Leaf)) {
    throw 'Install Inno Setup 6.3+ or supply -InnoCompiler.'
}

$postgres = Get-PinnedInput $PostgresZip 'postgresql-17.12-windows-x64-binaries.zip' `
    'https://get.enterprisedb.com/postgresql/postgresql-17.12-3-windows-x64-binaries.zip' `
    '6AE2465747D38647B156AD2465B16A3E463E88E4B22BD8E154333144C7B04EF4'
$locale = Get-PinnedInput $ChineseMessages 'ChineseSimplified.isl' `
    'https://raw.githubusercontent.com/jrsoftware/issrc/6ef32198ef1f7b7b375cd4b6b90896c2a58eb4c2/Files/Languages/ChineseSimplified.isl' `
    'E0B0B350E2245F3C5E65586DFE43D574F6E7F06F2261149ABA284954B3FC9A8D'

Push-Location $root
try {
    Invoke-BuildTool $Go @('build', '-trimpath', '-o', (Join-Path $payload 'agent-evolver.exe'), '.')
    Invoke-BuildTool $Go @('build', '-trimpath', '-ldflags', '-H=windowsgui', '-o',
        (Join-Path $payload 'light-agent-evolver.exe'), './cmd/light-agent-evolver')
} finally { Pop-Location }

Push-Location $backend
try {
    & (Join-Path $backend 'build.ps1') cli
    if ($LASTEXITCODE -ne 0) { throw 'Light Agent CLI build failed.' }
    Copy-Item -LiteralPath (Join-Path $backend 'build/light-agent.exe') -Destination $payload
    $zig = Join-Path $backend 'tools/zig/zig.exe'
    if (-not (Test-Path -LiteralPath $zig -PathType Leaf)) { $zig = (Get-Command zig.exe).Source }
    Invoke-BuildTool $zig @('c++', '-std=c++17', '-O1', '-Wno-nullability-completeness',
        '-DLIGHT_AGENT_EVOLVER_BUNDLE', '-I', 'third_party/webview', '-o',
        (Join-Path $payload 'light-agent-desktop.exe'), 'tools/desktop.cc', '-Wl,--subsystem=windows',
        '-lole32', '-loleaut32', '-luuid', '-lshlwapi', '-luser32', '-lgdi32', '-lws2_32',
        '-lshell32', '-lversion', '-ladvapi32', '-lwindowscodecs')
    Invoke-BuildTool 'python' @('tools/gen_icon.py')
    Copy-Item -LiteralPath 'dist/light-agent.ico' -Destination (Join-Path $payload 'light-agent-logo.ico')
    foreach ($asset in @('light-agent-pet.png', 'light-agent-pet-thinking.png', 'dragon-girl-pet.png', 'dragon-girl.gif', 'dragon-girl-mounted.png')) {
        $assetPath = Join-Path 'assets' $asset
        if (Test-Path -LiteralPath $assetPath -PathType Leaf) { Copy-Item -LiteralPath $assetPath -Destination $payload }
    }
    Copy-Item -LiteralPath (Join-Path $companion 'LICENSE') -Destination (Join-Path $payload 'Light-Agent-LICENSE.txt')
    Copy-Item -LiteralPath (Join-Path $companion 'NOTICE') -Destination (Join-Path $payload 'Light-Agent-NOTICE.txt')
} finally { Pop-Location }

$unpack = @'
import shutil, sys, zipfile
from pathlib import Path, PurePosixPath

destination = Path(sys.argv[2]).resolve()
commands = {'postgres.exe', 'initdb.exe', 'pg_ctl.exe', 'pg_isready.exe', 'psql.exe'}
notices = {'server_license.txt', 'commandlinetools_3rd_party_licenses.txt'}
with zipfile.ZipFile(sys.argv[1]) as archive:
    for entry in archive.infolist():
        path = PurePosixPath(entry.filename)
        if entry.is_dir() or path.parts[0] != 'pgsql' or len(path.parts) < 2:
            continue
        directory, name = path.parts[1], path.name
        allowed = directory in {'lib', 'share'} or name in notices
        allowed |= directory == 'bin' and (name in commands or path.suffix.lower() == '.dll')
        if not allowed:
            continue
        target = destination.joinpath(*path.parts[1:]).resolve()
        if not target.is_relative_to(destination):
            raise ValueError('Archive member must stay in the PostgreSQL payload')
        target.parent.mkdir(parents=True, exist_ok=True)
        with archive.open(entry) as source, target.open('xb') as output:
            shutil.copyfileobj(source, output)
'@
$unpack | & python - $postgres (Join-Path $payload 'postgres')
if ($LASTEXITCODE -ne 0) { throw 'PostgreSQL payload extraction failed.' }

$installerArguments = @('/Qp', "/DPayloadDir=$payload", "/DInstallerOutputDir=$out", "/DChineseMessages=$locale")
if ($AppVersion) {
    $installerArguments += "/DAppVersion=$AppVersion"
}
Invoke-BuildTool $InnoCompiler ($installerArguments + (Join-Path $PSScriptRoot 'setup.iss'))
$installer = Join-Path $out 'Light-Agent-Evolver-Windows-x64-Setup.exe'
if (-not (Test-Path -LiteralPath $installer -PathType Leaf)) { throw 'No Windows installer was produced.' }
$hash = (Get-FileHash -LiteralPath $installer -Algorithm SHA256).Hash.ToLowerInvariant()
Set-Content -Encoding Ascii -LiteralPath "$installer.sha256" -Value "$hash  $([IO.Path]::GetFileName($installer))"
Write-Host "Installer: $installer"
Write-Host "SHA-256: $hash"
Write-Host "Build staging: $stage"
