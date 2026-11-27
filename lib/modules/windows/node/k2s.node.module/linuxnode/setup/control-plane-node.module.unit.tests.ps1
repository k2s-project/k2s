# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

BeforeAll {
    $script:modulePath = "$PSScriptRoot/control-plane-node.module.psm1"
    $script:moduleName = (Import-Module $script:modulePath -PassThru -Force -DisableNameChecking).Name
}

Describe 'Start-ControlPlaneNodeOnNewVM KubeSwitch ordering' -Tag 'unit', 'ci', 'control-plane' {
    Context 'When recreating KubeSwitch on Hyper-V' {
        It 'starts the control plane VM before waiting on Set-InterfacePrivate to avoid NLA gateway resolution deadlock' {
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
                function Set-InterfacePrivate { param($InterfaceAlias) }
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
                Mock Set-InterfacePrivate { $script:callOrder.Add("Set-InterfacePrivate:$InterfaceAlias") }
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
                $firstSetPrivateIndex = $script:callOrder.IndexOf('Set-InterfacePrivate:vEthernet (KubeSwitch)')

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
