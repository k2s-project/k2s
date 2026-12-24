# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

BeforeAll {
    $tokens = $null
    $errors = $null
    $ast = [System.Management.Automation.Language.Parser]::ParseFile(
        "$PSScriptRoot\network.module.psm1", [ref]$tokens, [ref]$errors)
    if ($errors.Count -gt 0) { throw ($errors | Out-String) }
    foreach ($name in @('Invoke-NetshNlm', 'Test-NetshNlmHiddenSupported', 'Set-K2sInterfaceHidden', 'Test-K2sInterfaceFirewallPosture', 'Set-K2sInterfaceHiddenOrPrivate',
            'Get-K2sHidableInterfaceAliases', 'Test-K2sInterfaceRegistryHidingAllowed', 'Get-K2sAdapterRegistryKey', 'Get-K2sAdapterHiddenFlag',
            'Set-K2sAdapterHiddenFlag', 'Clear-K2sAdapterHiddenFlag', 'Restart-K2sNetAdapter', 'Set-K2sInterfaceHiddenViaRegistry', 'Get-VfpRulesFilePath', 'Add-VfpRulesToWindowsNode')) {
        $function = $ast.Find({
            param($node)
            $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -eq $name
        }, $true)
        Invoke-Expression $function.Extent.Text
    }
    function Write-Log { param($Message, [switch]$Console) }
    function Get-NetAdapter { [CmdletBinding()] param($Name, [switch]$IncludeHidden) }
    function Get-NetConnectionProfile { [CmdletBinding()] param($InterfaceAlias) }
    function Set-InterfacePrivate { param($InterfaceAlias) }
    function Get-ControlPlaneNodeDefaultSwitchName { 'KubeSwitch' }
    function Get-L2BridgeSwitchName { 'cbr0' }
    function Get-L2BridgeAdapterOverride { '' }
    function Get-L2BridgeName { 'Loopbackk2s' }
    function Disable-NetAdapter { [CmdletBinding()] param($Name, [switch]$IncludeHidden, $Confirm) }
    function Enable-NetAdapter { [CmdletBinding()] param($Name, [switch]$IncludeHidden, $Confirm) }
}

Describe 'netsh nlm hidden support detection' -Tag 'unit', 'ci', 'network' {
    BeforeEach {
        $script:netshNlmHiddenSupported = $null
        Mock Write-Log {}
    }

    It 'is supported when netsh prints the hidden usage' {
        Mock Invoke-NetshNlm { [pscustomobject]@{ ExitCode = 1; Output = 'Usage: hidden [guid|alias] action [hide|unhide|unchanged]' } }
        Test-NetshNlmHiddenSupported | Should -BeTrue
    }

    It 'is not supported when netsh does not know the command' {
        Mock Invoke-NetshNlm { [pscustomobject]@{ ExitCode = 1; Output = 'The following command was not found: nlm set hidden.' } }
        Test-NetshNlmHiddenSupported | Should -BeFalse
    }

    It 'queries netsh only once' {
        Mock Invoke-NetshNlm { [pscustomobject]@{ ExitCode = 1; Output = 'unhide' } }
        Test-NetshNlmHiddenSupported | Out-Null
        Test-NetshNlmHiddenSupported | Out-Null
        Should -Invoke Invoke-NetshNlm -Times 1 -Exactly
    }
}

