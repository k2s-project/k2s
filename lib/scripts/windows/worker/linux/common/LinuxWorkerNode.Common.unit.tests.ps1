# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

BeforeAll {
    . "$PSScriptRoot\LinuxWorkerNode.Common.ps1"
    function Write-Log {}
    function Invoke-CmdOnVmViaSSHKey { param($CmdToExecute, $UserName, $IpAddress, [switch]$IgnoreErrors, $ExecutionTimeoutSeconds) }
    function Get-InstalledDistribution {}
    function Test-SupportedWorkerOS {}
    function Get-RemoteArchitecture {}
    function Invoke-Kubectl {}
    function Get-LinuxNodeServicesStartCommand {}
    function Get-LinuxNodeServicesStopCommand {}
}

Describe 'Get-LinuxWorkerNodeProvisioningContext architecture validation' -Tag 'unit', 'ci' {
    BeforeEach {
        Mock Write-Log {}
        Mock Invoke-CmdOnVmViaSSHKey { [pscustomobject]@{ Output = 'worker'; Success = $true } }
        Mock Get-InstalledDistribution { 'debian13' }
        Mock Test-SupportedWorkerOS {}
        Mock Get-RemoteArchitecture { $TestArchitecture }
        Mock Invoke-Kubectl { [pscustomobject]@{ Output = ''; Success = $true } }
    }

    It 'rejects unsupported architectures before checking cluster membership' {
        $TestArchitecture = 'armv7l'

        {
            Get-LinuxWorkerNodeProvisioningContext -UserName worker -IpAddress '192.0.2.10'
        } | Should -Throw '*Unsupported worker architecture*'

        Should -Invoke Invoke-Kubectl -Times 0 -Exactly
    }
}

Describe 'Linux worker node services' -Tag 'unit', 'ci' {
    It 'starts and stops kubelet and the container runtime that the cluster uses' {
        Mock Write-Log {}
        Mock Get-LinuxNodeServicesStartCommand { 'start services of the cluster runtime' }
        Mock Get-LinuxNodeServicesStopCommand { 'stop services of the cluster runtime' }
        Mock Invoke-CmdOnVmViaSSHKey { [pscustomobject]@{ Output = 'k2s-ssh-ok'; Success = $true } }

        Start-LinuxWorkerNodeServices -NodeName 'worker' -IpAddress '192.0.2.10' -UserName 'remote'
        Stop-LinuxWorkerNodeServices -NodeName 'worker' -IpAddress '192.0.2.10' -UserName 'remote'

        Should -Invoke Invoke-CmdOnVmViaSSHKey -Times 1 -Exactly -ParameterFilter { $CmdToExecute -eq 'start services of the cluster runtime' }
        Should -Invoke Invoke-CmdOnVmViaSSHKey -Times 1 -Exactly -ParameterFilter { $CmdToExecute -eq 'stop services of the cluster runtime' }
        Should -Invoke Invoke-CmdOnVmViaSSHKey -Times 0 -Exactly -ParameterFilter { $CmdToExecute -match 'systemctl (start|stop)' }
    }
}
