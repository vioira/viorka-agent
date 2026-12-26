# Offline Windows bootstrap fixture. Replace the release transport, destination
# and service query in a private test copy. Never run the actual Agent or SCM.
$ErrorActionPreference = 'Stop'
$originalInputEncoding = [Console]::InputEncoding
$originalOutputEncoding = $OutputEncoding
$dir = Join-Path ([IO.Path]::GetTempPath()) ('viorka-test-' + [guid]::NewGuid().ToString('N'))
$null = New-Item -ItemType Directory -Path $dir
try {
    $source = Join-Path $dir 'fixture.go'
    $fixture = Join-Path $dir 'fixture.exe'
    $marker = Join-Path $dir 'called'
    @'
package main

import (
    "fmt"
    "io"
    "os"
    "runtime"
    "strings"
)

func main() {
    if len(os.Args) == 2 && os.Args[1] == "version" {
        fmt.Printf("viorka-agent 1.2.3 (windows/%s)\n", runtime.GOARCH)
        return
    }
    args := strings.Join(os.Args[1:]," ")
    status := os.Getenv("VIORKA_FIXTURE_STATUS")
    if args == "probe-install --registration-status" {
        fmt.Println(status)
        return
    }
    expected := "probe-install --url=https://panel.test"
    if status == "" { expected += " --registration" }
    if status != "registered" {
        expected += " --token-stdin"
        b, err := io.ReadAll(io.LimitReader(os.Stdin, 512))
        want := strings.Repeat("a", 64)
        if os.Getenv("VIORKA_FIXTURE_HEADER") == "1" { want += "." + strings.Repeat("41", 192) }
        if err != nil || strings.TrimSpace(string(b)) != want {
            fmt.Fprintln(os.Stderr, "Fixture received invalid registration token on stdin")
            os.Exit(3)
        }
    }
    if args != expected {
        fmt.Fprintln(os.Stderr, "Fixture received unexpected probe-install arguments")
        os.Exit(3)
    }
    if os.WriteFile(os.Getenv("VIORKA_FIXTURE_MARKER"), []byte("called"), 0600) != nil {
        fmt.Fprintln(os.Stderr, "Fixture could not write invocation marker")
        os.Exit(4)
    }
}
'@ | Set-Content -LiteralPath $source -Encoding Ascii
    $env:VIORKA_FIXTURE_MARKER = $marker
    go build -o $fixture $source
    if ($LASTEXITCODE) { throw 'Fixture build failed' }
    $script = [IO.File]::ReadAllText((Join-Path $PSScriptRoot '..\install.ps1'))
    [void][scriptblock]::Create($script)
    $script = $script.Replace("[Environment]::GetFolderPath('ProgramFiles')", '$dir')
    $script = $script.Replace('Get-Service -Name ViorkaAgent', 'Test-Path -LiteralPath $marker')
    $script = $script.Replace("Read-Host 'Registration token' -AsSecureString", "ConvertTo-SecureString ('a' * 64) -AsPlainText -Force")
    # PowerShell Core on a development Mac can run the same offline checks.
    # Substitute only the Windows-specific privilege, registry and DLL paths.
    if ([Environment]::OSVersion.Platform -ne [PlatformID]::Win32NT) {
        $before = $script.IndexOf('$principal = ')
        $after = $script.IndexOf('if ($Url -and')
        if ($before -lt 0 -or $after -lt $before) { throw 'Unexpected privilege check' }
        $script = $script.Substring(0,$before) + $script.Substring($after)
        $hostMachine = (go env GOARCH).ToUpperInvariant()
        $script = $script -replace '(?m)^    \$machine = .*$', '    $machine = $hostMachine'
        $script = $script -replace '(?m)^    \$curl = .*$', ''
    }
    $start = $script.IndexOf('    function Get-ProbeAsset(')
    $end = $script.IndexOf('    if (!$Version)')
    if ($start -lt 0 -or $end -le $start -or $script.Contains('GetFolderPath(')) { throw 'Unexpected installer structure' }
    $fakeDownload = @'
    function Get-ProbeAsset([string]$Source,[string]$Destination,[int]$Limit) {
        if (!$Source.EndsWith("viorka-agent-windows-$arch.exe") -and !$Source.EndsWith("viorka-agent-windows-$arch.exe.sha256")) { throw 'Wrong asset URL' }
        if ($Source.EndsWith('.sha256')) {
            $hash = if ($badHash) { '0' * 64 } else { (Get-FileHash -LiteralPath $fixture -Algorithm SHA256).Hash }
            Set-Content -LiteralPath $Destination -Value $hash -Encoding ASCII
        } else {
            Copy-Item -LiteralPath $fixture -Destination $Destination
        }
    }
'@
    $run = [scriptblock]::Create($script.Substring(0,$start) + $fakeDownload + "`n" + $script.Substring($end))
    foreach ($scenario in @('hash','version','good','header','bom')) {
        $badHash = $scenario -eq 'hash'
        $tag = if ($scenario -eq 'version') { 'v1.2.4' } else { 'v1.2.3' }
        $stdinToken = 'a' * 64
        $env:VIORKA_FIXTURE_HEADER = '0'
        if ($scenario -eq 'header') {
            Remove-Item -LiteralPath $marker
            $env:VIORKA_FIXTURE_HEADER = '1'
            $stdinToken += '.' + ('41' * 192)
        }
        if ($scenario -eq 'bom') {
            Remove-Item -LiteralPath $marker
            # Exercise both .NET Framework's stdin writer and PowerShell's pipeline encoding.
            $OutputEncoding = [Text.UTF8Encoding]::new($true)
            [Console]::InputEncoding = $OutputEncoding
        }
        try {
            $stdinToken | & $run -Url 'https://panel.test' -Version $tag -Registration -TokenStdin
            if ($scenario -in @('hash','version')) { throw 'Bad candidate accepted' }
        } catch {
            if (($scenario -eq 'hash' -and $_.Exception.Message -eq 'SHA-256 mismatch.') -or
                ($scenario -eq 'version' -and $_.Exception.Message -eq 'Version or platform mismatch.')) {
                if (Test-Path -LiteralPath $marker) { throw 'Invalid candidate executed' }
                continue
            }
            throw
        }
        if (!(Test-Path -LiteralPath $marker)) { throw 'Missing install invocation' }
    }
    if (![Console]::InputEncoding.GetPreamble().Length -or !$OutputEncoding.GetPreamble().Length) {
        throw 'Installer did not restore the caller encoding'
    }
    foreach ($status in @('registered','needs-registration','invalid')) {
        Remove-Item -LiteralPath $marker
        $env:VIORKA_FIXTURE_STATUS = $status
        try {
            & $run -Url 'https://panel.test' -Version 'v1.2.3'
            if ($status -eq 'invalid') { throw 'Invalid registration status accepted' }
        } catch {
            if ($status -eq 'invalid' -and $_.Exception.Message -like 'Cannot verify local registration.*' -and
                !(Test-Path -LiteralPath $marker)) { continue }
            throw
        }
        if (!(Test-Path -LiteralPath $marker)) { throw 'Missing install invocation' }
    }
} finally {
    [Console]::InputEncoding = $originalInputEncoding
    $OutputEncoding = $originalOutputEncoding
    Remove-Item Env:VIORKA_FIXTURE_HEADER -ErrorAction SilentlyContinue
    Remove-Item Env:VIORKA_FIXTURE_STATUS -ErrorAction SilentlyContinue
    Remove-Item Env:VIORKA_FIXTURE_MARKER -ErrorAction SilentlyContinue
    Remove-Item -LiteralPath $dir -Recurse -Force
}