Describe 'Set-K2sInterfaceHidden' -Tag 'unit', 'ci', 'network' {
    BeforeEach {
        Mock Write-Log {}
        Mock Start-Sleep {}
        Mock Test-NetshNlmHiddenSupported { $true }
        Mock Get-NetAdapter { [pscustomobject]@{ Name = 'vEthernet (KubeSwitch)'; Virtual = $true } }
        Mock Invoke-NetshNlm { [pscustomobject]@{ ExitCode = 0; Output = '' } }
        Mock Set-K2sInterfaceHiddenViaRegistry { [pscustomobject]@{ Applied = $false; Restarted = $false; Error = 'registry unavailable' } }
    }

    It 'calls netsh nlm set hidden with alias, hide action and private category' {
        $result = Set-K2sInterfaceHidden -InterfaceAlias 'vEthernet (KubeSwitch)'
        $result.Applied | Should -BeTrue
        $result.Method | Should -Be 'netsh'
        Should -Invoke Invoke-NetshNlm -Times 1 -Exactly -ParameterFilter {
            ($Arguments -join '|') -eq 'set|hidden|alias|vEthernet (KubeSwitch)|action|hide|category|private'
        }
        Should -Invoke Set-K2sInterfaceHiddenViaRegistry -Times 0 -Exactly
    }

    It 'does not call netsh but uses the registry when hiding is not supported' {
        Mock Test-NetshNlmHiddenSupported { $false }
        Mock Set-K2sInterfaceHiddenViaRegistry { [pscustomobject]@{ Applied = $true; Restarted = $true; Error = $null } }
        $result = Set-K2sInterfaceHidden -InterfaceAlias 'vEthernet (KubeSwitch)'
        $result.Applied | Should -BeTrue
        $result.Method | Should -Be 'registry'
        Should -Invoke Invoke-NetshNlm -Times 0 -Exactly
        Should -Invoke Set-K2sInterfaceHiddenViaRegistry -Times 1 -Exactly -ParameterFilter { $InterfaceAlias -eq 'vEthernet (KubeSwitch)' }
    }

    It 'reports both errors when netsh is not supported and the registry method fails' {
        Mock Test-NetshNlmHiddenSupported { $false }
        $result = Set-K2sInterfaceHidden -InterfaceAlias 'vEthernet (KubeSwitch)'
        $result.Applied | Should -BeFalse
        $result.Method | Should -BeNullOrEmpty
        $result.Error | Should -Match 'not supported'
        $result.Error | Should -Match 'registry unavailable'
    }

    It 'does not call netsh or the registry when the interface does not exist' {
        Mock Get-NetAdapter {}
        (Set-K2sInterfaceHidden -InterfaceAlias 'vEthernet (KubeSwitch)').Applied | Should -BeFalse
        Should -Invoke Invoke-NetshNlm -Times 0 -Exactly
        Should -Invoke Set-K2sInterfaceHiddenViaRegistry -Times 0 -Exactly
    }

    It 'neither calls netsh nor the registry for an interface that is not K2s-owned' {
        Mock Get-NetAdapter { [pscustomobject]@{ Name = 'Ethernet'; Virtual = $false } }
        $result = Set-K2sInterfaceHidden -InterfaceAlias 'Ethernet'
        $result.Applied | Should -BeFalse
        $result.Error | Should -Match 'not a K2s-owned interface'
        Should -Invoke Invoke-NetshNlm -Times 0 -Exactly
        Should -Invoke Set-K2sInterfaceHiddenViaRegistry -Times 0 -Exactly
    }

    It 'neither calls netsh nor the registry for a K2s-named interface that is not virtual' {
        Mock Get-NetAdapter { [pscustomobject]@{ Name = 'vEthernet (KubeSwitch)'; Virtual = $false } }
        $result = Set-K2sInterfaceHidden -InterfaceAlias 'vEthernet (KubeSwitch)'
        $result.Applied | Should -BeFalse
        $result.Error | Should -Match 'not a virtual adapter'
        Should -Invoke Invoke-NetshNlm -Times 0 -Exactly
        Should -Invoke Set-K2sInterfaceHiddenViaRegistry -Times 0 -Exactly
    }

    It 'retries netsh, then falls back to the registry, and reports failure without throwing' {
        Mock Invoke-NetshNlm { [pscustomobject]@{ ExitCode = 1; Output = 'The parameter is incorrect.' } }
        $result = Set-K2sInterfaceHidden -InterfaceAlias 'vEthernet (KubeSwitch)' -MaxAttempts 3
        $result.Applied | Should -BeFalse
        $result.Error | Should -Match 'parameter is incorrect'
        $result.Error | Should -Match 'registry unavailable'
        Should -Invoke Invoke-NetshNlm -Times 3 -Exactly
        Should -Invoke Set-K2sInterfaceHiddenViaRegistry -Times 1 -Exactly
    }

    It 'uses the registry when netsh fails but the registry method works' {
        Mock Invoke-NetshNlm { [pscustomobject]@{ ExitCode = 1; Output = 'The parameter is incorrect.' } }
        Mock Set-K2sInterfaceHiddenViaRegistry { [pscustomobject]@{ Applied = $true; Restarted = $false; Error = $null } }
        $result = Set-K2sInterfaceHidden -InterfaceAlias 'vEthernet (KubeSwitch)'
        $result.Applied | Should -BeTrue
        $result.Method | Should -Be 'registry'
    }

    It 'succeeds when a retry works' {
        $script:calls = 0
        Mock Invoke-NetshNlm {
            $script:calls++
            [pscustomobject]@{ ExitCode = $(if ($script:calls -lt 2) { 1 } else { 0 }); Output = '' }
        }
        (Set-K2sInterfaceHidden -InterfaceAlias 'vEthernet (KubeSwitch)').Applied | Should -BeTrue
        Should -Invoke Invoke-NetshNlm -Times 2 -Exactly
    }
}

