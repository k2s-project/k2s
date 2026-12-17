# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

BeforeAll {
    $script:modulePath = "$PSScriptRoot/control-plane-node.module.psm1"
    $script:moduleName = (Import-Module $script:modulePath -PassThru -Force -DisableNameChecking).Name
}

Describe 'Start-ControlPlaneNodeOnNewVM KubeSwitch ordering' -Tag 'unit', 'ci', 'control-plane' {
    Context 'When recreating KubeSwitch on Hyper-V' {
        It 'starts the control plane VM before waiting on Set-K2sInterfaceHiddenOrPrivate to avoid NLA gateway resolution deadlock' {
            InModuleScope $moduleName {
                function Get-ConfiguredKubeSwitchIP { '172.19.1.1' }
                function Get-ConfigWslFlag { $false }
                function Get-ControlPlaneNodeDefaultSwitchName { 'KubeSwitch' }
                function Set-IndexForDefaultSwitch {}
                function Get-ConfigControlPlaneNodeHostname { 'kubemaster' }
                function Stop-VirtualMachine { param($VmName, [switch]$Wait) }
                function Remove-KubeSwitch {}
                function New-KubeSwitch {}
                function Connect-KubeSwitch {}
                function Connect-WorkerNodesToKubeSwitch { param($ControlPlaneVMHostName, $SwitchName) }
                function Start-VirtualMachine { param($VmName, [switch]$Wait) }
                function Set-K2sInterfaceHiddenOrPrivate { param($InterfaceAlias) }
                function Add-DnsServer { param($switchname) }
                function Set-RoutesToKubemaster {}
                function Wait-ForSSHConnectionToLinuxVMViaSshKey {}
                function Get-LoopbackAdapterCIDR { '' }
                function Get-NetIPInterface { [pscustomobject]@{ InterfaceAlias = 'vEthernet (KubeSwitch)'; AddressFamily = 'IPv4'; ifIndex = 42 } }
                function Set-NetIPInterface { param($InterfaceIndex, $InterfaceMetric) }
                function Invoke-TimeSync {}
                function Set-RoutesToLinuxWorkloads {}
                function Get-VirtualSwitchName { param($Name) "vEthernet ($Name)" }
                function netsh { param([Parameter(ValueFromRemainingArguments)]$Rest) }

                $script:callOrder = [System.Collections.Generic.List[string]]::new()

                Mock Write-Log {}
                Mock Get-CimInstance { [pscustomobject]@{ NumberOfLogicalProcessors = 8 } }
                Mock CheckKubeSwitchInExpectedState { $false }
                Mock Stop-VirtualMachine { $script:callOrder.Add('Stop-VirtualMachine') }
                Mock Remove-KubeSwitch { $script:callOrder.Add('Remove-KubeSwitch') }
                Mock New-KubeSwitch { $script:callOrder.Add('New-KubeSwitch') }
                Mock Connect-KubeSwitch { $script:callOrder.Add('Connect-KubeSwitch') }
                Mock Connect-WorkerNodesToKubeSwitch { $script:callOrder.Add('Connect-WorkerNodesToKubeSwitch') }
                Mock Start-VirtualMachine { $script:callOrder.Add('Start-VirtualMachine') }
                Mock Set-K2sInterfaceHiddenOrPrivate { $script:callOrder.Add("Set-K2sInterfaceHiddenOrPrivate:$InterfaceAlias") }
                Mock Add-DnsServer {}
                Mock Set-RoutesToKubemaster {}
                Mock Wait-ForSSHConnectionToLinuxVMViaSshKey { $script:callOrder.Add('Wait-ForSSHConnectionToLinuxVMViaSshKey') }
                Mock Get-LoopbackAdapterCIDR { '' }
                Mock Set-NetIPInterface {}
                Mock Invoke-TimeSync {}
                Mock Set-RoutesToLinuxWorkloads { $script:callOrder.Add('Set-RoutesToLinuxWorkloads') }
                Mock Get-VirtualSwitchName { 'vEthernet (KubeSwitch)' }
                Mock netsh {}

                Start-ControlPlaneNodeOnNewVM -DnsServers '8.8.8.8' -SkipHeaderDisplay

                $startVmIndex = $script:callOrder.IndexOf('Start-VirtualMachine')
                $firstSetPrivateIndex = $script:callOrder.IndexOf('Set-K2sInterfaceHiddenOrPrivate:vEthernet (KubeSwitch)')

                $startVmIndex | Should -BeGreaterThan -1
                $firstSetPrivateIndex | Should -BeGreaterThan $startVmIndex
            }
        }
    }
}

