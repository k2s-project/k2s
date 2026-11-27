# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

BeforeAll {
    $modulePath = Join-Path $PSScriptRoot 'image.module.psm1'
    $tokens = $null
    $parseErrors = $null
    $ast = [System.Management.Automation.Language.Parser]::ParseFile($modulePath, [ref]$tokens, [ref]$parseErrors)
    if ($parseErrors.Count -gt 0) {
        throw "Failed to parse '$modulePath': $($parseErrors[0].Message)"
    }

    $classAst = $ast.Find({
            param($node)
            $node -is [System.Management.Automation.Language.TypeDefinitionAst] -and $node.Name -eq 'ContainerImage'
        }, $true)
    if ($null -eq $classAst) {
        throw "Class 'ContainerImage' not found in '$modulePath'"
    }
    # the class and the functions using it are loaded as one script, so the functions know the class
    $definitions = @($classAst.Extent.Text)
    foreach ($name in @('Convert-ImageCommandOutputToLines', 'Get-ContainerImagesOnLinuxNode', 'Remove-ImageOnLinuxViaSSH')) {
        $functionAst = $ast.Find({
                param($node)
                $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -eq $name
            }, $true)
        if ($null -eq $functionAst) {
            throw "Function '$name' not found in '$modulePath'"
        }
        $definitions += $functionAst.Extent.Text
    }
    . ([scriptblock]::Create($definitions -join "`n"))

    Import-Module "$PSScriptRoot\..\..\..\node\k2s.node.module\linuxnode\runtime\container-runtime.module.psm1" -Force

    function Write-Log { param([Parameter(ValueFromPipeline)]$Message, [switch]$Console) process {} }
    function Get-SetupConfigFilePath { 'setup.json' }
    function Get-ConfigValue { param($Path, $Key) 'kubemaster' }
    function Get-KubernetesImagesFromJson { @() }
    function Get-ConfigLinuxContainerRuntime { 'crio' }
    function Get-DefaultUserNameControlPlane { 'remote' }
    function Invoke-CmdOnControlPlaneViaSSHKey { param([Parameter(Position = 0)]$CmdToExecute, [switch]$NoLog, [switch]$IgnoreErrors) }
    function Invoke-CmdOnVmViaSSHKey { param($CmdToExecute, $IpAddress, $UserName, [switch]$NoLog, [switch]$IgnoreErrors) }
    function Invoke-ImageFilteringAndDeduplication { param($ContainerImages, $ExcludeAddonImages, $NodeType) $ContainerImages }
}

Describe 'Get-ContainerImagesOnLinuxNode' -Tag 'unit', 'ci', 'image', 'container-runtime' {
    BeforeEach {
        $script:commands = [System.Collections.Generic.List[string]]::new()
        $script:imageList = @()
        Mock Invoke-CmdOnControlPlaneViaSSHKey {
            $script:commands.Add($CmdToExecute)
            [pscustomobject]@{ Success = $true; Output = $script:imageList }
        }
    }

    It 'reads the images of a containerd node through crictl, whose size is one word' {
        Mock Get-ConfigLinuxContainerRuntime { 'containerd' }
        $script:imageList = @(
            'IMAGE                     TAG       IMAGE ID        SIZE',
            'docker.io/library/nginx   1.29      0123456789abc   72.4MB',
            'registry.k8s.io/pause     3.10      873ed75102791   320kB'
        )

        $images = @(Get-ContainerImagesOnLinuxNode -IncludeK8sImages $true)

        @($script:commands) | Should -Be @('sudo crictl images 2>/dev/null')
        $images.Count | Should -Be 2
        $images[0].Repository | Should -BeExactly 'docker.io/library/nginx'
        $images[0].Tag | Should -BeExactly '1.29'
        $images[0].ImageId | Should -BeExactly '0123456789abc'
        $images[0].Size | Should -BeExactly '72.4MB'
        $images[0].Node | Should -BeExactly 'kubemaster'
        $images[1].Size | Should -BeExactly '320kB'
    }

    It 'keeps reading the images of a CRI-O node through Buildah, whose size is two words' {
        $script:imageList = @(
            'REPOSITORY                TAG    IMAGE ID       CREATED       SIZE',
            'docker.io/library/nginx   1.29   0123456789ab   2 weeks ago   197 MB'
        )

        $images = @(Get-ContainerImagesOnLinuxNode -IncludeK8sImages $true)

        @($script:commands) | Should -Be @('sudo buildah images')
        $images.Count | Should -Be 1
        $images[0].ImageId | Should -BeExactly '0123456789ab'
        $images[0].Size | Should -BeExactly '197MB'
    }
}

