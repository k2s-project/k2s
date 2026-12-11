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
        'Assert-ProvisioningCommandResult', 'Invoke-CmdOnVmWithSSHPwd', 'Set-LinuxContainerRuntimeOnKubenode', 'Assert-NoForeignContainerdOnLinuxNode',
        'Disable-LinuxContainerRuntimesOnKubenode', 'Add-ContainerdArtifactsToRemoteComputer', 'Set-UpMasterNode',
        'Set-ProxySettingsOnKubenode', 'Remove-ProxySettingsOnKubenode', 'Set-ProxySettingsForContainerRuntime',
        'Copy-KubernetesImagesFromControlPlaneToRemoteComputer', 'Remove-KubernetesArtifacts'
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

    $runtimeModuleName = (Import-Module "$PSScriptRoot\..\runtime\container-runtime.module.psm1" -PassThru -Force).Name
    # A generated node command runs in the Bash of Git for Windows; without it the test fails instead of being skipped.
    $bashPath = $null
    foreach ($gitCommand in @(Get-Command git.exe -CommandType Application -ErrorAction Stop)) {
        $gitDirectory = Split-Path $gitCommand.Source -Parent
        while ($gitDirectory -and -not $bashPath) {
            $candidate = Join-Path $gitDirectory 'bin\bash.exe'
            if (Test-Path -LiteralPath $candidate -PathType Leaf) {
                $bashPath = $candidate
            }
            $gitDirectory = Split-Path $gitDirectory -Parent
        }
        if ($bashPath) { break }
    }
    if (-not $bashPath) {
        throw 'Git for Windows Bash is required to run the generated node command.'
    }

    function Get-IsValidIPv4Address { param($Address) $true }
    function Write-Log { param([Parameter(ValueFromPipeline)]$Message, [switch]$Console) process {} }
    function Get-ConfigLinuxContainerRuntime { 'crio' }
    function Invoke-CmdOnControlPlaneViaUserAndPwd { param($CmdToExecute, $RemoteUser, $RemoteUserPwd, [switch]$IgnoreErrors, $RepairCmd, $Retries, $Timeout) }
    function Invoke-CmdOnVmViaSSHKey { param([Parameter(Position = 0)]$CmdToExecute, $UserName, $IpAddress, [switch]$IgnoreErrors, $Retries, $Timeout, $RepairCmd, $ExecutionTimeoutSeconds) }
    function Copy-ToRemoteComputerViaSshKey { param($Source, $Target, $UserName, $IpAddress) }
    function Get-ContainerdArtifactsFromInternet { param($UserName, $UserPwd, $IpAddress, $Proxy, $TargetPath, $InstalledDistribution) }
    function Set-K2sLinuxKubeletOverride { param($EffectiveInstallConfigPath, $UserName, $UserPwd, $IpAddress) }
    function Add-FlannelPluginToMasterNode { param($IpAddress, $UserName, $UserPwd, $PodNetworkCIDR) }
    function Get-AssignedPodNetworkCIDR { param($NodeName, $UserName, $UserPwd, $IpAddress) [pscustomobject]@{ Success = $true; PodNetworkCIDR = '172.20.0.0/24' } }
    function Deploy-ClusterIPWebhook { param($IpAddress, $UserName, $UserPwd, $ExecuteRemoteCommand) }
    function Set-ProxySettingsForApt { param($ProxySettings, $IpAddress, $UserName, $UserPwd, $CommandExecutionTimeoutSeconds) }
    function Set-ProxySettingsForContainers { param($ProxySettings, $IpAddress, $UserName, $UserPwd, $CommandExecutionTimeoutSeconds) }
    function Get-DirectoryOfKubenodeImagesOnWindowsHost { param($Architecture) 'C:\linuxnode\images' }
    function Copy-KubernetesImagesFromControlPlaneNodeToWindowsHost { param($TargetPath) }

    $containerdArtifactsDirectory = 'containerd'
    $kubernetesVersion = 'v1.37.2'
    $node = @{ UserName = 'remote'; IpAddress = '172.19.1.100' }
    $sockets = @{ containerd = 'unix:///run/containerd/containerd.sock'; crio = 'unix:///run/crio/crio.sock' }
}

