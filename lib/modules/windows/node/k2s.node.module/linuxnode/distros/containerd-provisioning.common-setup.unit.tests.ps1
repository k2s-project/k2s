# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

BeforeAll {
    $modulePath = Join-Path $PSScriptRoot 'common-setup.module.psm1'
    $tokens = $null
    $parseErrors = $null
    $ast = [System.Management.Automation.Language.Parser]::ParseFile($modulePath, [ref]$tokens, [ref]$parseErrors)
    if ($parseErrors.Count -gt 0) {
        throw "Failed to parse '$modulePath': $($parseErrors[0].Message)"
    }

    $functionNames = @(
        'Assert-ProvisioningCommandResult', 'Get-OfflineK2sDebPackagesPath', 'Get-ContainerdArtifactsPath',
        'Get-ContainerdArtifactsFromInternet', 'Install-ContainerdArtifacts', 'Get-KubernetesImages', 'Get-FlannelImages',
        'Get-ClusterIPWebhookImages', 'Add-ContainerdRegistryMirrors', 'Add-ContainerdRuntimeToKubeNode', 'Invoke-CmdOnVmWithSSHPwd',
        'Assert-ContainerdArtifactsComplete'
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

    Import-Module "$PSScriptRoot\..\runtime\container-runtime.module.psm1" -Force

    function Get-IsValidIPv4Address { param($Address) $true }
    function Write-Log { param([Parameter(ValueFromPipeline)]$Message) process {} }
    function Invoke-CmdOnControlPlaneViaUserAndPwd { param($CmdToExecute, $RemoteUser, $RemoteUserPwd, [switch]$IgnoreErrors, $RepairCmd, $Retries) }
    function Invoke-CmdOnVmViaSSHKey { param($CmdToExecute, $UserName, $IpAddress, [switch]$IgnoreErrors, $Retries, $ExecutionTimeoutSeconds) }
    function Invoke-RemoteScript { param($LocalScriptPath, $UserName, $IpAddress, $UserPwd, [string[]]$Arguments, [switch]$CleanupAfterExecution, $Retries) }
    function Get-LinuxScriptPath { param($InstalledDistribution) "C:\k2s\cfg\nodeextension\$InstalledDistribution\scripts" }
    function Get-KubenodeNoProxy { 'localhost,.svc' }
    function Get-RegistryToken { 'secret-registry-token' }
    function Get-MirrorRegistries { @() }
    function ConvertFrom-HostsTomlCommand {
        param([string] $Command)
        if ($Command -notmatch "^echo '([^']+)' \| base64 -d") { throw "Not a hosts.toml command: $Command" }
        [System.Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($Matches[1]))
    }

    $offlineK2sDebPackagesDirectory = 'apt-offline-k2s'
    $containerdArtifactsDirectory = 'containerd'
    $controlPlaneUserName = 'remote'
    $node = @{ UserName = 'image-user'; UserPwd = 'image-password'; IpAddress = '172.19.1.100' }
    $containerdSocket = 'unix:///run/containerd/containerd.sock'
}

Describe 'Assert-ContainerdArtifactsComplete' -Tag 'unit', 'ci', 'container-runtime' {
    BeforeAll {
        function New-ArtifactSet {
            param([string[]] $Names)
            $dir = Join-Path $TestDrive ([guid]::NewGuid().ToString('N'))
            New-Item -ItemType Directory -Path $dir | Out-Null
            $lines = foreach ($name in $Names) {
                $file = Join-Path $dir $name
                [System.IO.File]::WriteAllText($file, "artifact $name")
                '{0}  {1}' -f (Get-FileHash -LiteralPath $file -Algorithm SHA256).Hash.ToLowerInvariant(), $name
            }
            [System.IO.File]::WriteAllText((Join-Path $dir 'SHA256SUMS'), (($lines -join "`n") + "`n"))
            $dir
        }
        $artifacts = @('containerd-2.4.3-linux-amd64.tar.gz', 'runc.amd64', 'nerdctl-2.4.2-linux-amd64.tar.gz', 'buildkit-v0.35.1.linux-amd64.tar.gz')
    }

    It 'accepts the four artifacts matching their checksums' {
        { Assert-ContainerdArtifactsComplete -Path (New-ArtifactSet $artifacts) } | Should -Not -Throw
    }

    It 'rejects a tampered artifact' {
        $dir = New-ArtifactSet $artifacts
        [System.IO.File]::WriteAllText((Join-Path $dir 'runc.amd64'), 'tampered')
        { Assert-ContainerdArtifactsComplete -Path $dir } | Should -Throw '*Checksum mismatch*runc.amd64*'
    }

    It 'rejects a missing artifact' {
        $dir = New-ArtifactSet $artifacts
        Remove-Item (Join-Path $dir 'nerdctl-2.4.2-linux-amd64.tar.gz')
        { Assert-ContainerdArtifactsComplete -Path $dir } | Should -Throw '*Artifact not found*nerdctl*'
    }

    It 'rejects a checksum file not listing all four artifacts' {
        { Assert-ContainerdArtifactsComplete -Path (New-ArtifactSet $artifacts[0..2]) } | Should -Throw '*instead of 4*'
    }

    It 'rejects a directory without checksum file' {
        { Assert-ContainerdArtifactsComplete -Path $TestDrive } | Should -Throw '*Checksum file not found*'
    }
}

Describe 'containerd runtime of the Linux node image' -Tag 'unit', 'ci', 'container-runtime' {
    BeforeEach {
        $script:commands = [System.Collections.Generic.List[string]]::new()
        Mock Invoke-CmdOnControlPlaneViaUserAndPwd {
            $script:commands.Add($CmdToExecute)
            [pscustomobject]@{ Success = $true; Output = 'ok' }
        }
    }

    Context 'artifacts' {
        BeforeEach {
            Mock Invoke-RemoteScript {}
        }

        It 'downloads the artifacts into the offline package directory of the node' {
            $artifactsPath = Get-ContainerdArtifactsPath -UserName 'remote'
            Get-ContainerdArtifactsFromInternet @node -Proxy 'http://proxy:8181' -TargetPath $artifactsPath

            $artifactsPath | Should -BeExactly '/home/remote/apt-offline-k2s/containerd'
            Should -Invoke Invoke-RemoteScript -Times 1 -Exactly -ParameterFilter {
                $LocalScriptPath -eq 'C:\k2s\cfg\nodeextension\debian13\scripts\download-containerd-artifacts.sh' -and
                ($Arguments -join '|') -eq '/home/remote/apt-offline-k2s/containerd|http://proxy:8181' -and
                $UserPwd -eq 'image-password'
            }
        }

        It 'installs the artifacts without handing the registry credential to the script' {
            Install-ContainerdArtifacts @node -Proxy 'http://proxy:8181' -SourcePath '/home/remote/apt-offline-k2s/containerd' -InstalledDistribution 'debian12'

            Should -Invoke Invoke-RemoteScript -Times 1 -Exactly -ParameterFilter {
                $LocalScriptPath -eq 'C:\k2s\cfg\nodeextension\debian12\scripts\install-containerd-artifacts.sh' -and
                ($Arguments -join '|') -eq '/home/remote/apt-offline-k2s/containerd|http://proxy:8181|localhost,.svc'
            }
            Should -Invoke Invoke-RemoteScript -Times 0 -Exactly -ParameterFilter { ($Arguments -join '|') -match 'secret-registry-token' }
        }
    }

    Context 'registry mirrors' {
        It 'maps each registry to its mirror and falls back to the registry without a dedicated server' {
            Mock Get-MirrorRegistries {
                @(
                    [pscustomobject]@{ registry = 'docker.io'; server = 'registry-1.docker.io'; mirror = 'mirror.example' },
                    [pscustomobject]@{ registry = 'ghcr.io'; mirror = 'mirror.example' }
                )
            }

            Add-ContainerdRegistryMirrors @node

            # per registry: the hosts.toml of containerd, then the BuildKit entries of the registry and of its mirror
            $script:commands.Count | Should -Be 14
            $script:commands[0] | Should -BeExactly 'sudo mkdir -p /etc/containerd/certs.d/docker.io'
            $script:commands[1] | Should -BeLike '* | sudo tee /etc/containerd/certs.d/docker.io/hosts.toml > /dev/null'
            $dockerHosts = ConvertFrom-HostsTomlCommand $script:commands[1]
            $dockerHosts | Should -Match '(?m)^server = "https://registry-1\.docker\.io"$'
            $dockerHosts.IndexOf('[host."https://mirror.example"]') | Should -BeLessThan $dockerHosts.IndexOf('[host."https://registry-1.docker.io"]')
            @($script:commands[2..6]) | Should -Be @(Get-BuildKitRegistryConfigCommands -Registry 'docker.io' -Mirror 'mirror.example' -SkipVerify)
            $script:commands[7] | Should -BeExactly 'sudo mkdir -p /etc/containerd/certs.d/ghcr.io'
            ConvertFrom-HostsTomlCommand $script:commands[8] | Should -Match '(?m)^server = "https://ghcr\.io"$'
        }

        It 'configures nothing when no mirror registries are configured' {
            Add-ContainerdRegistryMirrors @node

            $script:commands.Count | Should -Be 0
        }

        It 'reaches a worker node with the SSH key when no password is given' {
            Mock Get-MirrorRegistries { @([pscustomobject]@{ registry = 'docker.io'; mirror = 'mirror.example' }) }
            Mock Invoke-CmdOnVmViaSSHKey {
                $script:commands.Add("key:$UserName@${IpAddress}:$CmdToExecute")
                [pscustomobject]@{ Success = $true; Output = 'ok' }
            }

            Add-ContainerdRegistryMirrors -UserName 'worker' -IpAddress '172.19.1.110'

            $script:commands.Count | Should -Be 7
            $script:commands[0] | Should -BeExactly 'key:worker@172.19.1.110:sudo mkdir -p /etc/containerd/certs.d/docker.io'
            Should -Invoke Invoke-CmdOnControlPlaneViaUserAndPwd -Times 0 -Exactly
        }

        It 'fails when a mirror cannot be configured' {
            Mock Get-MirrorRegistries { @([pscustomobject]@{ registry = 'docker.io'; mirror = 'mirror.example' }) }
            Mock Invoke-CmdOnControlPlaneViaUserAndPwd { [pscustomobject]@{ Success = $false; Output = 'read-only file system' } }

            { Add-ContainerdRegistryMirrors @node } | Should -Throw '*Remote provisioning command failed*'
        }
    }

    Context 'system images' {
        BeforeEach {
            $script:events = [System.Collections.Generic.List[string]]::new()
            Mock Get-ContainerdArtifactsFromInternet { $script:events.Add("download:$TargetPath") }
            Mock Install-ContainerdArtifacts { $script:events.Add("install:$SourcePath") }
            Mock Add-ContainerdRegistryMirrors { $script:events.Add("mirrors:$($script:commands.Count)") }
        }

        It 'installs containerd, pulls every system image into its store and stops it again' {
            Add-ContainerdRuntimeToKubeNode @node -K8sVersion 'v1.37.2' -Proxy 'http://proxy:8181'

            # the runtime is installed and its mirrors are configured before the first remote command
            ($script:events -join ',') | Should -BeExactly 'download:/home/remote/apt-offline-k2s/containerd,install:/home/remote/apt-offline-k2s/containerd,mirrors:0'
            Should -Invoke Get-ContainerdArtifactsFromInternet -Times 1 -Exactly -ParameterFilter { $Proxy -eq 'http://proxy:8181' }
            Should -Invoke Install-ContainerdArtifacts -Times 1 -Exactly -ParameterFilter { $Proxy -eq 'http://proxy:8181' }

            $script:commands[0] | Should -BeLike 'if ! sudo systemctl start containerd; then *journalctl -u containerd*; exit 1; fi'
            $script:commands[1] | Should -BeExactly (Get-LinuxContainerRuntimeReadinessCommand -Runtime 'containerd')
            $script:commands[2] | Should -BeExactly "sudo kubeadm config images pull --kubernetes-version v1.37.2 --cri-socket $containerdSocket"
            $pulls = @($script:commands | Where-Object { $_ -like 'sudo crictl * pull *' })
            $pulls.Count | Should -Be 3
            $pulls | ForEach-Object { $_ | Should -BeLike "sudo crictl --runtime-endpoint $containerdSocket pull *" }
            @($pulls | Where-Object { $_ -like '*flannel*' }).Count | Should -Be 2
            @($pulls | Where-Object { $_ -like '*clusterip-webhook*' }).Count | Should -Be 1
            # the content that the pulls left out is fetched through the proxy, before containerd stops
            $script:commands[-2] | Should -BeExactly (Get-ContainerdImageContentCompletionCommand -EnvironmentPrefix 'HTTP_PROXY=http://proxy:8181 HTTPS_PROXY=http://proxy:8181 NO_PROXY=localhost,.svc ')
            $script:commands[-1] | Should -BeExactly 'sudo systemctl stop containerd'
        }

        It 'leaves containerd disabled and CRI-O untouched' {
            Add-ContainerdRuntimeToKubeNode @node -K8sVersion 'v1.37.2'

            @($script:commands | Where-Object { $_ -match 'systemctl (enable|restart)' -or $_ -match 'crio' }).Count | Should -Be 0
        }

        It 'aborts the image build when <FailurePattern> fails' -ForEach @(
            @{ FailurePattern = 'systemctl start containerd' }
            @{ FailurePattern = 'kubeadm config images pull' }
            @{ FailurePattern = 'clusterip-webhook' }
            @{ FailurePattern = '[ImageContent]' }
        ) {
            Mock Invoke-CmdOnControlPlaneViaUserAndPwd {
                $script:commands.Add($CmdToExecute)
                [pscustomobject]@{ Success = (!$CmdToExecute.Contains($FailurePattern)); Output = 'remote result' }
            }

            { Add-ContainerdRuntimeToKubeNode @node -K8sVersion 'v1.37.2' } | Should -Throw '*Remote provisioning command failed*'
            $script:commands[-1].Contains($FailurePattern) | Should -BeTrue
        }

        It 'keeps the runtime detection of the node for callers that name no socket' {
            Get-KubernetesImages @node -K8sVersion 'v1.37.2'
            Get-FlannelImages @node
            Get-ClusterIPWebhookImages @node

            $script:commands[0] | Should -BeExactly 'sudo kubeadm config images pull --kubernetes-version v1.37.2'
            $script:commands | Select-Object -Skip 1 | ForEach-Object { $_ | Should -BeLike 'sudo crictl pull *' }
        }
    }
}
