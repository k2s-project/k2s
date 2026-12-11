# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

BeforeAll {
    $modulePath = Join-Path $PSScriptRoot 'registry.module.psm1'
    $tokens = $null
    $parseErrors = $null
    $ast = [System.Management.Automation.Language.Parser]::ParseFile($modulePath, [ref]$tokens, [ref]$parseErrors)
    if ($parseErrors.Count -gt 0) {
        throw "Failed to parse '$modulePath': $($parseErrors[0].Message)"
    }

    $functionNames = @(
        'Set-Registry', 'Set-ContainerdRegistry', 'Remove-Registry', 'Connect-Buildah', 'Connect-LinuxRegistry', 'Disconnect-Buildah', 'Disconnect-LinuxRegistry',
        'Get-RegistryAuthJson', 'Get-RegistryAuthEntry', 'Add-RegistryAuthToContainerdConfigToml', 'Remove-RegistryAuthToContainerdConfigToml'
    )
    foreach ($name in $functionNames) {
        $functionAst = $ast.Find({
                param($node)
                $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -eq $name
            }, $true)
        if ($null -eq $functionAst) {
            throw "Function '$name' not found in '$modulePath'"
        }
        . ([scriptblock]::Create($functionAst.Extent.Text))
    }

    Import-Module "$PSScriptRoot\..\..\..\..\node\k2s.node.module\linuxnode\runtime\container-runtime.module.psm1" -Force

    function Write-Log { param([Parameter(ValueFromPipeline)]$Messages, [switch]$Console) process {} }
    function Get-ConfigLinuxContainerRuntime { 'crio' }
    function Invoke-CmdOnControlPlaneViaSSHKey { param([Parameter(Position = 0)]$CmdToExecute, $Timeout, [switch]$NoLog, [switch]$IgnoreErrors) }
    function Get-SystemDriveLetter { 'K2sRegistryTest' }

    # the Windows part of the functions writes below '<system drive>:\etc' and '<kube path>\cfg'
    New-PSDrive -Name 'K2sRegistryTest' -PSProvider FileSystem -Root $TestDrive | Out-Null
    $kubePath = Join-Path $TestDrive 'k2s'
    $windowsConfig = Join-Path $kubePath 'cfg\containerd\config.toml'
    New-Item -Path (Split-Path $windowsConfig -Parent) -ItemType Directory -Force | Out-Null

    function Get-DecodedContent {
        param ([string] $Command)
        $Command -match "^echo '([^']+)' \| base64 -d" | Should -BeTrue
        return [System.Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($Matches[1]))
    }
}

AfterAll {
    Remove-PSDrive -Name 'K2sRegistryTest' -ErrorAction SilentlyContinue
}

