# SPDX-FileCopyrightText: © 2024 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

# Load the module to be tested
Import-Module "$PSScriptRoot\config.module.psm1"

Describe "Get-MinimalProvisioningBaseMemorySize" {
    It "should return 2GB " {
        $result = Get-MinimalProvisioningBaseMemorySize       
        $result | Should -Be 2GB
    }
}

Describe "Get-MinimalProvisioningBaseImageDiskSize" {
    It "should return 10GB" {
        $result = Get-MinimalProvisioningBaseImageDiskSize        
        $result | Should -Be 10GB
    }
}

Describe "Get-DefaultRegistry" -Tag "unit", "ci" {
    BeforeAll {
        Import-Module "$PSScriptRoot\config.module.psm1" -Force
    }

    It "should return defaultRegistry from cfg/config.json" {
        $result = Get-DefaultRegistry
        $result | Should -Not -BeNullOrEmpty
        $result | Should -Be 'ghcr.io/k2s-project'
    }
}

Describe "Get-SSHKeyControlPlane" {
    Context "When default key file exists" {
        It "should return the default SSH control plane key path" {
            Mock Test-Path -ModuleName 'config.module' { return $true }
            $keyPath = Get-SSHKeyControlPlane
            $keyPath | Should -Not -BeNullOrEmpty
            $keyPath | Should -BeLike "*id_rsa"
        }
    }

    Context "When default key file does not exist, but key exists in a user directory" {
        It "should return the existing key path from the user directory" {
            Mock Test-Path -ModuleName 'config.module' {
                param($Path)
                if ($Path -like "*Users" -or $Path -eq 'C:\Users\user1\.ssh\k2s\id_rsa') { return $true }
                return $false
            }
            Mock Get-ChildItem -ModuleName 'config.module' {
                return @([PSCustomObject]@{ Name = 'user1'; FullName = 'C:\Users\user1' })
            } -ParameterFilter { $Path -like "*Users" }

            $keyPath = Get-SSHKeyControlPlane
            $keyPath | Should -Be 'C:\Users\user1\.ssh\k2s\id_rsa'
        }
    }

    Context "When default key points to systemprofile, key does not exist, but user .ssh directory exists" {
        It "should return the derived key path in the user directory" {
            Mock Test-Path -ModuleName 'config.module' {
                param($Path)
                if ($Path -like "*Users" -or $Path -eq 'C:\Users\user1\.ssh') { return $true }
                return $false
            }
            Mock Get-ChildItem -ModuleName 'config.module' {
                return @([PSCustomObject]@{ Name = 'user1'; FullName = 'C:\Users\user1' })
            } -ParameterFilter { $Path -like "*Users" }

            InModuleScope 'config.module' {
                $origKey = $script:sshKeyControlPlane
                $script:sshKeyControlPlane = 'C:\Windows\System32\config\systemprofile\.ssh\k2s\id_rsa'
                try {
                    $keyPath = Get-SSHKeyControlPlane
                    $keyPath | Should -Be 'C:\Users\user1\.ssh\k2s\id_rsa'
                }
                finally {
                    $script:sshKeyControlPlane = $origKey
                }
            }
        }
    }

    Context "When no key or user directory exists" {
        It "should return default sshKeyControlPlane path" {
            Mock Test-Path -ModuleName 'config.module' {
                param($Path)
                if ($Path -like "*Users") { return $true }
                return $false
            }
            Mock Get-ChildItem -ModuleName 'config.module' { return @() }

            $keyPath = Get-SSHKeyControlPlane
            $keyPath | Should -Not -BeNullOrEmpty
        }
    }
}