Describe 'New-ControlPlaneNodeOnNewVM Linux container runtime' -Tag 'unit', 'ci', 'control-plane', 'container-runtime' {
    It 'stores the runtime before the node is created and selects it on the node before the proxy and kubeadm use it' {
        InModuleScope $moduleName {
            $script:callOrder = [System.Collections.Generic.List[string]]::new()

            # Commands of the installation that only have to be called. A stand-in without parameters takes any argument.
            $otherCommands = @(
                'Test-PathPrerequisites', 'Test-WindowsPrerequisites', 'Test-ControlPlanePrerequisites', 'Stop-InstallationIfRequiredCurlVersionNotInstalled',
                'Write-WarningIfRequiredSshVersionNotInstalled', 'Set-ConfigWslFlag', 'Get-ConfigControlPlaneNodeHostname', 'Get-ConfiguredIPControlPlane',
                'Get-ConfiguredKubeSwitchIP', 'New-KubeSwitch', 'Connect-KubeSwitch', 'Wait-ForSSHConnectionToLinuxVMViaPwd', 'Get-DefaultUserNameControlPlane',
                'Get-DefaultUserPwdControlPlane', 'New-SshKey', 'Copy-LocalPublicSshKeyToRemoteComputer', 'Wait-ForSSHConnectionToLinuxVMViaSshKey',
                'Remove-ControlPlaneAccessViaUserAndPwd', 'Get-ClusterName', 'Set-InstalledClusterName', 'Get-DefaultK8sVersion', 'Get-ConfiguredClusterCIDR',
                'Get-ConfiguredClusterCIDRServices', 'Get-ConfiguredKubeDnsServiceIP', 'Get-NetworkInterfaceName', 'Install-KubectlTool',
                'Copy-KubeConfigFromControlPlaneNode', 'Add-K8sContext', 'Invoke-CmdOnControlPlaneViaSSHKey', 'Set-ConfigControlPlaneNodeHostname', 'Set-EnvVars',
                'Update-NodeLabelsAndTaints', 'Update-CoreDNSConfigurationviaSSH', 'Write-Log'
            )
            foreach ($command in $otherCommands) {
                Set-Item -Path "function:script:$command" -Value { }
                Mock $command { }
            }
            function script:Set-ConfigLinuxContainerRuntime { param($Value) }
            function script:New-LinuxVmAsControlPlaneNode { }
            function script:Set-LinuxContainerRuntimeOnKubenode { param($Runtime, $UserName, $IpAddress) }
            function script:Set-ProxySettingsOnKubenode { }
            function script:Set-UpMasterNode { }
            Mock Invoke-CmdOnControlPlaneViaSSHKey { [pscustomobject]@{ Success = $true; Output = 'kubemaster' } }
            Mock Set-ConfigLinuxContainerRuntime { $script:callOrder.Add("store $Value") }
            Mock New-LinuxVmAsControlPlaneNode { $script:callOrder.Add('create node') }
            Mock Set-LinuxContainerRuntimeOnKubenode { $script:callOrder.Add("select $Runtime") }
            Mock Set-ProxySettingsOnKubenode { $script:callOrder.Add('proxy') }
            Mock Set-UpMasterNode { $script:callOrder.Add('kubeadm') }

            New-ControlPlaneNodeOnNewVM -DnsServers '8.8.8.8' -LinuxContainerRuntime 'containerd' -EffectiveInstallConfigPath 'C:\k2s\effective-install-config.json'

            ($script:callOrder -join ', ') | Should -Be 'store containerd, create node, select containerd, proxy, kubeadm'
        }
    }
}

