# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

Describe 'Linux host lifecycle Bash checks' -Tag 'unit', 'ci' {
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
            throw 'Git for Windows Bash is required to run the Linux host lifecycle checks.'
        }
    }

    It 'passes the start readiness checks' {
        $output = & $bashPath "$PSScriptRoot\linux-start-readiness.sh" 2>&1 | Out-String
        $exitCode = $LASTEXITCODE

        $exitCode | Should -Be 0 -Because $output
        $output | Should -Match 'Linux start readiness tests passed\.'
    }

    It 'passes the Windows worker stop checks' {
        $output = & $bashPath "$PSScriptRoot\linux-worker-stop.sh" 2>&1 | Out-String
        $exitCode = $LASTEXITCODE

        $exitCode | Should -Be 0 -Because $output
        $output | Should -Match 'Windows worker stop tests passed\.'
    }
}
