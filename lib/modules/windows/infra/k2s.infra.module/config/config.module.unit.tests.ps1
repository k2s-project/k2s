# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

# Load the module to be tested. Imported in BeforeAll, since a module imported during discovery can be
# unloaded by other test files before these tests run.
BeforeAll {
    Import-Module "$PSScriptRoot\config.module.psm1" -Force
}

Describe 'Get-ConfigLinuxContainerRuntime' -Tag 'unit', 'ci' {
    It 'returns crio for a setup that predates the runtime selection' {
        Mock Get-ConfigValue -ModuleName 'config.module' { return $null } -ParameterFilter { $Key -eq 'LinuxContainerRuntime' }

        Get-ConfigLinuxContainerRuntime | Should -Be 'crio'
    }

    It 'returns the runtime stored in the setup config' {
        Mock Get-ConfigValue -ModuleName 'config.module' { return 'containerd' } -ParameterFilter { $Key -eq 'LinuxContainerRuntime' }

        Get-ConfigLinuxContainerRuntime | Should -Be 'containerd'
    }

    It 'fails for a stored value that is no supported runtime' {
        Mock Get-ConfigValue -ModuleName 'config.module' { return 'docker' } -ParameterFilter { $Key -eq 'LinuxContainerRuntime' }

        { Get-ConfigLinuxContainerRuntime } | Should -Throw "*Unsupported Linux container runtime 'docker'*"
    }
}

Describe 'Set-ConfigLinuxContainerRuntime' -Tag 'unit', 'ci' {
    It 'stores a supported runtime in the setup config' {
        Mock Set-ConfigValue -ModuleName 'config.module' { }

        Set-ConfigLinuxContainerRuntime -Value 'containerd'

        Should -Invoke Set-ConfigValue -ModuleName 'config.module' -Times 1 -Exactly -ParameterFilter { $Key -eq 'LinuxContainerRuntime' -and $Value -eq 'containerd' }
    }

    It 'rejects an unsupported runtime' {
        Mock Set-ConfigValue -ModuleName 'config.module' { }

        { Set-ConfigLinuxContainerRuntime -Value 'docker' } | Should -Throw

        Should -Invoke Set-ConfigValue -ModuleName 'config.module' -Times 0 -Exactly
    }
}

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