Describe 'Test-K2sInterfaceFirewallPosture' -Tag 'unit', 'ci', 'network' {
    BeforeEach {
        Mock Write-Log {}
        $script:adapter = [pscustomobject]@{ Name = 'vEthernet (KubeSwitch)'; Hidden = $false }
    }

    It 'reports an unknown interface as not acceptable' {
        Mock Get-NetAdapter {}
        $posture = Test-K2sInterfaceFirewallPosture -InterfaceAlias 'vEthernet (KubeSwitch)'
        $posture.IsAcceptable | Should -BeFalse
        $posture.CurrentCategory | Should -Be 'Unknown'
    }

    It 'accepts an interface that is only returned with -IncludeHidden' {
        Mock Get-NetAdapter { $script:adapter } -ParameterFilter { $IncludeHidden }
        Mock Get-NetAdapter {} -ParameterFilter { -not $IncludeHidden }
        $posture = Test-K2sInterfaceFirewallPosture -InterfaceAlias 'vEthernet (KubeSwitch)'
        $posture.IsHidden | Should -BeTrue
        $posture.IsAcceptable | Should -BeTrue
    }

    It 'accepts a hidden interface without a network profile' {
        $script:adapter.Hidden = $true
        Mock Get-NetAdapter { $script:adapter }
        Mock Get-NetConnectionProfile {}
        $posture = Test-K2sInterfaceFirewallPosture -InterfaceAlias 'vEthernet (KubeSwitch)'
        $posture.IsHidden | Should -BeTrue
        $posture.IsAcceptable | Should -BeTrue
        $posture.CurrentCategory | Should -Be 'Hidden'
    }

    It 'accepts a hidden interface that keeps a Private profile' {
        $script:adapter.Hidden = $true
        Mock Get-NetAdapter { $script:adapter }
        Mock Get-NetConnectionProfile { [pscustomobject]@{ NetworkCategory = 'Private' } }
        $posture = Test-K2sInterfaceFirewallPosture -InterfaceAlias 'vEthernet (KubeSwitch)'
        $posture.IsHidden | Should -BeTrue
        $posture.IsAcceptable | Should -BeTrue
    }

    It 'rejects a hidden interface that still has a Public profile' {
        $script:adapter.Hidden = $true
        Mock Get-NetAdapter { $script:adapter }
        Mock Get-NetConnectionProfile { [pscustomobject]@{ NetworkCategory = 'Public' } }
        $posture = Test-K2sInterfaceFirewallPosture -InterfaceAlias 'vEthernet (KubeSwitch)'
        $posture.IsHidden | Should -BeTrue
        $posture.IsAcceptable | Should -BeFalse
        $posture.CurrentCategory | Should -Be 'Public'
    }

    It 'accepts a visible interface with Private profile' {
        Mock Get-NetAdapter { $script:adapter }
        Mock Get-NetConnectionProfile { [pscustomobject]@{ NetworkCategory = 'Private' } }
        $posture = Test-K2sInterfaceFirewallPosture -InterfaceAlias 'vEthernet (KubeSwitch)'
        $posture.IsHidden | Should -BeFalse
        $posture.IsAcceptable | Should -BeTrue
    }

    It 'rejects a visible interface with Public profile' {
        Mock Get-NetAdapter { $script:adapter }
        Mock Get-NetConnectionProfile { [pscustomobject]@{ NetworkCategory = 'Public' } }
        $posture = Test-K2sInterfaceFirewallPosture -InterfaceAlias 'vEthernet (KubeSwitch)'
        $posture.IsAcceptable | Should -BeFalse
        $posture.CurrentCategory | Should -Be 'Public'
    }

    It 'rejects a hidden interface when the network profile query fails' {
        $script:adapter.Hidden = $true
        Mock Get-NetAdapter { $script:adapter }
        Mock Get-NetConnectionProfile { Write-Error 'access denied' -Category PermissionDenied }
        $posture = Test-K2sInterfaceFirewallPosture -InterfaceAlias 'vEthernet (KubeSwitch)'
        $posture.IsHidden | Should -BeTrue
        $posture.IsAcceptable | Should -BeFalse
        $posture.Error | Should -Match 'access denied'
    }

    It 'treats a not-found profile error as no profile' {
        $script:adapter.Hidden = $true
        Mock Get-NetAdapter { $script:adapter }
        Mock Get-NetConnectionProfile { Write-Error 'No profile found' -Category ObjectNotFound }
        $posture = Test-K2sInterfaceFirewallPosture -InterfaceAlias 'vEthernet (KubeSwitch)'
        $posture.IsAcceptable | Should -BeTrue
        $posture.CurrentCategory | Should -Be 'Hidden'
    }

    It 'rejects a visible interface without a profile' {
        Mock Get-NetAdapter { $script:adapter }
        Mock Get-NetConnectionProfile {}
        (Test-K2sInterfaceFirewallPosture -InterfaceAlias 'vEthernet (KubeSwitch)').CurrentCategory | Should -Be 'NoProfile'
    }
}

Describe 'Set-K2sInterfaceHiddenOrPrivate' -Tag 'unit', 'ci', 'network' {
    BeforeEach {
        Mock Write-Log {}
        Mock Set-InterfacePrivate {}
        Mock Test-K2sInterfaceFirewallPosture { @{ IsHidden = $false } }
        Mock Set-K2sInterfaceHidden { [pscustomobject]@{ Applied = $true; Error = $null } }
    }

    It 'hides the interface and does not touch the profile when hiding works' {
        Set-K2sInterfaceHiddenOrPrivate -InterfaceAlias 'vEthernet (KubeSwitch)'
        Should -Invoke Set-K2sInterfaceHidden -Times 1 -Exactly
        Should -Invoke Set-InterfacePrivate -Times 0 -Exactly
    }

    It 'does nothing when the interface is already hidden and acceptable' {
        Mock Test-K2sInterfaceFirewallPosture { @{ IsHidden = $true; IsAcceptable = $true } }
        Set-K2sInterfaceHiddenOrPrivate -InterfaceAlias 'vEthernet (KubeSwitch)'
        Should -Invoke Set-K2sInterfaceHidden -Times 0 -Exactly
        Should -Invoke Set-InterfacePrivate -Times 0 -Exactly
    }

    It 'hides again when the interface is hidden but still has a Public profile' {
        Mock Test-K2sInterfaceFirewallPosture { @{ IsHidden = $true; IsAcceptable = $false } }
        Set-K2sInterfaceHiddenOrPrivate -InterfaceAlias 'vEthernet (KubeSwitch)'
        Should -Invoke Set-K2sInterfaceHidden -Times 1 -Exactly
        Should -Invoke Set-InterfacePrivate -Times 0 -Exactly
    }

    It 'tries to hide (netsh, then registry) even when netsh nlm hidden is not supported' {
        Mock Test-NetshNlmHiddenSupported { $false }
        Set-K2sInterfaceHiddenOrPrivate -InterfaceAlias 'vEthernet (KubeSwitch)'
        Should -Invoke Set-K2sInterfaceHidden -Times 1 -Exactly
        Should -Invoke Set-InterfacePrivate -Times 0 -Exactly
    }

    It 'does not throw when the Private fallback fails' {
        Mock Set-K2sInterfaceHidden { [pscustomobject]@{ Applied = $false; Error = 'boom' } }
        Mock Set-InterfacePrivate { throw 'could not set to private in time' }
        { Set-K2sInterfaceHiddenOrPrivate -InterfaceAlias 'vEthernet (KubeSwitch)' } | Should -Not -Throw
    }

    It 'falls back to Private when no hiding method works' {
        Mock Set-K2sInterfaceHidden { [pscustomobject]@{ Applied = $false; Error = 'boom' } }
        Set-K2sInterfaceHiddenOrPrivate -InterfaceAlias 'vEthernet (KubeSwitch)'
        Should -Invoke Set-InterfacePrivate -Times 1 -Exactly -ParameterFilter { $InterfaceAlias -eq 'vEthernet (KubeSwitch)' }
    }
}

