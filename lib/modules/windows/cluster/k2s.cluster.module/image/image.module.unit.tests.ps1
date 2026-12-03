# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

BeforeAll {
    $tokens = $null
    $errors = $null
    $ast = [System.Management.Automation.Language.Parser]::ParseFile(
        "$PSScriptRoot\image.module.psm1", [ref]$tokens, [ref]$errors)
    if ($errors.Count -gt 0) { throw ($errors | Out-String) }
    $function = $ast.Find({
        param($node)
        $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and
            $node.Name -eq 'Remove-ImageOnLinuxViaSSH'
    }, $true)
    . ([scriptblock]::Create($function.Extent.Text))

    function Invoke-CmdOnControlPlaneViaSSHKey { param($CmdToExecute, [switch]$NoLog, [switch]$IgnoreErrors) }
    function Write-Log { param($Message) }
    function Get-ConfigLinuxContainerRuntime { 'crio' }
}

Describe 'Forced Linux image removal' -Tag 'unit', 'ci', 'image' {
    BeforeEach {
        Mock Write-Log {}
        Mock Start-Sleep {}
        Mock Invoke-CmdOnControlPlaneViaSSHKey { @{ Success = $true; Output = '' } }
        Mock Invoke-CmdOnControlPlaneViaSSHKey {
            @{ Success = $true; Output = @('abc123def456', 'abc123def457') }
        } -ParameterFilter { $CmdToExecute -like 'sudo crictl pods -q*' }
    }

    It 'only stops the sandbox with a successful, nonblank matching container query' {
        Mock Invoke-CmdOnControlPlaneViaSSHKey {
            @{ Success = $true; Output = @(' ', '', 'def123abc456') }
        } -ParameterFilter { $CmdToExecute -like 'sudo crictl ps*-p abc123def456 *' }
        Mock Invoke-CmdOnControlPlaneViaSSHKey {
            @{ Success = $true; Output = @(' ', '') }
        } -ParameterFilter { $CmdToExecute -like 'sudo crictl ps*-p abc123def457 *' }

        Remove-ImageOnLinuxViaSSH -ImageId 'image' -ImageReference 'image' -NodeName 'control-plane' -IsControlPlane -Force

        Should -Invoke Invoke-CmdOnControlPlaneViaSSHKey -Times 1 -Exactly -ParameterFilter { $CmdToExecute -like 'sudo crictl stopp abc123def456 *' }
        Should -Invoke Invoke-CmdOnControlPlaneViaSSHKey -Times 1 -Exactly -ParameterFilter { $CmdToExecute -like 'sudo crictl rmp abc123def456 *' }
        Should -Invoke Invoke-CmdOnControlPlaneViaSSHKey -Times 0 -Exactly -ParameterFilter { $CmdToExecute -match '^sudo crictl (stopp|rmp) abc123def457 ' }
    }

    It 'does not stop containers or sandboxes using output from a failed SSH query' {
        Mock Invoke-CmdOnControlPlaneViaSSHKey {
            @{ Success = $false; Output = 'def123abc456' }
        } -ParameterFilter { $CmdToExecute -like 'sudo crictl ps *' }

        Remove-ImageOnLinuxViaSSH -ImageId 'image' -ImageReference 'image' -NodeName 'control-plane' -IsControlPlane -Force

        Should -Invoke Invoke-CmdOnControlPlaneViaSSHKey -Times 0 -Exactly -ParameterFilter { $CmdToExecute -like 'sudo crictl stop*' }
    }

    It 'still tries image removal when the sandbox list fails' {
        Mock Invoke-CmdOnControlPlaneViaSSHKey {
            @{ Success = $false; Output = 'abc123def456' }
        } -ParameterFilter { $CmdToExecute -like 'sudo crictl pods -q*' -or $CmdToExecute -like 'command -v buildah*' }

        Remove-ImageOnLinuxViaSSH -ImageId 'image' -ImageReference 'image' -NodeName 'control-plane' -IsControlPlane -Force

        Should -Invoke Invoke-CmdOnControlPlaneViaSSHKey -Times 0 -Exactly -ParameterFilter { $CmdToExecute -like 'sudo crictl ps*-p *' }
        Should -Invoke Invoke-CmdOnControlPlaneViaSSHKey -Times 1 -Exactly -ParameterFilter { $CmdToExecute -like 'sudo crictl rmi *' }
    }
}