Describe 'Container runtime of a Linux node' -Tag 'unit', 'ci', 'container-runtime' {
    BeforeEach {
        $script:commands = [System.Collections.Generic.List[string]]::new()
        $script:failurePattern = ''
        $script:runtimeProbeAnswer = 'installed'
        Mock Invoke-CmdOnVmViaSSHKey {
            $script:commands.Add($CmdToExecute)
            $output = if ($CmdToExecute -like 'systemctl cat *') { $script:runtimeProbeAnswer } else { 'remote result' }
            [pscustomobject]@{ Success = (!$script:failurePattern -or $CmdToExecute -notlike $script:failurePattern); Output = $output }
        }
        Mock Invoke-CmdOnControlPlaneViaUserAndPwd {
            $script:commands.Add("password:$CmdToExecute")
            [pscustomobject]@{ Success = $true; Output = 'remote result' }
        }
    }

    Context 'selection' {
        It 'makes <Runtime> the only active runtime of the node' -ForEach @(
            @{ Runtime = 'containerd' }
            @{ Runtime = 'crio' }
        ) {
            Set-LinuxContainerRuntimeOnKubenode @node -Runtime $Runtime

            $script:commands[0] | Should -BeExactly "systemctl cat $Runtime.service >/dev/null 2>&1 && echo installed || echo missing"
            $script:commands | Select-Object -Skip 1 | Should -Be (Get-LinuxContainerRuntimeSelectionCommands -Runtime $Runtime)
        }

        It 'selects the runtime of the cluster when no runtime is named' {
            Mock Get-ConfigLinuxContainerRuntime { 'containerd' }

            Set-LinuxContainerRuntimeOnKubenode @node

            $script:commands[0] | Should -BeLike 'systemctl cat containerd.service *'
        }

        It 'names the way out when the node image has no such runtime' {
            $script:runtimeProbeAnswer = 'missing'

            { Set-LinuxContainerRuntimeOnKubenode @node -Runtime 'containerd' } |
                Should -Throw "*'containerd' is not installed on node 172.19.1.100*k2s uninstall*--force-online-installation*--linux-runtime crio*"
            $script:commands.Count | Should -Be 1
        }

        It 'does not take a failed connection for a missing runtime' {
            $script:failurePattern = 'systemctl cat*'

            { Set-LinuxContainerRuntimeOnKubenode @node -Runtime 'containerd' } | Should -Throw '*could not be asked for the container runtime*'
            $script:commands.Count | Should -Be 1
        }

        It 'stops at the first step that fails' {
            $script:failurePattern = '*systemctl enable --now containerd*'

            { Set-LinuxContainerRuntimeOnKubenode @node -Runtime 'containerd' } | Should -Throw '*Remote provisioning command failed*'
            $script:commands[-1] | Should -BeLike $script:failurePattern
        }

        It 'leaves no runtime enabled in a node image' {
            Disable-LinuxContainerRuntimesOnKubenode @node -UserPwd 'image-password'

            $expected = @(Get-LinuxContainerRuntimeDisableCommands -Runtime 'containerd') + @(Get-LinuxContainerRuntimeDisableCommands -Runtime 'crio')
            $script:commands | Should -Be @($expected | ForEach-Object { "password:$_" })
        }
    }

    Context 'kubeadm' {
        It 'names the socket of <Configured> in every kubeadm call of the control plane setup' -ForEach @(
            @{ Configured = 'containerd' }
            @{ Configured = 'crio' }
        ) {
            Mock -ModuleName $runtimeModuleName Get-ConfigLinuxContainerRuntime { $Configured }
            $script:repairCommands = [System.Collections.Generic.List[string]]::new()
            Mock Invoke-CmdOnVmViaSSHKey {
                $script:commands.Add($CmdToExecute)
                if ($RepairCmd) { $script:repairCommands.Add($RepairCmd) }
                [pscustomobject]@{ Success = $true; Output = '' }
            }
            $socket = $sockets[$Configured]

            Set-UpMasterNode @node -NodeName 'kubemaster' -K8sVersion 'v1.37.2' -ClusterCIDR '172.20.0.0/16' -ClusterCIDR_Services '172.21.0.0/16' `
                -KubeDnsServiceIP '172.21.0.10' -IP_NextHop '172.19.1.1' -NetworkInterfaceName 'eth0' -Hook {} -ClusterName 'k2s-cluster' `
                -ForceOnlineInstallation -EffectiveInstallConfigPath 'C:\k2s\effective-install-config.json'

            $script:commands[0] | Should -BeExactly "sudo systemctl start $Configured"
            $script:commands | Should -Contain "sudo kubeadm config images pull --kubernetes-version v1.37.2 --cri-socket $socket"
            $initConfigCommand = $script:commands | Where-Object { $_ -like '*| sudo tee ~/tmp/kubeadm-init/kubeadm-init.yaml' }
            $initConfiguration = ($initConfigCommand -split '(?m)^---\r?$')[0]
            $initConfiguration | Should -Match '(?m)^kind: InitConfiguration\r?$'
            $initConfiguration | Should -Match "(?m)^  criSocket: `"$([regex]::Escape($socket))`"\r?$"
            $script:repairCommands | Should -Be "sudo kubeadm reset --force --cri-socket $socket"
            @($script:commands | Where-Object { $_ -match 'kubeadm (reset|config images pull)' -and $_ -notmatch '--cri-socket' }).Count | Should -Be 0
        }
    }

    Context 'proxy' {
        It 'configures the proxy for containerd and BuildKit on a containerd cluster' {
            Mock -ModuleName $runtimeModuleName Get-ConfigLinuxContainerRuntime { 'containerd' }

            Set-ProxySettingsForContainerRuntime -ProxySettings 'http://172.19.1.1:8181' @node

            $script:commands.Count | Should -Be 16
            foreach ($service in @('containerd', 'buildkit')) {
                $script:commands | Should -Contain "echo [Service] | sudo tee /etc/systemd/system/$service.service.d/http-proxy.conf"
                $script:commands | Should -Contain "echo Environment=\'HTTPS_PROXY=http://172.19.1.1:8181\' | sudo tee -a /etc/systemd/system/$service.service.d/http-proxy.conf"
            }
            @($script:commands | Where-Object { $_ -match 'crio' }).Count | Should -Be 0
        }

        It 'keeps the proxy commands of a CRI-O cluster as they were' {
            Mock -ModuleName $runtimeModuleName Get-ConfigLinuxContainerRuntime { 'crio' }

            Set-ProxySettingsForContainerRuntime -ProxySettings 'http://172.19.1.1:8181' @node

            $dropIn = '/etc/systemd/system/crio.service.d/http-proxy.conf'
            $script:commands | Should -Be @(
                'sudo mkdir -p /etc/systemd/system/crio.service.d',
                "sudo touch $dropIn",
                "echo [Service] | sudo tee $dropIn",
                "echo Environment=\'HTTP_PROXY=http://172.19.1.1:8181\' | sudo tee -a $dropIn",
                "echo Environment=\'HTTPS_PROXY=http://172.19.1.1:8181\' | sudo tee -a $dropIn",
                "echo Environment=\'http_proxy=http://172.19.1.1:8181\' | sudo tee -a $dropIn",
                "echo Environment=\'https_proxy=http://172.19.1.1:8181\' | sudo tee -a $dropIn",
                "echo Environment=\'no_proxy=.local\' | sudo tee -a $dropIn"
            )
        }

        It 'restarts the runtime of the cluster after the proxy was set' {
            Mock -ModuleName $runtimeModuleName Get-ConfigLinuxContainerRuntime { 'containerd' }
            Mock Set-ProxySettingsForContainerRuntime {}

            Set-ProxySettingsOnKubenode -ProxySettings 'http://172.19.1.1:8181' @node

            $script:commands | Should -Be @('sudo systemctl daemon-reload', 'sudo systemctl restart containerd')
        }

        It 'removes the proxy of both runtimes, whichever the cluster uses' {
            Set-ProxySettingsForContainerRuntime -ProxySettings '' @node

            $script:commands | Should -Be 'sudo rm -f /etc/systemd/system/containerd.service.d/http-proxy.conf /etc/systemd/system/buildkit.service.d/http-proxy.conf /etc/systemd/system/crio.service.d/http-proxy.conf'
        }

        It 'restarts only a running runtime after the proxy was removed' {
            Mock Set-ProxySettingsForContainerRuntime {}

            Remove-ProxySettingsOnKubenode @node

            $script:commands[0] | Should -BeExactly 'sudo systemctl daemon-reload'
            # stand-ins: only crio is running
            $standIns = 'systemctl() { echo systemctl $*; [ $1 != is-active ] || [ $3 = crio ]; }; sudo() { $@; }'
            $calls = @(& $bashPath -c "$standIns; $($script:commands[1])")
            $LASTEXITCODE | Should -Be 0
            $calls | Should -Be @('systemctl is-active --quiet containerd', 'systemctl is-active --quiet crio', 'systemctl restart crio')
        }
    }

    Context 'worker node of a containerd cluster' {
        BeforeEach {
            Mock Get-ConfigLinuxContainerRuntime { 'containerd' }
            Mock -ModuleName $runtimeModuleName Get-ConfigLinuxContainerRuntime { 'containerd' }
            Mock Copy-ToRemoteComputerViaSshKey {}
            Mock Get-ContainerdArtifactsFromInternet {}

            $script:cachePath = Join-Path $TestDrive ([guid]::NewGuid().ToString())
            $artifactsPath = Join-Path $script:cachePath 'containerd'
            New-Item -Path $artifactsPath -ItemType Directory -Force | Out-Null
            foreach ($file in @('SHA256SUMS', 'containerd-2.4.3-linux-amd64.tar.gz', 'runc.amd64')) {
                Set-Content -Path (Join-Path $artifactsPath $file) -Value 'x'
            }
            $script:workerArtifacts = @{ SourcePath = $script:cachePath; TargetPath = '/home/worker/apt-offline-k2s/containerd'; InstalledDistribution = 'debian12' }
        }

        It 'copies the cached artifacts that fit the architecture of the node' {
            Add-ContainerdArtifactsToRemoteComputer @node @script:workerArtifacts -Architecture 'amd64'

            $script:commands | Should -Be 'sudo rm -rf /home/worker/apt-offline-k2s/containerd; sudo mkdir -p /home/worker/apt-offline-k2s/containerd; sudo chown remote /home/worker/apt-offline-k2s/containerd'
            Should -Invoke Copy-ToRemoteComputerViaSshKey -Times 3 -Exactly -ParameterFilter { $Target -eq '/home/worker/apt-offline-k2s/containerd' }
            Should -Invoke Get-ContainerdArtifactsFromInternet -Times 0 -Exactly
        }

        It 'lets a node of another architecture download its artifacts' {
            Add-ContainerdArtifactsToRemoteComputer @node @script:workerArtifacts -Architecture 'arm64' -Proxy 'http://172.19.1.1:8181'

            Should -Invoke Copy-ToRemoteComputerViaSshKey -Times 0 -Exactly
            Should -Invoke Get-ContainerdArtifactsFromInternet -Times 1 -Exactly -ParameterFilter {
                $TargetPath -eq '/home/worker/apt-offline-k2s/containerd' -and $InstalledDistribution -eq 'debian12' -and $Proxy -eq 'http://172.19.1.1:8181'
            }
        }

        It 'does not go online when a node package lacks the artifacts' {
            { Add-ContainerdArtifactsToRemoteComputer @node @script:workerArtifacts -Architecture 'arm64' -UseNodePackageArtifacts } |
                Should -Throw '*Node package containerd artifacts are missing*'

            Should -Invoke Get-ContainerdArtifactsFromInternet -Times 0 -Exactly
        }

        It 'loads the images of a node package into the image store of containerd' {
            Mock Get-ChildItem { @([pscustomobject]@{ FullName = 'C:\linuxnode\images\pause.tar' }) }

            Copy-KubernetesImagesFromControlPlaneToRemoteComputer @node -UseNodePackageArtifacts

            $script:commands | Should -Be @('sudo ctr -n k8s.io images import --local --sync-fs /tmp/import.tar 2>&1 && sudo sync', 'cd /tmp && sudo rm -rf import.tar')
        }

        It 'fails when an image of a node package cannot be loaded, after its archive was removed from the node' {
            Mock Get-ChildItem { @([pscustomobject]@{ FullName = 'C:\linuxnode\images\pause.tar' }) }
            $script:failurePattern = '*images import*'

            { Copy-KubernetesImagesFromControlPlaneToRemoteComputer @node -UseNodePackageArtifacts } | Should -Throw '*Remote provisioning command failed*'

            $script:commands[-1] | Should -BeExactly 'cd /tmp && sudo rm -rf import.tar'
        }

        It 'only logs a failed image import on a CRI-O cluster, as before' {
            Mock Get-ConfigLinuxContainerRuntime { 'crio' }
            Mock -ModuleName $runtimeModuleName Get-ConfigLinuxContainerRuntime { 'crio' }
            Mock Get-ChildItem { @([pscustomobject]@{ FullName = 'C:\linuxnode\images\pause.tar' }) }
            $script:failurePattern = '*buildah pull*'

            { Copy-KubernetesImagesFromControlPlaneToRemoteComputer @node -UseNodePackageArtifacts } | Should -Not -Throw

            $script:commands | Should -Be @('sudo buildah pull oci-archive:/tmp/import.tar 2>&1', 'cd /tmp && sudo rm -rf import.tar')
        }

        It 'refuses a node that has a containerd of its own, and a node that cannot be asked' {
            $script:nodeAnswer = 'foreign /usr/bin/containerd'
            Mock Invoke-CmdOnVmViaSSHKey { [pscustomobject]@{ Success = !$script:failurePattern; Output = $script:nodeAnswer } }

            { Assert-NoForeignContainerdOnLinuxNode @node } | Should -Throw "*has a containerd that K2s did not install ('/usr/bin/containerd')*"
            foreach ($answer in @('managed', 'none')) {
                $script:nodeAnswer = $answer
                { Assert-NoForeignContainerdOnLinuxNode @node } | Should -Not -Throw
            }
            $script:failurePattern = '*'
            { Assert-NoForeignContainerdOnLinuxNode @node } | Should -Throw '*could not be checked for a containerd of its own*'
        }

        It 'pulls the images of another architecture through containerd' {
            Copy-KubernetesImagesFromControlPlaneToRemoteComputer @node -Architecture 'arm64' -ControlPlaneArchitecture 'amd64'

            $script:commands.Count | Should -Be 3
            $script:commands[0] | Should -BeExactly "sudo kubeadm config images pull --cri-socket $($sockets.containerd) --kubernetes-version v1.37.2"
            $script:commands | Select-Object -Skip 1 | ForEach-Object { $_ | Should -BeLike "sudo crictl --runtime-endpoint $($sockets.containerd) pull docker.io/flannel/*" }
        }

        It 'removes the containerd that K2s installed when the node leaves the cluster' {
            Remove-KubernetesArtifacts @node

            $probeIndex = $script:commands.IndexOf((Get-ContainerdOwnershipProbeCommand))
            $removal = @(Get-ContainerdRemovalCommands)
            $probeIndex | Should -BeGreaterThan $script:commands.IndexOf('sudo systemctl disable crio')
            $script:commands.GetRange($probeIndex + 1, $removal.Count) | Should -Be $removal
            $script:commands.IndexOf('sudo systemctl daemon-reload') | Should -BeGreaterThan ($probeIndex + $removal.Count)
        }

        It 'keeps a containerd that came with the machine when the node leaves the cluster' {
            $script:failurePattern = '*Managed by K2s*'

            Remove-KubernetesArtifacts @node

            @($script:commands | Where-Object { $_ -match 'containerd|buildkit' -and $_ -notmatch 'Managed by K2s' }).Count | Should -Be 0
            $script:commands | Should -Contain 'sudo systemctl disable crio'
        }
    }
}