Describe 'adapter registry key lookup and hidden flag' -Tag 'unit', 'ci', 'network' {
    BeforeAll {
        $script:guid = '{315EA14C-65CC-4295-AF34-9FBAC472BC6C}'
        # a real registry key below HKCU stands in for the network adapter class key (no administrator rights needed)
        function New-FakeAdapterKey {
            param($ClassKey, $Index, $InstanceId, $Characteristics)
            $path = Join-Path $ClassKey $Index
            New-Item -Path $path -Force | Out-Null
            New-ItemProperty -LiteralPath $path -Name 'NetCfgInstanceId' -Value $InstanceId -PropertyType String | Out-Null
            New-ItemProperty -LiteralPath $path -Name 'Characteristics' -Value $Characteristics -PropertyType DWord | Out-Null
            return $path
        }
        function Get-FakeCharacteristics { param($Path) return [int](Get-ItemProperty -LiteralPath $Path -Name 'Characteristics').Characteristics }
    }

    BeforeEach {
        Mock Write-Log {}
        $script:classKey = "HKCU:\Software\K2sUnitTests\$([guid]::NewGuid())"
        New-Item -Path "$($script:classKey)\Properties" -Force | Out-Null
        $script:adapter = [pscustomobject]@{ Name = 'vEthernet (KubeSwitch)'; InterfaceGuid = $script:guid; Virtual = $true }
        Mock Get-NetAdapter { $script:adapter }
    }

    AfterEach {
        Remove-Item -LiteralPath $script:classKey -Recurse -Force -ErrorAction SilentlyContinue
    }

    Context 'Get-K2sAdapterRegistryKey' {
        It 'finds the key by interface GUID, ignoring case and the Properties subkey' {
            New-FakeAdapterKey $script:classKey '0001' '{00000000-0000-0000-0000-000000000001}' 0x84 | Out-Null
            $expected = New-FakeAdapterKey $script:classKey '0014' $script:guid.ToLower() 0xA1
            $key = Get-K2sAdapterRegistryKey -InterfaceGuid $script:guid -ClassKeyPath $script:classKey
            $key.Error | Should -BeNullOrEmpty
            $key.Path | Should -Be (Get-Item -LiteralPath $expected).PSPath
        }

        It 'reports a missing key without guessing' {
            New-FakeAdapterKey $script:classKey '0001' '{00000000-0000-0000-0000-000000000001}' 0x84 | Out-Null
            $key = Get-K2sAdapterRegistryKey -InterfaceGuid $script:guid -ClassKeyPath $script:classKey
            $key.Path | Should -BeNullOrEmpty
            $key.Error | Should -Match 'no adapter registry key'
        }

        It 'reports ambiguous keys and lists all candidates' {
            New-FakeAdapterKey $script:classKey '0010' $script:guid 0xA1 | Out-Null
            New-FakeAdapterKey $script:classKey '0011' $script:guid 0xA1 | Out-Null
            $key = Get-K2sAdapterRegistryKey -InterfaceGuid $script:guid -ClassKeyPath $script:classKey
            $key.Path | Should -BeNullOrEmpty
            $key.Candidates.Count | Should -Be 2
            $key.Error | Should -Match 'ambiguous'
            $key.Error | Should -Match '0010'
            $key.Error | Should -Match '0011'
        }
    }

    Context 'Get-K2sAdapterHiddenFlag' {
        It 'reads a cleared flag' {
            New-FakeAdapterKey $script:classKey '0014' $script:guid 0xA1 | Out-Null
            $flag = Get-K2sAdapterHiddenFlag -InterfaceAlias 'vEthernet (KubeSwitch)' -ClassKeyPath $script:classKey
            $flag.Error | Should -BeNullOrEmpty
            $flag.Characteristics | Should -Be 0xA1
            $flag.IsHiddenFlagSet | Should -BeFalse
        }

        It 'reads a set flag' {
            New-FakeAdapterKey $script:classKey '0014' $script:guid 0xA9 | Out-Null
            (Get-K2sAdapterHiddenFlag -InterfaceAlias 'vEthernet (KubeSwitch)' -ClassKeyPath $script:classKey).IsHiddenFlagSet | Should -BeTrue
        }

        It 'reports an unknown interface' {
            Mock Get-NetAdapter {}
            (Get-K2sAdapterHiddenFlag -InterfaceAlias 'vEthernet (KubeSwitch)' -ClassKeyPath $script:classKey).Error | Should -Match 'not found'
        }

        It 'reports a missing registry key' {
            $flag = Get-K2sAdapterHiddenFlag -InterfaceAlias 'vEthernet (KubeSwitch)' -ClassKeyPath $script:classKey
            $flag.IsHiddenFlagSet | Should -BeFalse
            $flag.Error | Should -Match 'no adapter registry key'
        }

        It 'is also readable for interfaces that are not K2s-owned' {
            $script:adapter.Name = 'Ethernet'
            New-FakeAdapterKey $script:classKey '0014' $script:guid 0x84 | Out-Null
            (Get-K2sAdapterHiddenFlag -InterfaceAlias 'Ethernet' -ClassKeyPath $script:classKey).Characteristics | Should -Be 0x84
        }
    }

    Context 'Set-K2sAdapterHiddenFlag' {
        It 'sets the NCF_HIDDEN bit and keeps all other bits' {
            $path = New-FakeAdapterKey $script:classKey '0014' $script:guid 0xA1
            $result = Set-K2sAdapterHiddenFlag -InterfaceAlias 'vEthernet (KubeSwitch)' -ClassKeyPath $script:classKey
            $result.Applied | Should -BeTrue
            $result.Changed | Should -BeTrue
            $result.PreviousCharacteristics | Should -Be 0xA1
            Get-FakeCharacteristics $path | Should -Be 0xA9
        }

        It 'does not write when the bit is already set' {
            $path = New-FakeAdapterKey $script:classKey '0014' $script:guid 0xA9
            Mock Set-ItemProperty {}
            $result = Set-K2sAdapterHiddenFlag -InterfaceAlias 'vEthernet (KubeSwitch)' -ClassKeyPath $script:classKey
            $result.Applied | Should -BeTrue
            $result.Changed | Should -BeFalse
            Should -Invoke Set-ItemProperty -Times 0 -Exactly
        }

        It 'refuses an interface that is not K2s-owned and leaves the registry alone' {
            $script:adapter.Name = 'Ethernet'
            $path = New-FakeAdapterKey $script:classKey '0014' $script:guid 0x84
            $result = Set-K2sAdapterHiddenFlag -InterfaceAlias 'Ethernet' -ClassKeyPath $script:classKey
            $result.Applied | Should -BeFalse
            $result.Error | Should -Match 'not a K2s-owned interface'
            Get-FakeCharacteristics $path | Should -Be 0x84
        }

        It 'refuses the external switch of an overridden L2 bridge adapter' {
            $script:adapter.Name = 'vEthernet (Ethernet 2)'
            $path = New-FakeAdapterKey $script:classKey '0014' $script:guid 0xA1
            (Set-K2sAdapterHiddenFlag -InterfaceAlias 'vEthernet (Ethernet 2)' -ClassKeyPath $script:classKey).Applied | Should -BeFalse
            Get-FakeCharacteristics $path | Should -Be 0xA1
        }

        It 'refuses an allow-listed name that is not a virtual adapter' {
            $script:adapter.Virtual = $false
            $path = New-FakeAdapterKey $script:classKey '0014' $script:guid 0xA1
            $result = Set-K2sAdapterHiddenFlag -InterfaceAlias 'vEthernet (KubeSwitch)' -ClassKeyPath $script:classKey
            $result.Applied | Should -BeFalse
            $result.Error | Should -Match 'not a virtual adapter'
            Get-FakeCharacteristics $path | Should -Be 0xA1
        }

        It 'does not guess when the key is ambiguous' {
            $first = New-FakeAdapterKey $script:classKey '0010' $script:guid 0xA1
            $second = New-FakeAdapterKey $script:classKey '0011' $script:guid 0xA1
            $result = Set-K2sAdapterHiddenFlag -InterfaceAlias 'vEthernet (KubeSwitch)' -ClassKeyPath $script:classKey
            $result.Applied | Should -BeFalse
            $result.Error | Should -Match 'ambiguous'
            Get-FakeCharacteristics $first | Should -Be 0xA1
            Get-FakeCharacteristics $second | Should -Be 0xA1
        }

        It 'reports a failed write without throwing' {
            New-FakeAdapterKey $script:classKey '0014' $script:guid 0xA1 | Out-Null
            Mock Set-ItemProperty { throw 'Requested registry access is not allowed.' }
            $result = Set-K2sAdapterHiddenFlag -InterfaceAlias 'vEthernet (KubeSwitch)' -ClassKeyPath $script:classKey
            $result.Applied | Should -BeFalse
            $result.Changed | Should -BeFalse
            $result.Error | Should -Match 'administrator rights'
        }

        It 'does not write with -WhatIf' {
            $path = New-FakeAdapterKey $script:classKey '0014' $script:guid 0xA1
            (Set-K2sAdapterHiddenFlag -InterfaceAlias 'vEthernet (KubeSwitch)' -ClassKeyPath $script:classKey -WhatIf).Applied | Should -BeFalse
            Get-FakeCharacteristics $path | Should -Be 0xA1
        }
    }

    Context 'Clear-K2sAdapterHiddenFlag' {
        It 'clears the NCF_HIDDEN bit and keeps all other bits' {
            $path = New-FakeAdapterKey $script:classKey '0014' $script:guid 0xA9
            $result = Clear-K2sAdapterHiddenFlag -InterfaceAlias 'vEthernet (KubeSwitch)' -ClassKeyPath $script:classKey
            $result.Applied | Should -BeTrue
            $result.Changed | Should -BeTrue
            Get-FakeCharacteristics $path | Should -Be 0xA1
        }

        It 'does not write when the bit is not set' {
            New-FakeAdapterKey $script:classKey '0014' $script:guid 0xA1 | Out-Null
            Mock Set-ItemProperty {}
            $result = Clear-K2sAdapterHiddenFlag -InterfaceAlias 'vEthernet (KubeSwitch)' -ClassKeyPath $script:classKey
            $result.Applied | Should -BeTrue
            $result.Changed | Should -BeFalse
            Should -Invoke Set-ItemProperty -Times 0 -Exactly
        }

        It 'never unhides an adapter hidden by its driver' {
            $script:adapter.Name = 'vEthernet (Default Switch)'
            $path = New-FakeAdapterKey $script:classKey '0014' $script:guid 0x29
            (Clear-K2sAdapterHiddenFlag -InterfaceAlias 'vEthernet (Default Switch)' -ClassKeyPath $script:classKey).Applied | Should -BeFalse
            Get-FakeCharacteristics $path | Should -Be 0x29
        }
    }
}

