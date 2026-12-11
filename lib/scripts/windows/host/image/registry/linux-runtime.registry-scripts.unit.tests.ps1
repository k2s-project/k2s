# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

BeforeAll {
    $functionsByScript = @{
        'Add-Registry.ps1'    = @('ConvertTo-LinuxSingleQuoteEscaped', 'Set-RegistryOnLinuxTarget', 'Set-ContainerdRegistryOnLinuxTarget')
        'Remove-Registry.ps1' = @('Remove-RegistryOnLinuxTarget')
    }
    foreach ($scriptName in $functionsByScript.Keys) {
        $scriptPath = Join-Path $PSScriptRoot $scriptName
        $tokens = $null
        $parseErrors = $null
        $ast = [System.Management.Automation.Language.Parser]::ParseFile($scriptPath, [ref]$tokens, [ref]$parseErrors)
        if ($parseErrors.Count -gt 0) {
            throw "Failed to parse '$scriptPath': $($parseErrors[0].Message)"
        }
        foreach ($name in $functionsByScript[$scriptName]) {
            $functionAst = $ast.Find({
                    param($node)
                    $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -eq $name
                }, $true)
            if ($null -eq $functionAst) {
                throw "Function '$name' not found in '$scriptPath'"
            }
            . ([scriptblock]::Create($functionAst.Extent.Text))
        }
    }

    Import-Module "$PSScriptRoot\..\..\..\..\..\modules\windows\node\k2s.node.module\linuxnode\runtime\container-runtime.module.psm1" -Force

    function Write-Log { param([Parameter(ValueFromPipeline)]$Messages, [switch]$Console) process {} }
    function Get-ConfigLinuxContainerRuntime { 'crio' }
    function Get-LinuxTransparentProxyPrefix { param($LogPrefix, $NodeName, $Reference) 'HTTPS_PROXY=http://172.19.1.1:8181 ' }
    function Invoke-CmdOnControlPlaneViaSSHKey { param([Parameter(Position = 0)]$CmdToExecute, $Timeout, [switch]$NoLog, [switch]$IgnoreErrors) }
    function Invoke-CmdOnVmViaSSHKey { param($CmdToExecute, $IpAddress, $UserName, [switch]$NoLog, [switch]$IgnoreErrors) }

    $controlPlane = @{ Kind = 'ControlPlane'; Name = 'kubemaster' }
    $worker = @{ Kind = 'LinuxWorker'; Name = 'worker1'; IpAddress = '172.19.1.101'; Username = 'worker' }
    $registry = 'registry.example:5000'
}

Describe 'Registry of a selected Linux node' -Tag 'unit', 'ci', 'registry', 'container-runtime' {
    BeforeEach {
        $script:commands = [System.Collections.Generic.List[string]]::new()
        $script:failurePattern = ''
        $remoteCommand = {
            $script:commands.Add($CmdToExecute)
            [pscustomobject]@{ Success = (!$script:failurePattern -or $CmdToExecute -notlike $script:failurePattern); Output = '' }
        }
        Mock Invoke-CmdOnControlPlaneViaSSHKey $remoteCommand
        Mock Invoke-CmdOnVmViaSSHKey $remoteCommand
    }

    It 'configures the registry, logs in through the proxy and gives containerd the credentials on a containerd worker' {
        Mock Get-ConfigLinuxContainerRuntime { 'containerd' }

        Set-RegistryOnLinuxTarget -NodeInfo $worker -Registry $registry -Insecure $true -UseHttps $false -User 'user' -Pwd 'secret'

        $hostsToml = Get-ContainerdRegistryHostsToml -Registry $registry -PlainHttp -SkipVerify
        @($script:commands) | Should -Be (
            @(Get-ContainerdRegistryConfigCommands -Registry $registry -HostsToml $hostsToml) +
            @(Get-BuildKitRegistryConfigCommands -Registry $registry -PlainHttp -SkipVerify) +
            (Get-ContainerdRegistryLoginCommand -Registry $registry -UserName 'user' -Password 'secret' -EnvironmentPrefix 'HTTPS_PROXY=http://172.19.1.1:8181 ' -Insecure) +
            @(Get-ContainerdRegistryAuthCommands -Registry $registry -UserName 'user' -Password 'secret')
        )
        Should -Invoke Invoke-CmdOnVmViaSSHKey -Times $script:commands.Count -Exactly -ParameterFilter { $IpAddress -eq '172.19.1.101' -and $UserName -eq 'worker' -and $NoLog }
        Should -Invoke Invoke-CmdOnControlPlaneViaSSHKey -Times 0 -Exactly
    }

    It 'configures a registry without credentials on a containerd node without a login' {
        Mock Get-ConfigLinuxContainerRuntime { 'containerd' }

        Set-RegistryOnLinuxTarget -NodeInfo $controlPlane -Registry $registry

        $script:commands.Count | Should -Be 5
        @($script:commands | Where-Object { $_ -match ' login |config\.toml|restart containerd' }).Count | Should -Be 0
        Should -Invoke Invoke-CmdOnVmViaSSHKey -Times 0 -Exactly
    }

    It 'does not give containerd credentials that the registry did not accept' {
        Mock Get-ConfigLinuxContainerRuntime { 'containerd' }
        $script:failurePattern = '* login *'

        { Set-RegistryOnLinuxTarget -NodeInfo $controlPlane -Registry $registry -User 'user' -Pwd 'wrong' } | Should -Throw "Login to registry '$registry' failed on Linux control-plane 'kubemaster'"

        @($script:commands | Where-Object { $_ -match 'config\.toml|restart containerd' }).Count | Should -Be 0
    }

    It 'keeps the registry configuration of a CRI-O node' {
        Set-RegistryOnLinuxTarget -NodeInfo $controlPlane -Registry $registry -Insecure $true -User 'user' -Pwd 'secret'

        $script:commands[0] | Should -BeExactly 'sudo mkdir -p /etc/containers/registries.conf.d'
        $script:commands[1] | Should -BeLike '*| sudo tee /etc/containers/registries.conf.d/registry.example5000.conf > /dev/null'
        $script:commands[2] | Should -BeExactly "sudo HTTPS_PROXY=http://172.19.1.1:8181 buildah login --authfile /root/.config/containers/auth.json -u 'user' -p 'secret' 'registry.example:5000' > /dev/null 2>&1"
        @($script:commands | Select-Object -Skip 3) | Should -Be @('sudo systemctl daemon-reload', 'sudo systemctl restart crio')
    }

    It 'removes the registry and its credentials from a containerd node without starting CRI-O' {
        Mock Get-ConfigLinuxContainerRuntime { 'containerd' }

        Remove-RegistryOnLinuxTarget -NodeInfo $controlPlane -Registry $registry

        @($script:commands) | Should -Be (@(Get-ContainerdRegistryLogoutCommand -Registry $registry) + @(Get-ContainerdRegistryRemovalCommands -Registry $registry))
        @($script:commands | Where-Object { $_ -match 'crio|buildah' }).Count | Should -Be 0
    }

    It 'keeps the removal on a CRI-O node' {
        Remove-RegistryOnLinuxTarget -NodeInfo $worker -Registry $registry

        @($script:commands) | Should -Be @(
            'sudo rm -rf /etc/containers/registries.conf.d/registry.example5000.conf',
            "sudo buildah logout --authfile /root/.config/containers/auth.json 'registry.example:5000'",
            'sudo systemctl daemon-reload',
            'sudo systemctl restart crio'
        )
    }
}