Describe 'Registries of the Linux control plane' -Tag 'unit', 'ci', 'registry', 'container-runtime' {
    BeforeEach {
        $script:commands = [System.Collections.Generic.List[string]]::new()
        $script:failurePattern = ''
        Mock Invoke-CmdOnControlPlaneViaSSHKey {
            $script:commands.Add($CmdToExecute)
            [pscustomobject]@{ Success = (!$script:failurePattern -or $CmdToExecute -notlike $script:failurePattern); Output = '' }
        }
        Mock Start-Sleep {}
    }

    Context 'registry settings' {
        It 'gives a containerd node the hosts.toml of the Windows node and a BuildKit entry' {
            Mock Get-ConfigLinuxContainerRuntime { 'containerd' }

            Set-Registry -Name 'k2s.registry.local:30500' -LocalRegistry

            $windowsHostsToml = [System.IO.File]::ReadAllText((Join-Path $TestDrive 'etc\containerd\certs.d\k2s.registry.local30500\hosts.toml'))
            $windowsHostsToml | Should -Match 'plain_http = true'
            $script:commands.Count | Should -Be 5
            $script:commands[0] | Should -BeExactly 'sudo mkdir -p /etc/containerd/certs.d/k2s.registry.local:30500'
            $script:commands[1] | Should -BeLike '*| sudo tee /etc/containerd/certs.d/k2s.registry.local:30500/hosts.toml > /dev/null'
            (Get-DecodedContent $script:commands[1]).Trim() | Should -BeExactly ($windowsHostsToml -replace "`r", '').Trim()
            (Get-DecodedContent $script:commands[3]) -split "`n" | Where-Object { $_ } | Should -Be @(
                '# K2s registry k2s.registry.local:30500 begin', '[registry."k2s.registry.local:30500"]', '  http = true', '  insecure = true', '# K2s registry k2s.registry.local:30500 end'
            )
            $script:commands[4] | Should -BeExactly 'sudo systemctl try-restart buildkit'
            @($script:commands | Where-Object { $_ -match 'registries\.conf|crio' }).Count | Should -Be 0
        }

        It 'lets BuildKit pull the images of a mirrored registry through the mirror' {
            Mock Get-ConfigLinuxContainerRuntime { 'containerd' }

            Set-Registry -Name 'docker.io' -Https -SkipVerify -Mirror 'mirror.example' -Server 'registry-1.docker.io'

            $buildKitContent = @($script:commands | Where-Object { $_ -like '*buildkitd.toml > /dev/null' } | ForEach-Object { Get-DecodedContent $_ }) -join ''
            $buildKitContent | Should -Match '\[registry\."docker\.io"\]\n  mirrors = \["mirror\.example"\]'
            $buildKitContent | Should -Match '\[registry\."mirror\.example"\]\n  insecure = true'
        }

        It 'fails when a containerd node does not take the settings of a registry' {
            Mock Get-ConfigLinuxContainerRuntime { 'containerd' }
            $script:failurePattern = '*hosts.toml*'

            { Set-Registry -Name 'registry.example' -Https } | Should -Throw "*registry 'registry.example' could not be configured on the Linux control plane*"

            @($script:commands | Where-Object { $_ -like '*buildkit*' }).Count | Should -Be 0
        }

        It 'keeps the registry settings of a CRI-O node as they were' {
            Set-Registry -Name 'registry.example' -Https

            @($script:commands) | Should -Be @(
                'mkdir -p /etc/containers/registries.conf.d',
                "echo -e '[[registry]]\nlocation=\`"registry.example\`"\ninsecure=false' | sudo tee /etc/containers/registries.conf.d/registry.example.conf",
                'sudo systemctl daemon-reload',
                'sudo systemctl restart crio'
            )
        }

        It 'removes all registries of a containerd node that match the name, without starting CRI-O' {
            Mock Get-ConfigLinuxContainerRuntime { 'containerd' }

            Remove-Registry -Name 'k2s.registry.local*'

            @($script:commands) | Should -Be @(Get-ContainerdRegistryRemovalCommands -Registry 'k2s.registry.local*')
            $script:commands[0] | Should -BeExactly 'sudo rm -rf /etc/containerd/certs.d/k2s.registry.local*'
            @($script:commands | Where-Object { $_ -match 'crio' }).Count | Should -Be 0
        }
    }

    Context 'credentials' {
        It 'logs in on a containerd node with nerdctl through the proxy of the Windows host and gives containerd the credentials' {
            Mock Get-ConfigLinuxContainerRuntime { 'containerd' }
            Mock -ModuleName 'container-runtime.module' Get-ConfiguredKubeSwitchIP { '172.19.1.1' }

            Connect-LinuxRegistry -username 'user' -password 'secret' -registry 'registry.example:5000' -Insecure

            $script:commands.Count | Should -Be 3
            $proxyPrefix = 'HTTP_PROXY=http://172.19.1.1:8181 HTTPS_PROXY=http://172.19.1.1:8181 NO_PROXY=k2s.registry.local,localhost,127.0.0.1 '
            $script:commands[0] | Should -BeExactly (Get-ContainerdRegistryLoginCommand -Registry 'registry.example:5000' -UserName 'user' -Password 'secret' -EnvironmentPrefix $proxyPrefix -Insecure)
            @($script:commands | Select-Object -Skip 1) | Should -Be @(Get-ContainerdRegistryAuthCommands -Registry 'registry.example:5000' -UserName 'user' -Password 'secret')
            Should -Invoke Invoke-CmdOnControlPlaneViaSSHKey -Times 3 -Exactly -ParameterFilter { $NoLog }
        }

        It 'does not give containerd credentials that the registry did not accept' {
            Mock Get-ConfigLinuxContainerRuntime { 'containerd' }
            $script:failurePattern = '* login *'

            { Connect-LinuxRegistry -username 'user' -password 'wrong' -registry 'registry.example:5000' } | Should -Throw '*Login to registry registry.example:5000 not possible*'

            @($script:commands | Where-Object { $_ -notlike '* login *' }).Count | Should -Be 0
        }

        It 'keeps the Buildah login and logout on a CRI-O node' {
            Connect-LinuxRegistry -username 'user' -password 'secret' -registry 'registry.example'
            Disconnect-LinuxRegistry -registry 'registry.example'

            @($script:commands) | Should -Be @(
                "sudo buildah login --authfile /root/.config/containers/auth.json -u 'user' -p 'secret' 'registry.example' > /dev/null 2>&1",
                "sudo buildah logout --authfile /root/.config/containers/auth.json 'registry.example'"
            )
        }

        It 'takes the credentials for the Windows node from the login on a containerd node' {
            Mock Get-ConfigLinuxContainerRuntime { 'containerd' }
            Set-Content -Path $windowsConfig -Value @('[plugins."io.containerd.grpc.v1.cri".registry.configs]', '        #add_new_registry_auth')

            $authJson = Get-RegistryAuthJson -RegistryName 'registry.example:5000' -UserName 'user' -Password 'secret'
            Add-RegistryAuthToContainerdConfigToml -registryName 'registry.example:5000' -authJson $authJson

            $script:commands.Count | Should -Be 0
            $expectedAuth = [Convert]::ToBase64String([System.Text.Encoding]::UTF8.GetBytes('user:secret'))
            (Get-Content $windowsConfig -Raw) | Should -Match ([regex]::Escape("configs.`"registry.example:5000`".auth]") + '\r?\n\s+auth = "' + [regex]::Escape($expectedAuth) + '"')
        }

        It 'removes the credentials of the Windows node when nerdctl stored them under the name with the HTTPS port' {
            Set-Content -Path $windowsConfig -Value @(
                '        [plugins."io.containerd.grpc.v1.cri".registry.configs."registry.example".auth]', '          auth = "dXNlcjpzZWNyZXQ="', '', '        #add_new_registry_auth'
            )

            Remove-RegistryAuthToContainerdConfigToml -registryName 'registry.example' -authJson '{"auths":{"registry.example:443":{"auth":"dXNlcjpzZWNyZXQ="}}}'

            @(Get-Content $windowsConfig | Where-Object { $_ }) | Should -Be @('        #add_new_registry_auth')
        }
    }
}
