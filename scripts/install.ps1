# Kild CLI installer for Windows.
#
#   irm https://cdn.lu2000luk.com/kild/install.ps1 | iex
#
# Installs the client-only kild.exe for this user in
# %LOCALAPPDATA%\Programs\kild, adds that folder to the user PATH (no
# administrator), and verifies the download against the release's SHA256SUMS.
# A rerun upgrades in place; the same version is left alone unless forced.
#
# Options. `irm | iex` cannot pass arguments, so every option has an
# environment twin; the scriptblock form takes parameters:
#   $env:KILD_VERSION = '0.4.2'        a version, or latest (default)
#   $env:KILD_CHANNEL = 'beta'         stable (default), beta or nightly, for latest
#   $env:KILD_BASE_URL = 'https://...' release mirror (default: the CDN below)
#   $env:KILD_INSTALL_DIR = 'D:\bin'   where kild.exe goes
#   $env:KILD_NO_PATH = '1'            do not touch the user PATH
#   $env:KILD_FORCE = '1'              reinstall the same version
#   $env:KILD_UNINSTALL = '1'          remove kild.exe and its PATH entry
#   $env:KILD_INSTALL_MIN_DISK_MB      free space required (default 100)
#   & ([scriptblock]::Create((irm https://cdn.lu2000luk.com/kild/install.ps1))) -Version 0.4.2 -Force
#
# Release layout (GoReleaser, .goreleaser.yaml):
#   <base>/<channel>.txt                                   the channel's version
#   <base>/v<version>/kild-cli_<version>_windows_<arch>.zip  kild.exe at its root
#   <base>/v<version>/SHA256SUMS                           "<sha256>  <file>" lines
#   <base>/v<version>/SHA256SUMS.sigstore.json             cosign bundle (checked when cosign is on PATH)
#
# Design sources (owner rule: research first): the Scoop installer
# (github.com/ScoopInstaller/Install: user PATH through the registry as
# REG_EXPAND_SZ, never [Environment]::SetEnvironmentVariable, which flattens
# %VARS%; a WM_SETTINGCHANGE broadcast so new terminals see it; TLS 1.2 on
# Windows PowerShell 5.1), cargo-dist's PowerShell installer
# (axodotdev.github.io/cargo-dist/book/installers/powershell.html: env twins
# because iex takes no arguments, never `exit` because it closes the user's
# window, ARM64 detection), rustup-init (rename the running .exe aside, since
# Windows can rename but not overwrite it), and the PowerShell team's note that
# Invoke-WebRequest's progress bar makes 5.1 downloads many times slower.
# Everything runs inside Install-Kild, called on the last line, so a truncated
# download runs nothing.

