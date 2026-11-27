# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

Describe 'Container runtime of native Linux nodes' -Tag 'unit', 'ci', 'container-runtime' {
    BeforeAll {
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
            throw 'Git for Windows Bash is required to run the container runtime checks of the Linux scripts.'
        }
    }

    It 'passes the runtime selection, stop, uninstall and worker checks' {
        $output = & $bashPath "$PSScriptRoot\linux-container-runtime.sh" | Out-String
        $exitCode = $LASTEXITCODE

        $exitCode | Should -Be 0 -Because $output
        $output | Should -Match '(?m)^Passed=[1-9][0-9]* Failed=0\b'
    }

    It 'passes the image, registry and addon image checks of both runtimes' {
        $output = & $bashPath "$PSScriptRoot\linux-image-scripts.sh" | Out-String
        $exitCode = $LASTEXITCODE

        $exitCode | Should -Be 0 -Because $output
        $output | Should -Match '(?m)^Passed=[1-9][0-9]* Failed=0\b'
    }
}