Describe 'Restart-K2sNetAdapter' -Tag 'unit', 'ci', 'network' {
    BeforeEach {
        Mock Write-Log {}
        Mock Start-Sleep {}
        Mock Disable-NetAdapter {}
        Mock Enable-NetAdapter {}
        Mock Get-NetAdapter { [pscustomobject]@{ Name = 'vEthernet (KubeSwitch)'; Status = 'Up' } }
    }

    It 'disables and enables the adapter with -IncludeHidden and returns $true when it is up' {
        Restart-K2sNetAdapter -InterfaceAlias 'vEthernet (KubeSwitch)' | Should -BeTrue
        Should -Invoke Disable-NetAdapter -Times 1 -Exactly -ParameterFilter { $Name -eq 'vEthernet (KubeSwitch)' -and $IncludeHidden }
        Should -Invoke Enable-NetAdapter -Times 1 -Exactly -ParameterFilter { $Name -eq 'vEthernet (KubeSwitch)' -and $IncludeHidden }
    }

    It 'enables the adapter again even if disabling failed' {
        Mock Disable-NetAdapter { throw 'boom' }
        Restart-K2sNetAdapter -InterfaceAlias 'vEthernet (KubeSwitch)' | Should -BeTrue
        Should -Invoke Enable-NetAdapter -Times 1 -Exactly
    }

    It 'retries enabling and then throws' {
        Mock Enable-NetAdapter { throw 'boom' }
        { Restart-K2sNetAdapter -InterfaceAlias 'vEthernet (KubeSwitch)' } | Should -Throw '*could not be enabled*'
        Should -Invoke Enable-NetAdapter -Times 3 -Exactly
    }

    It 'treats a Disconnected cbr0 host endpoint as ready' {
        Mock Get-NetAdapter { [pscustomobject]@{ Name = 'vEthernet (cbr0_ep)'; Status = 'Disconnected' } }
        Restart-K2sNetAdapter -InterfaceAlias 'vEthernet (cbr0_ep)' | Should -BeTrue
    }

    It 'does not treat a Disconnected KubeSwitch as ready' {
        Mock Get-NetAdapter { [pscustomobject]@{ Name = 'vEthernet (KubeSwitch)'; Status = 'Disconnected' } }
        Restart-K2sNetAdapter -InterfaceAlias 'vEthernet (KubeSwitch)' -TimeoutSeconds 3 | Should -BeFalse
    }

    It 'returns $false when the adapter does not come up within the timeout' {
        Mock Get-NetAdapter { [pscustomobject]@{ Name = 'vEthernet (KubeSwitch)'; Status = 'Disabled' } }
        Restart-K2sNetAdapter -InterfaceAlias 'vEthernet (KubeSwitch)' -TimeoutSeconds 3 | Should -BeFalse
    }
}