Describe 'Remove-ImageOnLinuxViaSSH' -Tag 'unit', 'ci', 'image', 'container-runtime' {
    BeforeEach {
        $script:commands = [System.Collections.Generic.List[string]]::new()
        $script:removalSucceeds = $true
        Mock Invoke-CmdOnControlPlaneViaSSHKey {
            $script:commands.Add($CmdToExecute)
            $success = $script:removalSucceeds -or $CmdToExecute -notlike '* rmi *'
            [pscustomobject]@{ Success = $success; Output = 'remote result' }
        }
    }

    It 'removes a name of an image of a containerd node with the command that leaves the image its other names' {
        Mock Get-ConfigLinuxContainerRuntime { 'containerd' }

        Remove-ImageOnLinuxViaSSH -ImageId '0123456789abc' -ImageReference 'docker.io/library/nginx:1.29' -NodeName 'kubemaster' -IsControlPlane | Out-Null

        @($script:commands) | Should -Be @(Get-ContainerdImageRemovalCommand -ImageId '0123456789abc' -Image 'docker.io/library/nginx:1.29')
    }

    It 'removes an image of a containerd node with all its names when it is selected by its ID' {
        Mock Get-ConfigLinuxContainerRuntime { 'containerd' }

        Remove-ImageOnLinuxViaSSH -ImageId '0123456789abc' -ImageReference 'docker.io/library/nginx:1.29' -NodeName 'kubemaster' -ById -IsControlPlane | Out-Null

        @($script:commands) | Should -Be @("sudo crictl rmi '0123456789abc' 2>&1")
    }

    It 'does not retry a name of a containerd node by ID, which would remove the other names of the image' {
        Mock Get-ConfigLinuxContainerRuntime { 'containerd' }
        $script:removalSucceeds = $false

        $result = Remove-ImageOnLinuxViaSSH -ImageId '0123456789abc' -ImageReference 'docker.io/library/nginx:1.29' -NodeName 'kubemaster' -IsControlPlane

        $script:commands.Count | Should -Be 1
        $result | Should -Match '^__K2S_IMAGE_DELETE_FAILED__'
        $result | Should -Match 'remote result'
    }

    It 'keeps removing an image of a CRI-O node through Buildah first' {
        Remove-ImageOnLinuxViaSSH -ImageId '0123456789ab' -ImageReference 'docker.io/library/nginx:1.29' -NodeName 'kubemaster' -IsControlPlane | Out-Null

        @($script:commands) | Should -Be @('command -v buildah >/dev/null 2>&1', "sudo buildah rmi 'docker.io/library/nginx:1.29' 2>&1")
    }

    It 'stops only the pods that use the image when the removal is forced' {
        Mock Start-Sleep {}
        # the node answers with an empty text for a pod that has no container of the image
        Mock Invoke-CmdOnControlPlaneViaSSHKey {
            $script:commands.Add($CmdToExecute)
            $output = switch -Wildcard ($CmdToExecute) {
                'sudo crictl pods -q*' { @('pod-with-image', 'pod-without-image'); break }
                '*crictl ps -a -q -p pod-with-image *' { 'container-of-image'; break }
                '*crictl ps -a -q*' { ''; break }
                default { 'remote result' }
            }
            [pscustomobject]@{ Success = $true; Output = $output }
        }

        Remove-ImageOnLinuxViaSSH -ImageId '0123456789ab' -ImageReference '0123456789ab' -NodeName 'kubemaster' -Force -IsControlPlane | Out-Null

        @($script:commands | Where-Object { $_ -match 'crictl (stopp|rmp) ' }) |
            Should -Be @('sudo crictl stopp pod-with-image 2>/dev/null', 'sudo crictl rmp pod-with-image 2>/dev/null')
    }
}