Describe 'Stop-ControlPlaneNodeOnNewVM node services' -Tag 'unit', 'ci', 'control-plane', 'container-runtime' {
    BeforeEach {
        InModuleScope $moduleName {
            $otherCommands = @(
                'Write-Log', 'Get-ConfigWslFlag', 'Get-ControlPlaneNodeDefaultSwitchName', 'Remove-KubeSwitch', 'Reset-DnsServer',
                'Get-ConfiguredControlPlaneCIDR', 'route'
            )
            foreach ($command in $otherCommands) {
                Set-Item -Path "function:script:$command" -Value { }
                Mock $command { }
            }
            function script:Get-KubeToolsPath { 'TestDrive:\no-kube-tools' }
            function script:Get-ConfigControlPlaneNodeHostname { 'kubemaster' }
            function script:Get-RootConfigk2s { [pscustomobject]@{ podNetworkMasterCIDR = ''; servicesCIDR = ''; servicesCIDRLinux = '' } }
            function script:Get-ConfigLinuxContainerRuntime { }
            function script:Get-LinuxNodeServicesStopCommand { param($Runtime) "stop services of $Runtime" }
            function script:Get-VM { param($Name) }
            function script:Stop-VM { param($Name, [switch]$Force, $WarningAction) }
            function script:Invoke-CmdOnControlPlaneViaSSHKey { param([Parameter(Position = 0)]$CmdToExecute, [switch]$IgnoreErrors, $ExecutionTimeoutSeconds) }

            $script:callOrder = [System.Collections.Generic.List[string]]::new()
            $script:vmState = 'Running'
            Mock Get-VM { [pscustomobject]@{ Name = 'kubemaster'; State = $script:vmState } }
            Mock Stop-VM { $script:callOrder.Add('stop VM') }
            # the node may not answer: the VM is stopped also when the command fails
            Mock Invoke-CmdOnControlPlaneViaSSHKey {
                $script:callOrder.Add("ssh: $CmdToExecute (ignore errors: $IgnoreErrors)")
                [pscustomobject]@{ Success = $false; Output = 'no answer' }
            }
        }
    }

    It 'stops the node services of a running containerd node before its VM, so that the containers do not delay the shutdown' {
        InModuleScope $moduleName {
            Mock Get-ConfigLinuxContainerRuntime { 'containerd' }

            Stop-ControlPlaneNodeOnNewVM -SkipHeaderDisplay

            ($script:callOrder -join ', ') | Should -Be 'ssh: stop services of containerd (ignore errors: True), stop VM'
        }
    }

    It 'stops only the VM when <Case>' -ForEach @(
        @{ Case = 'the node runs CRI-O'; Runtime = 'crio'; VmState = 'Running' }
        @{ Case = 'the VM of a containerd node is not running'; Runtime = 'containerd'; VmState = 'Off' }
    ) {
        InModuleScope $moduleName -Parameters @{ Runtime = $Runtime; VmState = $VmState } {
            param($Runtime, $VmState)
            $script:vmState = $VmState
            Mock Get-ConfigLinuxContainerRuntime { $Runtime }

            Stop-ControlPlaneNodeOnNewVM -SkipHeaderDisplay

            ($script:callOrder -join ', ') | Should -Be 'stop VM'
        }
    }
}