Describe "Get-SshConfigDir" {
    Context "When default sshConfigDir exists" {
        It "should return default sshConfigDir" {
            Mock Test-Path -ModuleName 'config.module' { return $true }
            $sshDir = Get-SshConfigDir
            $sshDir | Should -Not -BeNullOrEmpty
            $sshDir | Should -BeLike "*.ssh*"
        }
    }

    Context "When default sshConfigDir does not exist, but key exists in a user directory" {
        It "should return parent .ssh folder of the found key" {
            Mock Test-Path -ModuleName 'config.module' {
                param($Path)
                if ($Path -like "*Users" -or $Path -eq 'C:\Users\user1\.ssh\k2s\id_rsa') { return $true }
                return $false
            }
            Mock Get-ChildItem -ModuleName 'config.module' {
                return @([PSCustomObject]@{ Name = 'user1'; FullName = 'C:\Users\user1' })
            } -ParameterFilter { $Path -like "*Users" }

            $sshDir = Get-SshConfigDir
            $sshDir | Should -Be 'C:\Users\user1\.ssh'
        }
    }

    Context "When default sshConfigDir and key do not exist, but user .ssh directory exists" {
        It "should return user .ssh directory" {
            Mock Test-Path -ModuleName 'config.module' {
                param($Path)
                if ($Path -like "*Users" -or $Path -eq 'C:\Users\user1\.ssh') { return $true }
                return $false
            }
            Mock Get-ChildItem -ModuleName 'config.module' {
                return @([PSCustomObject]@{ Name = 'user1'; FullName = 'C:\Users\user1' })
            } -ParameterFilter { $Path -like "*Users" }

            $sshDir = Get-SshConfigDir
            $sshDir | Should -Be 'C:\Users\user1\.ssh'
        }
    }

    Context "When no dir or key exists anywhere" {
        It "should return default sshConfigDir" {
            Mock Test-Path -ModuleName 'config.module' {
                param($Path)
                if ($Path -like "*Users") { return $true }
                return $false
            }
            Mock Get-ChildItem -ModuleName 'config.module' { return @() }

            $sshDir = Get-SshConfigDir
            $sshDir | Should -Not -BeNullOrEmpty
        }
    }
}

Describe 'AdditionalNoProxy' -Tag 'unit', 'ci' {
    BeforeAll {
        Import-Module "$PSScriptRoot\config.module.psm1" -Force
        InModuleScope config.module {
            function script:Write-Log { }
        }
    }

    AfterAll {
        InModuleScope config.module {
            Remove-Item function:script:Write-Log
        }
    }

    Context 'Get-ConfigAdditionalNoProxy' {
        It 'returns an empty array when the key is not set' {
            Mock -ModuleName config.module Get-ConfigValue { return $null }

            $result = Get-ConfigAdditionalNoProxy

            @($result).Count | Should -Be 0
        }

        It 'splits and trims the persisted comma separated value' {
            Mock -ModuleName config.module Get-ConfigValue { return '172.19.1.1, 172.22.8.221 ,' }

            $result = Get-ConfigAdditionalNoProxy

            $result | Should -Be @('172.19.1.1', '172.22.8.221')
            Should -Invoke Get-ConfigValue -ModuleName config.module -ParameterFilter { $Key -eq 'AdditionalNoProxy' }
        }
    }

    Context 'Set-ConfigAdditionalNoProxy' {
        It 'persists the unique entries as one comma separated value' {
            Mock -ModuleName config.module Write-Log { }
            Mock -ModuleName config.module Set-ConfigValue { }

            Set-ConfigAdditionalNoProxy -Value @('172.19.1.1', '172.22.8.221,172.19.1.1')

            Should -Invoke Set-ConfigValue -ModuleName config.module -Exactly 1 -ParameterFilter {
                $Key -eq 'AdditionalNoProxy' -and $Value -eq '172.19.1.1,172.22.8.221'
            }
        }
    }
}

Describe 'CniBridgePlugin' -Tag 'unit', 'ci' {
    BeforeAll {
        Import-Module "$PSScriptRoot\config.module.psm1" -Force
        InModuleScope config.module {
            function script:Write-Log { }
        }
    }

    AfterAll {
        InModuleScope config.module {
            Remove-Item function:script:Write-Log
        }
    }

    Context 'Get-ConfigCniBridgePlugin' {
        It 'defaults to bridge when the key is not set' {
            Mock -ModuleName config.module Get-ConfigValue { return $null }

            Get-ConfigCniBridgePlugin | Should -Be 'bridge'
        }

        It 'returns the persisted plugin' {
            Mock -ModuleName config.module Get-ConfigValue { return 'win-bridge' }

            Get-ConfigCniBridgePlugin | Should -Be 'win-bridge'
            Should -Invoke Get-ConfigValue -ModuleName config.module -ParameterFilter { $Key -eq 'CniBridgePlugin' }
        }
    }

    Context 'Set-ConfigCniBridgePlugin' {
        It 'persists the plugin name under CniBridgePlugin' {
            Mock -ModuleName config.module Set-ConfigValue { }

            Set-ConfigCniBridgePlugin -Value 'win-bridge'

            Should -Invoke Set-ConfigValue -ModuleName config.module -Exactly 1 -ParameterFilter {
                $Key -eq 'CniBridgePlugin' -and $Value -eq 'win-bridge'
            }
        }

        It 'rejects any other plugin name' {
            Mock -ModuleName config.module Set-ConfigValue { }

            { Set-ConfigCniBridgePlugin -Value 'vfp-bridge' } | Should -Throw
            Should -Invoke Set-ConfigValue -ModuleName config.module -Exactly 0
        }
    }
}
