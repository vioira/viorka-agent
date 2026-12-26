# Run in an elevated 64-bit PowerShell. The token is only accepted via stdin
# or a hidden prompt. Never place credentials in process arguments.
param(
    [ValidateSet('install','uninstall')][string]$Action = 'install',
    [string]$Url, [string]$Version, [string]$CaFile, [string]$ReenrollNode,
    [string]$GitHubProxy, [switch]$Registration, [switch]$TokenStdin
)
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest
$principal = [Security.Principal.WindowsPrincipal]::new([Security.Principal.WindowsIdentity]::GetCurrent())
if (!$principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator) -or ![Environment]::Is64BitProcess) {
    throw 'Use an elevated 64-bit PowerShell session.'
}
if ($Url -and $Url -cnotmatch '\Ahttps://(?:[a-zA-Z0-9.-]+|\[[0-9a-fA-F:]+\])(?::[0-9]{1,5})?\z') { throw 'Invalid Panel HTTPS origin.' }
if ($GitHubProxy -and $GitHubProxy -cnotmatch '\Ahttps://(?:[a-zA-Z0-9.-]+|\[[0-9a-fA-F:]+\])(?::[0-9]{1,5})?(?:/[a-zA-Z0-9._~/-]*)?\z') { throw 'Invalid HTTPS proxy.' }
if ($ReenrollNode -and ($Registration -or $ReenrollNode -cnotmatch '\A[a-zA-Z0-9_-]{1,128}\z')) { throw 'Invalid re-enrollment.' }
$prefix = if ($GitHubProxy) { $GitHubProxy.TrimEnd('/') + '/' } else { '' }
$programs = [Environment]::GetFolderPath('ProgramFiles')
$root = Join-Path $programs 'ViorkaAgent'
$stage = Join-Path $programs ('ViorkaInstall-' + [Guid]::NewGuid().ToString('N'))
$null = New-Item -ItemType Directory -Path $stage
$exe = Join-Path $stage 'viorka-agent.exe'
$token = ''
$oldTLS = [Net.ServicePointManager]::SecurityProtocol
try {
    if ($Action -eq 'uninstall') {
        if ($PSBoundParameters.Count -ne 1) { throw 'Uninstall accepts no installation options.' }
        $installed = Join-Path $root 'viorka-agent.exe'
        foreach ($path in @($root,$installed)) {
            $item = Get-Item -LiteralPath $path -Force
            if ($item.Attributes -band [IO.FileAttributes]::ReparsePoint) { throw 'Refusing reparse point.' }
            if ($item.LinkType -eq 'HardLink') { throw 'Refusing hard-linked program.' }
            $acl = Get-Acl -LiteralPath $path
            $trusted = @('S-1-5-18','S-1-5-32-544',$principal.Identity.User.Value)
            if ($acl.GetOwner([Security.Principal.SecurityIdentifier]).Value -notin $trusted) { throw 'Unexpected owner.' }
            foreach ($rule in $acl.GetAccessRules($true,$true,[Security.Principal.SecurityIdentifier])) {
                if ($rule.IdentityReference.Value -notin $trusted) { throw 'Unsafe installation ACL.' }
            }
        }
        Copy-Item -LiteralPath $installed -Destination $exe
        & $exe probe-install --uninstall
        if ($LASTEXITCODE -ne 0) { throw 'Probe uninstall failed.' }
        return
    }
    $machine = (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment').PROCESSOR_ARCHITECTURE
    $arch = switch ($machine) { 'AMD64' { 'amd64' } 'ARM64' { 'arm64' } default { throw 'Unsupported CPU.' } }
    [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
    $curl = Join-Path ([Environment]::SystemDirectory) 'curl.exe'
    function Get-ProbeAsset([string]$Source,[string]$Destination,[int]$Limit) {
        & $curl -q -fsSL --globoff --proto '=https' --proto-redir '=https' --tlsv1.2 --connect-timeout 15 --max-time 180 --max-filesize $Limit -o $Destination ($prefix + $Source)
        if ($LASTEXITCODE -ne 0 -or (Get-Item -LiteralPath $Destination).Length -gt $Limit) { throw 'Release download failed.' }
    }
    if (!$Version) {
        $metadata = Join-Path $stage 'release.json'
        Get-ProbeAsset 'https://api.github.com/repos/vioira/viorka-agent/releases/latest' $metadata 1048576
        $release = Get-Content -LiteralPath $metadata -Raw | ConvertFrom-Json
        if ($release.draft -or $release.prerelease) { throw 'Latest release must be stable.' }
        $Version = $release.tag_name
    }
    if ($Version -cnotmatch '\Av(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[a-zA-Z0-9-]+(\.[a-zA-Z0-9-]+)*)?(\+[a-zA-Z0-9-]+(\.[a-zA-Z0-9-]+)*)?\z') { throw 'Invalid release tag.' }
    $asset = "https://github.com/vioira/viorka-agent/releases/download/$Version/viorka-agent-windows-$arch.exe"
    Get-ProbeAsset $asset $exe 134217728
    Get-ProbeAsset "$asset.sha256" "$exe.sha256" 128
    $digest = (Get-Content -LiteralPath "$exe.sha256" -Raw).Trim()
    if ($digest -notmatch '\A[0-9a-f]{64}\z' -or (Get-FileHash -LiteralPath $exe -Algorithm SHA256).Hash -ne $digest) { throw 'SHA-256 mismatch.' }
    function Get-ProbeCheck([string]$Command) {
        $info = [Diagnostics.ProcessStartInfo]::new($exe, $Command)
        $info.UseShellExecute = $false
        $info.RedirectStandardOutput = $true
        $check = [Diagnostics.Process]::Start($info)
        try {
            if (!$check.WaitForExit(10000)) { $check.Kill(); throw "Probe check timed out ($Command)." }
            if ($check.ExitCode -ne 0) { throw "Probe check failed ($Command)." }
            return $check.StandardOutput.ReadToEnd().TrimEnd()
        } finally {
            $check.Dispose()
        }
    }
    $actual = Get-ProbeCheck 'version'
    if ($actual -cne "viorka-agent $($Version.Substring(1)) (windows/$arch)") { throw 'Version or platform mismatch.' }
    $arguments = @('probe-install')
    if ($Url) { $arguments += "--url=$Url" }
    if ($CaFile) { $arguments += "--ca-file=$CaFile" }
    if ($ReenrollNode) { $arguments += "--reenroll-node=$ReenrollNode" }
    if ($Registration) { $arguments += '--registration' }
    if ($TokenStdin) {
        $token = ($input -join '').Trim()
        if (!$token -and [Console]::IsInputRedirected) { $token = [Console]::ReadLine() }
        if (!$token) { throw 'Missing token on stdin.' }
    } elseif ($Url) {
        $registrationStatus = 'needs-registration'
        if (!$ReenrollNode -and !$Registration) {
            $registrationStatus = Get-ProbeCheck 'probe-install --registration-status'
            if ($registrationStatus -cnotin @('registered', 'needs-registration')) {
                throw 'Cannot verify local registration. Check the identity file and its permissions.'
            }
        }
        if ($registrationStatus -ceq 'needs-registration') {
            $secret = Read-Host 'Registration token' -AsSecureString
            $token = [Net.NetworkCredential]::new('', $secret).Password
            if (!$token) { throw 'Missing registration token.' }
        }
    }
    if ($token) {
        if ($token -cnotmatch '\A[a-f0-9]{64}(?:\.(?:[a-f0-9]{2}){1,192})?\z') { throw 'Invalid token.' }
        # Windows PowerShell 5.1 can write a BOM from Console.InputEncoding
        # before the pipeline writes the token using $OutputEncoding.
        $oldInputEncoding = [Console]::InputEncoding
        $oldOutputEncoding = $OutputEncoding
        $noBom = [Text.UTF8Encoding]::new($false)
        $hasPreamble = $oldInputEncoding.GetPreamble().Length -gt 0
        if ($hasPreamble) { [Console]::InputEncoding = $noBom }
        try {
            $OutputEncoding = $noBom
            $token | & $exe @arguments --token-stdin
        } finally {
            $OutputEncoding = $oldOutputEncoding
            if ($hasPreamble) { [Console]::InputEncoding = $oldInputEncoding }
        }
    } else {
        & $exe @arguments
    }
    if ($LASTEXITCODE -ne 0) { throw "Probe setup failed (exit code $LASTEXITCODE). Check the Application event log." }
    Get-Service -Name ViorkaAgent
} finally {
    $token = ''
    [Net.ServicePointManager]::SecurityProtocol = $oldTLS
    Remove-Item -LiteralPath $stage -Recurse -Force
}
