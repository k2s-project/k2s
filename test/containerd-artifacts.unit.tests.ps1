# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

Describe 'containerd artifact scripts' -Tag 'unit', 'ci', 'container-runtime' {
    BeforeAll {
        $repositoryRoot = Split-Path $PSScriptRoot -Parent

        $bashPath = $null
        foreach ($gitCommand in @(Get-Command git.exe -CommandType Application -ErrorAction Stop)) {
            $gitDirectory = Split-Path $gitCommand.Source -Parent
            while ($gitDirectory -and -not $bashPath) {
                $candidate = Join-Path $gitDirectory 'bin\bash.exe'
                if (Test-Path -LiteralPath $candidate -PathType Leaf) {
                    $bashPath = $candidate
                }
                $gitDirectory = Split-Path $gitDirectory -Parent
            }
            if ($bashPath) { break }
        }
        if (-not $bashPath) {
            throw 'Git for Windows Bash is required to run the containerd artifact script checks.'
        }
    }

    It 'passes the isolated download and installation checks' {
        $output = & $bashPath "$PSScriptRoot\containerd-artifacts.sh" | Out-String
        $exitCode = $LASTEXITCODE

        $exitCode | Should -Be 0 -Because $output
        $output | Should -Match '(?m)^Passed=[1-9][0-9]* Failed=0\b'
    }

    It 'pins the containerd and nerdctl versions of the Windows node' {
        $downloadScript = Get-Content -LiteralPath (Join-Path $repositoryRoot 'cfg\nodeextension\debian13\scripts\download-containerd-artifacts.sh') -Raw
        $windowsModule = Get-Content -LiteralPath (Join-Path $repositoryRoot 'lib\modules\windows\node\k2s.node.module\windowsnode\downloader\artifacts\containerd\containerd.module.psm1') -Raw

        $windowsModule -match "\`$versionContainerd = '([^']+)'" | Should -BeTrue
        $windowsContainerdVersion = $Matches[1]
        $windowsModule -match 'nerdctl-([0-9.]+)-windows-amd64\.tar\.gz' | Should -BeTrue
        $windowsNerdctlVersion = $Matches[1]

        $downloadScript | Should -Match "(?m)^CONTAINERD_VERSION='$([regex]::Escape($windowsContainerdVersion))'\r?$"
        $downloadScript | Should -Match "(?m)^NERDCTL_VERSION='$([regex]::Escape($windowsNerdctlVersion))'\r?$"
    }
}
