# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

BeforeAll {
    $modulePath = Join-Path $PSScriptRoot 'Image-Common.module.psm1'
    $tokens = $null
    $parseErrors = $null
    $ast = [System.Management.Automation.Language.Parser]::ParseFile($modulePath, [ref]$tokens, [ref]$parseErrors)
    if ($parseErrors.Count -gt 0) {
        throw "Failed to parse '$modulePath': $($parseErrors[0].Message)"
    }

    $functionNames = @(
        'Test-ImageImportSuccess', 'ConvertTo-ContainerdImageName', 'Get-DockerArchiveTagReport', 'Write-DockerArchiveDuplicateTagWarning',
        'Invoke-LinuxNodeImageImport', 'Invoke-LinuxNodeContainerdImageImport', 'Test-ContainerdOciArchiveImport', 'Get-WindowsImageArchiveReport', 'Test-WindowsImageArchiveImport',
        'Get-ContainerdArchiveImageNames'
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

    Import-Module "$PSScriptRoot\..\..\..\..\modules\windows\node\k2s.node.module\linuxnode\runtime\container-runtime.module.psm1" -Force

    function Write-Log { param([Parameter(ValueFromPipeline)]$Messages, [switch]$Console, [switch]$Error) process {} }
    function Get-ConfigLinuxContainerRuntime { 'containerd' }
    function Get-DockerArchiveManifestInfo { param($ImagePath) }
    function Get-ImageArchiveIndex { param($ImagePath) }
    function Copy-ToControlPlaneViaSSHKey { param([Parameter(Position = 0)]$Source, [Parameter(Position = 1)]$Target) }
    function Copy-ToRemoteComputerViaSshKey { param($Source, $Target, $UserName, $IpAddress) }
    function Invoke-CmdOnControlPlaneViaSSHKey { param([Parameter(Position = 0)]$CmdToExecute, $Retries, $Timeout, [switch]$NoLog) }
    function Invoke-CmdOnVmViaSSHKey { param([Parameter(Position = 0)]$CmdToExecute, $IpAddress, $UserName, $Retries, $Timeout, [switch]$NoLog) }

    $archivePattern = '/var/tmp/k2s-image-import-[0-9a-f]{32}\.tar'
    $importCommand = 'sudo ctr -n k8s.io images import --local --sync-fs <archive> 2>&1 && sudo sync'
    $listCommand = 'sudo ctr -n k8s.io images ls -q'
    $cleanupCommand = 'sudo rm -f <archive>'
    $controlPlane = @{ Kind = 'ControlPlane'; Name = 'kubemaster' }
    $twoImages = @(
        [pscustomobject]@{ Config = 'a.json'; RepoTags = @('nginx:1.29'); Layers = @('a/layer.tar') }
        [pscustomobject]@{ Config = 'b.json'; RepoTags = @('example.local/app:1'); Layers = @('b/layer.tar') }
    )
}

Describe 'Image import on a Linux node with containerd' -Tag 'unit', 'ci', 'image', 'container-runtime' {
    BeforeEach {
        $script:commands = [System.Collections.Generic.List[string]]::new()
        $script:copyTargets = [System.Collections.Generic.List[string]]::new()
        $script:failingCommand = ''
        # image names of the node before and after the import
        $script:storeNamesBefore = @()
        $script:storeNames = @()
        $script:manifestInfo = [pscustomobject]@{ State = 'NotFound'; Entries = @(); Reason = '' }
        $script:archiveIndex = $null
        $script:logMessages = [System.Collections.Generic.List[string]]::new()

        Mock Write-Log { $script:logMessages.Add("$Messages") }
        Mock Get-DockerArchiveManifestInfo { $script:manifestInfo }
        Mock Get-ImageArchiveIndex { $script:archiveIndex }
        Mock Copy-ToControlPlaneViaSSHKey { $script:copyTargets.Add([string]$Target) }
        Mock Copy-ToRemoteComputerViaSshKey { $script:copyTargets.Add("$UserName@${IpAddress}:$Target") }
        $remoteCommand = {
            $command = ([string]$CmdToExecute) -replace $archivePattern, '<archive>'
            $script:commands.Add($command)
            $output = ''
            if ($command -eq $listCommand) {
                $names = if ($script:commands.Contains($importCommand)) { $script:storeNames } else { $script:storeNamesBefore }
                $output = $names -join "`n"
            }
            [pscustomobject]@{ Success = ($command -ne $script:failingCommand); Output = $output }
        }
        Mock Invoke-CmdOnControlPlaneViaSSHKey $remoteCommand
        Mock Invoke-CmdOnVmViaSSHKey $remoteCommand
    }

    It 'imports all images of a Docker archive with one ctr import and verifies their names' {
        $script:manifestInfo = [pscustomobject]@{ State = 'Valid'; Entries = $twoImages; Reason = '' }
        $script:storeNames = @('registry.k8s.io/pause:3.10', 'docker.io/library/nginx:1.29', 'example.local/app:1')

        $result = Invoke-LinuxNodeImageImport -ImagePath 'C:\images\two.tar' -NodeInfo $controlPlane -DockerArchive

        $result | Should -BeTrue
        @($script:commands) | Should -Be @($listCommand, $importCommand, $listCommand, $cleanupCommand)
        $script:copyTargets.Count | Should -Be 1
        $script:copyTargets[0] | Should -Match "^$archivePattern$"
        ($script:logMessages -join "`n") | Should -Match 'Verified 2 image name\(s\) of 2 archive entries'
    }

    It 'fails and removes the archive when an image of the archive is missing after the import' {
        $script:manifestInfo = [pscustomobject]@{ State = 'Valid'; Entries = $twoImages; Reason = '' }
        $script:storeNames = @('docker.io/library/nginx:1.29')

        $result = Invoke-LinuxNodeImageImport -ImagePath 'C:\images\two.tar' -NodeInfo $controlPlane -DockerArchive

        $result | Should -BeFalse
        @($script:commands) | Should -Be @($listCommand, $importCommand, $listCommand, $cleanupCommand)
        ($script:logMessages -join "`n") | Should -Match "Image 'example.local/app:1' from 'C:\\images\\two.tar' was not found on Linux node 'kubemaster'"
    }

    It 'imports an archive without a Docker manifest and accepts it by the image name that the import added' {
        $script:storeNamesBefore = @('registry.k8s.io/pause:3.10')
        $script:storeNames = @('registry.k8s.io/pause:3.10', 'localhost/app:1')

        $result = Invoke-LinuxNodeImageImport -ImagePath 'C:\images\oci.tar' -NodeInfo $controlPlane

        $result | Should -BeTrue
        @($script:commands) | Should -Be @($listCommand, $importCommand, $listCommand, $cleanupCommand)
    }

    It 'fails when an archive without a Docker manifest names its image by a tag only' {
        $script:storeNamesBefore = @('registry.k8s.io/pause:3.10')
        $script:storeNames = @('registry.k8s.io/pause:3.10', 'import-2026-11-26:1')

        $result = Invoke-LinuxNodeImageImport -ImagePath 'C:\images\oci.tar' -NodeInfo $controlPlane

        $result | Should -BeFalse
        ($script:logMessages -join "`n") | Should -Match "containerd stored it as 'import-2026-11-26:1' on Linux node 'kubemaster'"
    }

    It 'accepts an archive without a Docker manifest whose import adds no image name, and says that it cannot be judged' {
        $script:storeNamesBefore = @('localhost/app:1')
        $script:storeNames = @('localhost/app:1')

        $result = Invoke-LinuxNodeImageImport -ImagePath 'C:\images\oci.tar' -NodeInfo $controlPlane

        $result | Should -BeTrue
        ($script:logMessages -join "`n") | Should -Match 'added no image name'
    }

    It 'does not copy an archive with an invalid Docker manifest to the node' {
        $script:manifestInfo = [pscustomobject]@{ State = 'Invalid'; Entries = @(); Reason = 'manifest.json is not a JSON array' }

        $result = Invoke-LinuxNodeImageImport -ImagePath 'C:\images\broken.tar' -NodeInfo $controlPlane -DockerArchive

        $result | Should -BeFalse
        $script:commands.Count | Should -Be 0
        $script:copyTargets.Count | Should -Be 0
        ($script:logMessages -join "`n") | Should -Match 'manifest.json is not a JSON array'
    }

    It 'removes only image records added by a failed ctr import and keeps pre-existing images' {
        $script:manifestInfo = [pscustomobject]@{ State = 'Valid'; Entries = $twoImages; Reason = '' }
        $script:storeNamesBefore = @('registry.k8s.io/pause:3.10')
        $script:storeNames = @('registry.k8s.io/pause:3.10', 'docker.io/library/nginx:1.29', 'example.local/app:1')
        $script:failingCommand = $importCommand

        $result = Invoke-LinuxNodeImageImport -ImagePath 'C:\images\two.tar' -NodeInfo $controlPlane -DockerArchive

        $result | Should -BeFalse
        @($script:commands) | Should -Be @(
            $listCommand,
            $importCommand,
            $listCommand,
            "sudo ctr -n k8s.io images rm 'docker.io/library/nginx:1.29' 'example.local/app:1' 2>&1",
            $cleanupCommand
        )
    }

    It 'keeps image records that appeared during a failed import but are not named by the archive' {
        $script:manifestInfo = [pscustomobject]@{ State = 'Valid'; Entries = $twoImages; Reason = '' }
        $script:storeNamesBefore = @('registry.k8s.io/pause:3.10')
        $script:storeNames = @('registry.k8s.io/pause:3.10', 'docker.io/library/nginx:1.29', 'docker.io/library/redis:7')
        $script:failingCommand = $importCommand

        $result = Invoke-LinuxNodeImageImport -ImagePath 'C:\images\two.tar' -NodeInfo $controlPlane -DockerArchive

        $result | Should -BeFalse
        @($script:commands) | Should -Be @(
            $listCommand,
            $importCommand,
            $listCommand,
            "sudo ctr -n k8s.io images rm 'docker.io/library/nginx:1.29' 2>&1",
            $cleanupCommand
        )
        ($script:logMessages -join "`n") | Should -Match 'Keeping 1 image record\(s\) .* docker\.io/library/redis:7'
    }

    It 'removes the names of the OCI index of a failed import, including the placeholder of a tag-only name' {
        $script:archiveIndex = [pscustomobject]@{ manifests = @(
                [pscustomobject]@{ annotations = [pscustomobject]@{ 'io.containerd.image.name' = 'localhost/app:1' } }
                [pscustomobject]@{ annotations = [pscustomobject]@{ 'org.opencontainers.image.ref.name' = '2' } }
            )
        }
        $script:storeNamesBefore = @('registry.k8s.io/pause:3.10')
        $script:storeNames = @('registry.k8s.io/pause:3.10', 'localhost/app:1', 'import-2026-12-22:2', 'registry.k8s.io/coredns:v1.12.0')
        $script:failingCommand = $importCommand

        $result = Invoke-LinuxNodeImageImport -ImagePath 'C:\images\oci.tar' -NodeInfo $controlPlane

        $result | Should -BeFalse
        @($script:commands) | Should -Contain "sudo ctr -n k8s.io images rm 'localhost/app:1' 'import-2026-12-22:2' 2>&1"
        ($script:logMessages -join "`n") | Should -Match 'Keeping 1 image record\(s\) .* registry\.k8s\.io/coredns:v1\.12\.0'
    }

    It 'skips image record rollback when a failed ctr import added no image names' {
        $script:manifestInfo = [pscustomobject]@{ State = 'Valid'; Entries = $twoImages; Reason = '' }
        $script:storeNamesBefore = @('registry.k8s.io/pause:3.10')
        $script:storeNames = @('registry.k8s.io/pause:3.10')
        $script:failingCommand = $importCommand

        $result = Invoke-LinuxNodeImageImport -ImagePath 'C:\images\two.tar' -NodeInfo $controlPlane -DockerArchive

        $result | Should -BeFalse
        @($script:commands) | Should -Be @($listCommand, $importCommand, $listCommand, $cleanupCommand)
    }

    It 'fails when the archive cannot be removed from the node' {
        $script:failingCommand = $cleanupCommand

        $result = Invoke-LinuxNodeImageImport -ImagePath 'C:\images\oci.tar' -NodeInfo $controlPlane

        $result | Should -BeFalse
    }

    It 'imports on a Linux worker through its own address and user' {
        $worker = @{ Kind = 'LinuxWorker'; Name = 'worker1'; IpAddress = '172.19.1.101'; Username = 'worker' }

        $result = Invoke-LinuxNodeImageImport -ImagePath 'C:\images\oci.tar' -NodeInfo $worker

        $result | Should -BeTrue
        $script:copyTargets[0] | Should -Match "^worker@172\.19\.1\.101:$archivePattern$"
        Should -Invoke Invoke-CmdOnVmViaSSHKey -Times 4 -Exactly -ParameterFilter { $IpAddress -eq '172.19.1.101' -and $UserName -eq 'worker' }
        Should -Invoke Invoke-CmdOnControlPlaneViaSSHKey -Times 0 -Exactly
    }
}