Describe 'Remove-ControlPlaneNodeOnNewVM' -Tag 'unit', 'ci', 'control-plane' {
    BeforeEach {
        InModuleScope $moduleName {
            function script:Get-ConfigWslFlag { $false }
            function script:Get-ConfigControlPlaneNodeHostname { 'kubemaster' }
            function script:Get-VM { }
            function script:Stop-VirtualMachine { param($VmName, [switch]$Wait) }
            function script:Remove-VirtualMachine { param($VmName) }
            function script:Clear-ProvisioningArtifacts {}
            function script:Get-KubeBinPath { 'k2s\bin' }
            function script:Get-KubemasterBaseFilePath { 'k2s\bin\Kubemaster-Base.vhdx' }
            function script:Get-ControlPlaneOnWslRootfsFilePath { 'k2s\bin\Kubemaster-Base.rootfs.tar.gz' }
            function script:Get-KubenodeBaseFileName { 'Kubenode-Base.vhdx' }
            function script:Get-RootConfig {
                [pscustomobject]@{
                    supportedWorkerOS = @(
                        [pscustomobject]@{ os = 'debian12'; cloudImage = [pscustomobject]@{ urlFile = 'debian-12-genericcloud-amd64.qcow2' } },
                        [pscustomobject]@{ os = 'debian13'; cloudImage = [pscustomobject]@{ urlFile = 'debian-13-genericcloud-amd64.qcow2' } }
                    )
                }
            }
            function script:Get-ConfiguredIPControlPlane { '172.19.1.100' }
            function script:Remove-SshKey { param($IpAddress) }
            function script:Clear-WinNode { param($DeleteFilesForOfflineInstallation) }
            function script:Reset-EnvVars {}

            Mock Write-Log {}
            Mock Get-VM { }
            Mock Clear-ProvisioningArtifacts {}
            Mock Test-Path { $true }
            Mock Remove-Item {}
            Mock Remove-SshKey {}
            Mock Clear-WinNode {}
            Mock Reset-EnvVars {}
            Mock Get-Command { $null }
        }
    }

    Context 'when offline installation files shall be deleted' {
        It 'deletes the Linux cloud images of all supported distributions and the base images' {
            InModuleScope $moduleName {
                Remove-ControlPlaneNodeOnNewVM -DeleteFilesForOfflineInstallation -SkipHeaderDisplay

                Should -Invoke Remove-Item -Times 1 -Exactly -ParameterFilter { $Path -like '*debian-12-genericcloud-amd64.qcow2' }
                Should -Invoke Remove-Item -Times 1 -Exactly -ParameterFilter { $Path -like '*debian-13-genericcloud-amd64.qcow2' }
                Should -Invoke Remove-Item -Times 1 -Exactly -ParameterFilter { $Path -like '*Kubemaster-Base.vhdx' }
                Should -Invoke Remove-Item -Times 1 -Exactly -ParameterFilter { $Path -like '*Kubenode-Base.vhdx' }
                Should -Invoke Clear-WinNode -Times 1 -Exactly -ParameterFilter { $DeleteFilesForOfflineInstallation -eq $true }
            }
        }

        It 'does not delete the Linux cloud images when not requested' {
            InModuleScope $moduleName {
                Remove-ControlPlaneNodeOnNewVM -SkipHeaderDisplay

                Should -Invoke Remove-Item -Times 0 -Exactly -ParameterFilter { $Path -like '*qcow2' }
                Should -Invoke Clear-WinNode -Times 1 -Exactly
            }
        }
    }

    Context 'when a cleanup step fails' {
        It 'still attempts all remaining steps and reports the failure' {
            InModuleScope $moduleName {
                Mock Remove-Item { if ($Path -like '*Kubemaster-Base.vhdx') { throw 'file is locked' } }
                Mock Clear-ProvisioningArtifacts { throw 'provisioning cleanup failed' }

                { Remove-ControlPlaneNodeOnNewVM -DeleteFilesForOfflineInstallation -SkipHeaderDisplay } | Should -Throw '*provisioning cleanup failed*file is locked*'

                Should -Invoke Remove-Item -Times 1 -Exactly -ParameterFilter { $Path -like '*debian-13-genericcloud-amd64.qcow2' }
                Should -Invoke Remove-SshKey -Times 1 -Exactly
                Should -Invoke Clear-WinNode -Times 1 -Exactly
                Should -Invoke Reset-EnvVars -Times 1 -Exactly
            }
        }

        It 'reports non-terminating errors as failure' {
            InModuleScope $moduleName {
                Mock Clear-ProvisioningArtifacts { Write-Error 'non-terminating failure' }

                { Remove-ControlPlaneNodeOnNewVM -SkipHeaderDisplay } | Should -Throw '*non-terminating failure*'

                Should -Invoke Reset-EnvVars -Times 1 -Exactly
            }
        }

        It 'does not report success' {
            InModuleScope $moduleName {
                Mock Clear-WinNode { throw 'clear failed' }

                { Remove-ControlPlaneNodeOnNewVM -SkipHeaderDisplay } | Should -Throw '*clear failed*'

                Should -Invoke Write-Log -Times 0 -Exactly -ParameterFilter { $Messages -eq 'Uninstalling K2s control plane done.' }
                Should -Invoke Reset-EnvVars -Times 1 -Exactly
            }
        }
    }
}
