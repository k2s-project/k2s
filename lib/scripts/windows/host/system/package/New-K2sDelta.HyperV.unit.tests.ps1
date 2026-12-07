# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

BeforeAll {
    function Write-Log {}
    . "$PSScriptRoot\New-K2sDelta.HyperV.ps1"
    Mock Write-Log {}
}

Describe 'Invoke-K2sGuestCmd' -Tag 'unit', 'ci', 'delta-package' {
    BeforeAll {
        # stands in for plink.exe: prints the probe lines right before it exits, the last one on stderr
        $binDir = Join-Path $TestDrive 'bin'
        New-Item -ItemType Directory -Path $binDir -Force | Out-Null
        $source = @'
public static class FakePlink {
    public static int Main(string[] args) {
        System.Console.Out.WriteLine("K2S_STACK containerd ok containerd v2.4.3");
        System.Console.Out.WriteLine("K2S_STACK runc ok runc version 1.5.3");
        System.Console.Out.WriteLine("K2S_STACK nerdctl ok nerdctl version 2.4.2");
        System.Console.Error.WriteLine("K2S_STACK buildkit ok buildkitd v0.35.1");
        return 0;
    }
}
'@
        Add-Type -TypeDefinition $source -OutputAssembly (Join-Path $binDir 'plink.exe') -OutputType ConsoleApplication
        Mock Get-K2sPackageBinPath { $binDir }
        Mock Get-K2sPlinkHostKey { $null }
    }

    It 'returns every output line of a command that exits right after writing it' {
        foreach ($run in 1..10) {
            $result = Invoke-K2sGuestCmd -GuestIp '172.19.1.200' -Command 'probe'

            $result.Success | Should -BeTrue
            ([regex]::Matches($result.Output, 'K2S_STACK')).Count | Should -Be 4 -Because "run $run must not lose output"
        }
    }
}