function Install-Kild {
    [CmdletBinding()]
    param(
        [string]$Version = $(if ($env:KILD_VERSION) { $env:KILD_VERSION } else { 'latest' }),
        [string]$Channel = $(if ($env:KILD_CHANNEL) { $env:KILD_CHANNEL } else { 'stable' }),
        [string]$BaseUrl = $env:KILD_BASE_URL,
        [string]$InstallDir = $(if ($env:KILD_INSTALL_DIR) { $env:KILD_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA 'Programs\kild' }),
        [switch]$NoPath = ($env:KILD_NO_PATH -match '^(1|true|yes|on)$'),
        [switch]$Force = ($env:KILD_FORCE -match '^(1|true|yes|on)$'),
        [switch]$Uninstall = ($env:KILD_UNINSTALL -match '^(1|true|yes|on)$')
    )

    $ErrorActionPreference = 'Stop'
    $script:uni = ($PSVersionTable.PSVersion.Major -ge 7) -or ([Console]::OutputEncoding.CodePage -eq 65001)
    # scripts/publish-r2.sh rewrites these two lines in the published copy.
    $DefaultBase = 'https://cdn.lu2000luk.com/kild' # kild-release: base
    $ScriptUrl = 'https://cdn.lu2000luk.com/kild/install.ps1' # kild-release: script
    if (-not $BaseUrl) { $BaseUrl = $DefaultBase }
    $Again = "irm $ScriptUrl | iex"
    $BaseUrl = $BaseUrl.TrimEnd('/')
    $Version = $Version -replace '^v', ''
    $exe = Join-Path $InstallDir 'kild.exe'

    function Row([string]$label, [string]$glyph, [ConsoleColor]$color, [string]$text) {
        Write-Host ('{0,6} ' -f $label) -NoNewline -ForegroundColor DarkGray
        Write-Host "$glyph " -NoNewline -ForegroundColor $color
        Write-Host $text
    }
    function Ok([string]$l, [string]$t) { Row $l $(if ($script:uni) { [char]0x2714 } else { '+' }) Green $t }
    function Warn([string]$l, [string]$t) { Row $l $(if ($script:uni) { [char]0x25B2 } else { '!' }) Yellow $t }
    function Info([string]$l, [string]$t) { Row $l $(if ($script:uni) { [char]0x25CF } else { '-' }) DarkGray $t }
    # Fail prints what / why / fix and stops the run (as a KildInstallError the
    # top level turns into $LASTEXITCODE 1, never `exit`).
    function Fail([string]$label, [string]$what, [string]$why, [string]$fix, [string[]]$cmds) {
        Row $label $(if ($script:uni) { [char]0x2716 } else { 'x' }) Red $what
        Write-Host '         why  ' -NoNewline -ForegroundColor DarkGray; Write-Host $why
        Write-Host '         fix  ' -NoNewline -ForegroundColor DarkGray; Write-Host $fix
        foreach ($c in $cmds) { Write-Host "              $c" -ForegroundColor Cyan }
        throw [System.OperationCanceledException]::new('KildInstallError')
    }

    # Download URL to a file; every failure explained. -Optional: fail quietly
    # (a plain exception) for files a release may lack.
    function Get-File([string]$url, [string]$out, [string]$label, [switch]$Optional) {
        $old = $ProgressPreference
        $ProgressPreference = 'SilentlyContinue' # 5.1's progress bar slows downloads tenfold
        try {
            Invoke-WebRequest -Uri $url -OutFile $out -UseBasicParsing -TimeoutSec 120
        } catch {
            if ($Optional) { throw }
            $e = $_.Exception
            $status = $null
            if ($e.Response) { try { $status = [int]$e.Response.StatusCode } catch { } }
            $hostName = ([uri]$url).Host
            $proxy = [System.Net.WebRequest]::DefaultWebProxy
            $via = ''
            if ($proxy -and -not $proxy.IsBypassed([uri]$url)) { $via = " (through the proxy $($proxy.GetProxy([uri]$url)))" }
            if ($status -eq 404) {
                Fail $label "Not found: $url" "The release server answered 404: the version '$Version' was never released for Windows $arch, or the base URL is wrong." `
                    'Pick a version from https://github.com/oxums/kild/releases and pass it:' @("`$env:KILD_VERSION = '<version>'; $Again")
            } elseif ($status) {
                Fail $label "The release server answered HTTP $status for $url" "It is down, rate limited, or a proxy or firewall refused the request$via." `
                    'Retry in a few minutes; behind a proxy, check its settings (Internet Options > Connections).' @($Again)
            }
            Fail $label "Cannot reach $hostName" "$($e.Message)$via. No internet, a DNS problem, a firewall, or a proxy that needs settings." `
                "Check the connection (Test-NetConnection $hostName -Port 443); behind a proxy, set it in Internet Options > Connections, then rerun:" @($Again)
        } finally {
            $ProgressPreference = $old
        }
    }

    # Set-KildPath adds the install folder to the user PATH (HKCU, REG_EXPAND_SZ
    # kept), tells running programs, and fixes this session's PATH too.
    function Set-KildPath {
        $dir = $InstallDir.TrimEnd('\')
        $others = @(Get-Command kild -All -ErrorAction SilentlyContinue | Where-Object { $_.Source -and ((Split-Path $_.Source -Parent).TrimEnd('\') -ne $dir) })
        if ($NoPath) {
            Info path "Left PATH alone (KILD_NO_PATH); run it as $exe"
            return
        }
        $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
        try {
            $cur = [string]$key.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
            $parts = @($cur -split ';' | Where-Object { $_ })
            if ($parts | Where-Object { [Environment]::ExpandEnvironmentVariables($_).TrimEnd('\') -ieq $dir }) {
                Ok path "$dir is on your PATH"
            } else {
                $key.SetValue('Path', (($parts + $dir) -join ';'), [Microsoft.Win32.RegistryValueKind]::ExpandString)
                # Broadcast WM_SETTINGCHANGE (a no-op user variable change does it), so new terminals see PATH.
                [Environment]::SetEnvironmentVariable('KILD_PATH_REFRESH', '1', 'User')
                [Environment]::SetEnvironmentVariable('KILD_PATH_REFRESH', $null, 'User')
                Ok path "Added $dir to your PATH (new terminals see it)"
            }
        } finally {
            $key.Close()
        }
        if (-not (($env:Path -split ';') | Where-Object { $_.TrimEnd('\') -ieq $dir })) { $env:Path = "$env:Path;$dir" }
        foreach ($o in $others) {
            Warn path "Another kild is on your PATH: $($o.Source)"
            Write-Host "         Typing kild may run that one. Remove it, or keep only $exe." -ForegroundColor DarkGray
        }
    }

    function Uninstall-KildCli {
        if (-not (Test-Path $exe)) {
            Info remove "Nothing to remove: no kild.exe in $InstallDir (installed elsewhere? set KILD_INSTALL_DIR)"
            return
        }
        try {
            foreach ($f in @($exe, "$exe.old", "$exe.new", (Join-Path $InstallDir 'kild.previous.exe'), (Join-Path $InstallDir '.kild-install.json'))) {
                if (Test-Path $f) { Remove-Item $f -Force }
            }
        } catch {
            Fail remove "Could not remove $exe" "$($_.Exception.Message) It may be running." 'Close every kild window, then rerun:' @("`$env:KILD_UNINSTALL = '1'; $Again")
        }
        if ((Test-Path $InstallDir) -and -not (Get-ChildItem $InstallDir -Force)) { Remove-Item $InstallDir -Force }
        Ok remove "Removed $exe"
        $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
        try {
            $dir = $InstallDir.TrimEnd('\')
            $cur = [string]$key.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
            $keep = @($cur -split ';' | Where-Object { $_ -and [Environment]::ExpandEnvironmentVariables($_).TrimEnd('\') -ine $dir })
            if ($keep.Count -ne @($cur -split ';' | Where-Object { $_ }).Count) {
                $key.SetValue('Path', ($keep -join ';'), [Microsoft.Win32.RegistryValueKind]::ExpandString)
                [Environment]::SetEnvironmentVariable('KILD_PATH_REFRESH', '1', 'User')
                [Environment]::SetEnvironmentVariable('KILD_PATH_REFRESH', $null, 'User')
                Ok remove "Removed $dir from your PATH"
            }
        } finally {
            $key.Close()
        }
        $cfg = Join-Path $env:APPDATA 'kild'
        if (Test-Path $cfg) { Info remove "Kept your linked instances and settings in $cfg (delete it to forget them)" }
        $cache = Join-Path $env:LOCALAPPDATA 'kild'
        if (Test-Path $cache) { Remove-Item $cache -Recurse -Force -ErrorAction SilentlyContinue; Ok remove "Removed downloads cached in $cache" }
    }

    try {
        # Windows PowerShell 5.1 still defaults to TLS 1.0/1.1, which the CDN refuses.
        try { [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12 } catch { }
        if ([System.Net.WebRequest]::DefaultWebProxy) { [System.Net.WebRequest]::DefaultWebProxy.Credentials = [System.Net.CredentialCache]::DefaultNetworkCredentials }

        Write-Host ''
        Write-Host '  kild' -NoNewline -ForegroundColor Magenta
        Write-Host $(if ($Uninstall) { ' CLI installer / uninstall' } else { ' CLI installer' }) -ForegroundColor DarkGray
        Write-Host ''

        if ($env:OS -ne 'Windows_NT') {
            Fail host 'This installer is for Windows' "This is $([System.Environment]::OSVersion.Platform)." 'On Linux and macOS use the shell installer:' @('curl -fsSL https://cdn.lu2000luk.com/kild/install.sh | sh -s -- --cli')
        }
        # The OS architecture, not this process's: 32-bit PowerShell on 64-bit
        # Windows says x86, x64 PowerShell on ARM64 (emulated) says AMD64.
        $osArch = $null
        try { $osArch = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString() } catch { }
        if (-not $osArch) { $osArch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE } }
        switch -Regex ($osArch) {
            '^(X64|AMD64)$' { $arch = 'amd64' }
            '^ARM64$' { $arch = 'arm64' }
            default {
                Fail host "32-bit Windows is not supported ($osArch)" 'Kild ships 64-bit builds only: amd64 and arm64.' `
                    'Use a 64-bit Windows, or manage your instances from another machine.' @()
            }
        }

        if ($Uninstall) {
            Uninstall-KildCli
            return
        }

        # Leftovers of an earlier run (interrupted, or the old exe that was still running).
        foreach ($left in @("$exe.new", "$exe.old")) { if (Test-Path $left) { Remove-Item $left -Force -ErrorAction SilentlyContinue } }

        $minMb = 100
        if ($env:KILD_INSTALL_MIN_DISK_MB) { $minMb = [int]$env:KILD_INSTALL_MIN_DISK_MB }
        foreach ($dir in @($InstallDir, $env:TEMP)) {
            $root = [System.IO.Path]::GetPathRoot([System.IO.Path]::GetFullPath($dir))
            try { $free = [math]::Floor((New-Object System.IO.DriveInfo $root).AvailableFreeSpace / 1MB) } catch { $free = $null }
            if ($null -ne $free -and $free -lt $minMb) {
                Fail disk "Only $free MB free on $root" "The download and kild.exe need about $minMb MB." `
                    'Free some space (Disk Cleanup), or install on another drive:' @("`$env:KILD_INSTALL_DIR = 'D:\Programs\kild'; $Again")
            }
        }

        $old = $null
        if (Test-Path $exe) { try { $old = ((& $exe version 2>$null) | Select-Object -First 1) -replace '^kild\s+(\S+?)(\+\S*)?(\s.*)?$', '$1' } catch { } }

        if ($Version -eq 'latest') {
            if ($Channel -notin @('stable', 'beta', 'nightly')) {
                Fail fetch "Unknown channel: $Channel" 'Channels are stable, beta and nightly.' 'Pick one:' @("`$env:KILD_CHANNEL = 'stable'; $Again")
            }
            $tmpTxt = Join-Path $env:TEMP "kild-$Channel-$PID.txt"
            Get-File "$BaseUrl/$Channel.txt" $tmpTxt fetch
            $Version = ((Get-Content $tmpTxt -TotalCount 1) -replace '\s', '') -replace '^v', ''
            Remove-Item $tmpTxt -ErrorAction SilentlyContinue
            if (-not $Version) { Fail fetch "No $Channel release of kild was found" "$BaseUrl/$Channel.txt is empty." 'Name a version:' @("`$env:KILD_VERSION = '<version>'; $Again") }
        }
        if ($old -eq $Version -and -not $Force) {
            Ok fetch "kild $Version is already installed in $InstallDir"
            Set-KildPath
            return
        }

        $archive = "kild-cli_${Version}_windows_$arch.zip"
        $stage = Join-Path $env:TEMP "kild-install-$PID"
        New-Item -ItemType Directory -Force -Path $stage | Out-Null
        try {
            Info fetch "Downloading $archive"
            Get-File "$BaseUrl/v$Version/$archive" (Join-Path $stage $archive) fetch
            Get-File "$BaseUrl/v$Version/SHA256SUMS" (Join-Path $stage 'SHA256SUMS') fetch
            $mb = '{0:N1}' -f ((Get-Item (Join-Path $stage $archive)).Length / 1MB)
            Ok fetch "$archive ($mb MB)"

            $want = $null
            foreach ($line in Get-Content (Join-Path $stage 'SHA256SUMS')) {
                $f = $line -split '\s+'
                if ($f.Count -ge 2 -and $f[1].TrimStart('*') -eq $archive) { $want = $f[0].ToLower() }
            }
            if (-not $want) {
                Fail verify "SHA256SUMS has no line for $archive" 'The checksum list belongs to another release, or this release has no Windows build.' 'Pick another version:' @("`$env:KILD_VERSION = '<version>'; $Again")
            }
            $got = (Get-FileHash -Algorithm SHA256 (Join-Path $stage $archive)).Hash.ToLower()
            if ($got -ne $want) {
                Fail verify "Checksum mismatch for $archive" "Expected sha256 $want, got $got. A truncated download, a proxy rewriting traffic, or tampering." `
                    'Rerun the installer; if it fails again, report it.' @($Again)
            }
            Ok verify "sha256 $($got.Substring(0, 16))... matches SHA256SUMS"

            $cosign = Get-Command cosign -ErrorAction SilentlyContinue
            $bundle = Join-Path $stage 'SHA256SUMS.sigstore.json'
            $signed = $true
            try { Get-File "$BaseUrl/v$Version/SHA256SUMS.sigstore.json" $bundle verify -Optional } catch { $signed = $false }
            if (-not $signed) {
                Warn verify 'Not signed: no SHA256SUMS.sigstore.json in the release (checksum verified)'
            } elseif (-not $cosign) {
                Warn verify 'Signature not checked: cosign is not installed (checksum verified)'
            } else {
                & $cosign.Source verify-blob --bundle $bundle --certificate-identity-regexp '^https://github.com/oxums/kild/\.github/workflows/release\.ya?ml@refs/tags/v.*$' `
                    --certificate-oidc-issuer https://token.actions.githubusercontent.com (Join-Path $stage 'SHA256SUMS') 2>&1 | Out-Null
                if ($LASTEXITCODE -ne 0) {
                    Fail verify 'The cosign signature of SHA256SUMS does not verify' "The checksums were not signed by Kild's release workflow, or they changed after signing." 'Do not install this file. Retry later; report it if it repeats.' @()
                }
                Ok verify 'Signature verified (cosign)'
            }

            $unz = Join-Path $stage 'x'
            try { Expand-Archive -Path (Join-Path $stage $archive) -DestinationPath $unz -Force } catch {
                Fail fetch "Could not unpack $archive" $_.Exception.Message 'Rerun the installer (the download may be damaged).' @($Again)
            }
            $new = Join-Path $unz 'kild.exe'
            if (-not (Test-Path $new)) { Fail fetch "$archive has no kild.exe inside" 'The archive is not the release layout.' 'Use an official release.' @() }
            $ver = $null
            try { $ver = ((& $new version 2>&1) | Select-Object -First 1) } catch { $ver = $_.Exception.Message }
            if ($ver -notmatch '^kild\s') {
                Fail binary 'The new kild.exe does not run' "kild version printed: $ver. Antivirus may have blocked it, or it was built for another CPU." `
                    'Allow it in Windows Security (Protection history), then rerun:' @($Again)
            }

            New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
            try {
                Copy-Item $new "$exe.new" -Force
                # A running kild.exe cannot be overwritten, but it can be renamed:
                # move it aside, put the new one in, delete the old one next run.
                if (Test-Path $exe) { Move-Item $exe "$exe.old" -Force }
                Move-Item "$exe.new" $exe -Force
                Remove-Item "$exe.old" -Force -ErrorAction SilentlyContinue
            } catch {
                if (-not (Test-Path $exe) -and (Test-Path "$exe.old")) { Move-Item "$exe.old" $exe -Force -ErrorAction SilentlyContinue }
                Fail files "Could not put kild.exe in $InstallDir" "$($_.Exception.Message) The disk is full, the folder is read-only, or antivirus holds the file." `
                    'Free space or pick another folder, then rerun:' @("`$env:KILD_INSTALL_DIR = 'D:\Programs\kild'; $Again")
            }
            $marker = @{ method = 'script' }
            if ($Channel -ne 'stable') { $marker.channel = $Channel }
            if ($BaseUrl -ne $DefaultBase) { $marker.baseUrl = $BaseUrl }
            [System.IO.File]::WriteAllText((Join-Path $InstallDir '.kild-install.json'), ($marker | ConvertTo-Json -Compress))
            if ($old -and $old -ne $Version) { Ok files "Updated kild $old -> $Version in $InstallDir" } else { Ok files "Installed kild $Version to $exe" }
        } finally {
            Remove-Item $stage -Recurse -Force -ErrorAction SilentlyContinue
        }

        Set-KildPath
        Write-Host ''
        Write-Host "  kild $Version is ready. Open a new terminal, then:" -ForegroundColor Green
        Write-Host '    kild link        ' -NoNewline -ForegroundColor Cyan; Write-Host 'connect an instance' -ForegroundColor DarkGray
        Write-Host '    kild doctor      ' -NoNewline -ForegroundColor Cyan; Write-Host 'check this computer' -ForegroundColor DarkGray
        Write-Host '    kild update      ' -NoNewline -ForegroundColor Cyan; Write-Host 'update later' -ForegroundColor DarkGray
        Write-Host ''
        $global:LASTEXITCODE = 0
    } catch [System.OperationCanceledException] {
        if ($_.Exception.Message -ne 'KildInstallError') { throw }
        $global:LASTEXITCODE = 1 # explained above; never `exit`, which would close the window
    }
}

Install-Kild @args