Describe 'Set-K2sInterfaceHiddenViaRegistry' -Tag 'unit', 'ci', 'network' {
    BeforeEach {
        Mock Write-Log {}
        Mock Start-Sleep {}
        Mock Test-K2sInterfaceRegistryHidingAllowed { [pscustomobject]@{ Allowed = $true; Reason = $null; Adapter = $null } }
        Mock Set-K2sAdapterHiddenFlag { [pscustomobject]@{ Applied = $true; Changed = $true; RegistryPath = 'HKLM:\fake\0014'; PreviousCharacteristics = 0xA1; Error = $null } }
        Mock Clear-K2sAdapterHiddenFlag { [pscustomobject]@{ Applied = $true; Changed = $true; RegistryPath = 'HKLM:\fake\0014'; PreviousCharacteristics = 0xA9; Error = $null } }
        Mock Restart-K2sNetAdapter { $true }
        $script:postures = @()
        $script:postureCalls = 0
        Mock Test-K2sInterfaceFirewallPosture {
            $index = [Math]::Min($script:postureCalls, $script:postures.Count - 1)
            $script:postureCalls++
            return $script:postures[$index]
        }
    }

    It 'does not touch anything for an interface that is not allowed' {
        Mock Test-K2sInterfaceRegistryHidingAllowed { [pscustomobject]@{ Allowed = $false; Reason = 'not a K2s-owned interface'; Adapter = $null } }
        $result = Set-K2sInterfaceHiddenViaRegistry -InterfaceAlias 'Ethernet'
        $result.Applied | Should -BeFalse
        $result.Error | Should -Match 'not a K2s-owned interface'
        Should -Invoke Set-K2sAdapterHiddenFlag -Times 0 -Exactly
    }

    It 'returns the error when the flag cannot be written' {
        Mock Set-K2sAdapterHiddenFlag { [pscustomobject]@{ Applied = $false; Changed = $false; RegistryPath = $null; PreviousCharacteristics = $null; Error = 'no adapter registry key' } }
        $result = Set-K2sInterfaceHiddenViaRegistry -InterfaceAlias 'vEthernet (KubeSwitch)'
        $result.Applied | Should -BeFalse
        $result.Error | Should -Match 'no adapter registry key'
        Should -Invoke Restart-K2sNetAdapter -Times 0 -Exactly
    }

    It 'does not restart the adapter when it has no profile after setting the flag' {
        $script:postures = @(@{ IsHidden = $true; IsAcceptable = $true; CurrentCategory = 'Hidden' })
        $result = Set-K2sInterfaceHiddenViaRegistry -InterfaceAlias 'vEthernet (KubeSwitch)'
        $result.Applied | Should -BeTrue
        $result.Restarted | Should -BeFalse
        Should -Invoke Restart-K2sNetAdapter -Times 0 -Exactly
        Should -Invoke Clear-K2sAdapterHiddenFlag -Times 0 -Exactly
    }

    It 'restarts the adapter when it is hidden but still has a Public profile' {
        $script:postures = @(
            @{ IsHidden = $true; IsAcceptable = $false; CurrentCategory = 'Public' },
            @{ IsHidden = $true; IsAcceptable = $true; CurrentCategory = 'Hidden' })
        $result = Set-K2sInterfaceHiddenViaRegistry -InterfaceAlias 'vEthernet (KubeSwitch)'
        $result.Applied | Should -BeTrue
        $result.Restarted | Should -BeTrue
        Should -Invoke Restart-K2sNetAdapter -Times 1 -Exactly
        Should -Invoke Clear-K2sAdapterHiddenFlag -Times 0 -Exactly
    }

    It 'reverts the flag when the interface is never reported as hidden' {
        $script:postures = @(@{ IsHidden = $false; IsAcceptable = $false; CurrentCategory = 'Public' })
        $result = Set-K2sInterfaceHiddenViaRegistry -InterfaceAlias 'vEthernet (KubeSwitch)'
        $result.Applied | Should -BeFalse
        $result.Error | Should -Match 'not reported as hidden'
        Should -Invoke Clear-K2sAdapterHiddenFlag -Times 1 -Exactly
        Should -Invoke Restart-K2sNetAdapter -Times 0 -Exactly
    }

    It 'reverts the flag and restarts again when the profile is still there after the restart' {
        $script:postures = @(@{ IsHidden = $true; IsAcceptable = $false; CurrentCategory = 'Public' })
        $result = Set-K2sInterfaceHiddenViaRegistry -InterfaceAlias 'vEthernet (KubeSwitch)'
        $result.Applied | Should -BeFalse
        $result.Restarted | Should -BeTrue
        $result.Error | Should -Match "profile is 'Public'"
        Should -Invoke Clear-K2sAdapterHiddenFlag -Times 1 -Exactly
        Should -Invoke Restart-K2sNetAdapter -Times 2 -Exactly
    }

    It 'reverts the flag when the adapter is not up after the restart' {
        $script:postures = @(@{ IsHidden = $true; IsAcceptable = $false; CurrentCategory = 'Public' })
        $script:restartCalls = 0
        Mock Restart-K2sNetAdapter {
            $script:restartCalls++
            $script:restartCalls -gt 1
        }
        $result = Set-K2sInterfaceHiddenViaRegistry -InterfaceAlias 'vEthernet (KubeSwitch)'
        $result.Applied | Should -BeFalse
        $result.Error | Should -Match "not 'Up'"
        Should -Invoke Clear-K2sAdapterHiddenFlag -Times 1 -Exactly
    }

    It 'does not clear a flag it did not set itself, but still restores the adapter' {
        Mock Set-K2sAdapterHiddenFlag { [pscustomobject]@{ Applied = $true; Changed = $false; RegistryPath = 'HKLM:\fake\0014'; PreviousCharacteristics = 0xA9; Error = $null } }
        $script:postures = @(@{ IsHidden = $true; IsAcceptable = $false; CurrentCategory = 'Public' })
        (Set-K2sInterfaceHiddenViaRegistry -InterfaceAlias 'vEthernet (KubeSwitch)').Applied | Should -BeFalse
        Should -Invoke Clear-K2sAdapterHiddenFlag -Times 0 -Exactly
        Should -Invoke Restart-K2sNetAdapter -Times 2 -Exactly
    }

    It 'restores the adapter and reverts the flag when enabling it fails after the restart' {
        $script:postures = @(@{ IsHidden = $true; IsAcceptable = $false; CurrentCategory = 'Public' })
        $script:restartCalls = 0
        Mock Restart-K2sNetAdapter {
            $script:restartCalls++
            if ($script:restartCalls -eq 1) { throw 'could not be enabled' }
            $true
        }
        $result = Set-K2sInterfaceHiddenViaRegistry -InterfaceAlias 'vEthernet (KubeSwitch)'
        $result.Applied | Should -BeFalse
        $result.Error | Should -Match 'could not be enabled'
        Should -Invoke Clear-K2sAdapterHiddenFlag -Times 1 -Exactly
        Should -Invoke Restart-K2sNetAdapter -Times 2 -Exactly
    }

    It 'throws when the adapter cannot be restored' {
        $script:postures = @(@{ IsHidden = $true; IsAcceptable = $false; CurrentCategory = 'Public' })
        Mock Restart-K2sNetAdapter { throw 'could not be enabled' }
        { Set-K2sInterfaceHiddenViaRegistry -InterfaceAlias 'vEthernet (KubeSwitch)' } | Should -Throw '*Restoring*'
    }

    It 'throws when the adapter does not reach a ready state while being restored' {
        $script:postures = @(@{ IsHidden = $true; IsAcceptable = $false; CurrentCategory = 'Public' })
        $script:restartCalls = 0
        Mock Restart-K2sNetAdapter {
            $script:restartCalls++
            $script:restartCalls -eq 1
        }
        { Set-K2sInterfaceHiddenViaRegistry -InterfaceAlias 'vEthernet (KubeSwitch)' } | Should -Throw '*did not reach a ready state*'
        Should -Invoke Restart-K2sNetAdapter -Times 2 -Exactly
    }

    It 'does nothing with -WhatIf' {
        $result = Set-K2sInterfaceHiddenViaRegistry -InterfaceAlias 'vEthernet (KubeSwitch)' -WhatIf
        $result.Applied | Should -BeFalse
        Should -Invoke Set-K2sAdapterHiddenFlag -Times 0 -Exactly
        Should -Invoke Restart-K2sNetAdapter -Times 0 -Exactly
    }
}

