# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

Describe 'GPU worker ownership Bash safety checks' -Tag 'unit', 'ci' {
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
            throw 'Git for Windows Bash is required to run the GPU worker ownership safety checks.'
        }
    }

    It 'passes the package-ownership checks' {
        $output = & $bashPath "$PSScriptRoot\gpu-package-ownership.sh" | Out-String
        $exitCode = $LASTEXITCODE

        $exitCode | Should -Be 0 -Because $output
        $output | Should -Match '(?m)^Passed=[1-9][0-9]* Failed=0\b'
    }

    It 'passes the host-network ownership checks' {
        $output = & $bashPath "$PSScriptRoot\linux-cluster-gpu-network-ownership.sh" | Out-String
        $exitCode = $LASTEXITCODE

        $exitCode | Should -Be 0 -Because $output
        $output | Should -Match 'GPU host-network ownership regression tests passed\.'
    }
}