Describe 'Get-K2sHidableInterfaceAliases' -Tag 'unit', 'ci', 'network' {
    It 'includes the loopback adapter switch under the name resolved by Get-L2BridgeName' {
        Mock Get-L2BridgeName { 'Loopbackk2s3' }
        Get-K2sHidableInterfaceAliases | Should -Contain 'vEthernet (Loopbackk2s3)'
    }

    It 'omits the loopback alias but keeps the other aliases when the loopback adapter is ambiguous' {
        Mock Write-Log {}
        Mock Get-L2BridgeName { throw 'multiple loopback adapters' }
        $aliases = Get-K2sHidableInterfaceAliases
        $aliases | Should -Contain 'vEthernet (cbr0_ep)'
        $aliases | Should -HaveCount 2
    }

    It 'rejects the L2 bridge adapter when an override is configured' {
        Mock Get-L2BridgeAdapterOverride { 'Loopbackk2s' }
        Mock Get-L2BridgeName { 'Loopbackk2s' }
        Get-K2sHidableInterfaceAliases | Should -Not -Contain 'vEthernet (Loopbackk2s)'
        Get-K2sHidableInterfaceAliases | Should -Contain 'vEthernet (cbr0_ep)'
    }
}

Describe 'Add-VfpRulesToWindowsNode' -Tag 'unit', 'ci', 'network' {
    BeforeAll {
        function Get-ConfigCniBridgePlugin { 'bridge' }
        function Get-VfpRulesFilePath { 'C:\k2s\bin\cni\vfprules.json' }
    }

    It 'writes the VFP rules for the K2s bridge plugin' {
        Mock Get-ConfigCniBridgePlugin { 'bridge' }
        Mock Remove-Item { }
        Mock Out-File { }

        Add-VfpRulesToWindowsNode -VfpRulesInJsonFormat '{"routes":[]}'

        Should -Invoke Out-File -Exactly 1
    }

    It 'does not write VFP rules for the win-bridge plugin and leaves the file absent' {
        Mock Get-ConfigCniBridgePlugin { 'win-bridge' }
        Mock Remove-Item { }
        Mock Out-File { }

        Add-VfpRulesToWindowsNode -VfpRulesInJsonFormat '{"routes":[]}'

        Should -Invoke Remove-Item -Exactly 1 -ParameterFilter { $Path -eq 'C:\k2s\bin\cni\vfprules.json' }
        Should -Invoke Out-File -Exactly 0
    }
}
