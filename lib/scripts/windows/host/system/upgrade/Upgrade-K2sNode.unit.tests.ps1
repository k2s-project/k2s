# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

BeforeAll {
	# Load only the helper functions: the script itself imports modules and upgrades a real node
	$scriptPath = "$PSScriptRoot\Upgrade-K2sNode.ps1"
	$script:scriptAst = [System.Management.Automation.Language.Parser]::ParseFile($scriptPath, [ref]$null, [ref]$null)
	$functionNames = @(
		'Import-OciImages', 'Get-NodeLinuxContainerRuntime', 'Test-NodeDeltaContainerdStack', 'Get-NodeContainerdStack',
		'Update-NodeContainerdBinaries', 'Disable-NodeCrioRuntime'
	)
	foreach ($name in $functionNames) {
		$functionAst = $script:scriptAst.Find({ param($node) $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -eq $name }, $true)
		if ($null -eq $functionAst) {
			throw "Function '$name' not found in '$scriptPath'"
		}
		. ([scriptblock]::Create($functionAst.Extent.Text))
	}

	Import-Module "$PSScriptRoot\..\..\..\..\..\modules\windows\node\k2s.node.module\linuxnode\runtime\container-runtime.module.psm1" -Force

	function Write-Log { param([Parameter(ValueFromPipeline)] $Messages, [switch] $Console) process {} }
	function Invoke-CmdOnVmViaSSHKey { param($CmdToExecute, $UserName, $IpAddress, [switch] $IgnoreErrors, $Retries, $Timeout) }
	function Copy-ToRemoteComputerViaSshKey { param($Source, $Target, $UserName, $IpAddress) }
	function Invoke-RemoteScript { param($LocalScriptPath, $UserName, $IpAddress, [string[]] $Arguments, [switch] $CleanupAfterExecution, $Retries) }

	$script:stack = [ordered]@{ containerd = '2.4.3'; runc = '1.5.3'; nerdctl = '2.4.2'; buildkit = '0.35.1' }
	function New-InstalledStack {
		param($Versions)
		[pscustomobject]@{ State = 'Present'; Versions = $Versions; Errors = @() }
	}
}

Describe 'Get-NodeLinuxContainerRuntime' -Tag 'unit', 'ci', 'upgrade' {
	It 'maps <Version> to <Runtime>' -ForEach @(
		@{ Version = 'containerd://2.4.3'; Runtime = 'containerd' }
		@{ Version = 'cri-o://1.35.0'; Runtime = 'crio' }
	) {
		Get-NodeLinuxContainerRuntime -ContainerRuntimeVersion $Version | Should -Be $Runtime
	}

	It 'rejects an unknown runtime' {
		{ Get-NodeLinuxContainerRuntime -ContainerRuntimeVersion 'docker://27.0.1' } | Should -Throw '*Unsupported container runtime*'
	}
}

Describe 'Test-NodeDeltaContainerdStack' -Tag 'unit', 'ci', 'upgrade' {
	It 'rejects a delta without a containerd stack' {
		$result = Test-NodeDeltaContainerdStack -DeltaStack $null -InstalledStack (New-InstalledStack $script:stack)

		$result.Compatible | Should -BeFalse
		$result.Message | Should -BeLike '*does not contain the containerd stack*full node package*'
	}

	It 'rejects a delta whose stack differs from the node' {
		$deltaStack = '{"containerd":"2.4.4","runc":"1.5.3","nerdctl":"2.4.2","buildkit":"0.35.1"}' | ConvertFrom-Json

		$result = Test-NodeDeltaContainerdStack -DeltaStack $deltaStack -InstalledStack (New-InstalledStack $script:stack)

		$result.Compatible | Should -BeFalse
		$result.Message | Should -BeLike '*containerd installed 2.4.3, delta 2.4.4*'
	}

	It 'rejects a node whose stack cannot be determined' {
		$installed = [pscustomobject]@{ State = 'Invalid'; Versions = [ordered]@{}; Errors = @('runc: failed 1') }

		$result = Test-NodeDeltaContainerdStack -DeltaStack $script:stack -InstalledStack $installed

		$result.Compatible | Should -BeFalse
		$result.Message | Should -BeLike '*cannot be determined (runc: failed 1)*'
	}

	It 'accepts a delta from the manifest with the stack of the node' {
		$deltaStack = ([pscustomobject]@{ LinuxContainerdStack = $script:stack } | ConvertTo-Json | ConvertFrom-Json).LinuxContainerdStack

		(Test-NodeDeltaContainerdStack -DeltaStack $deltaStack -InstalledStack (New-InstalledStack $script:stack)).Compatible | Should -BeTrue
	}
}

Describe 'Upgrade-K2sNode containerd stack check' -Tag 'unit', 'ci', 'upgrade' {
	It 'checks the containerd stack before the node is cordoned' {
		$offsetOf = {
			param([string] $Name)
			$command = $script:scriptAst.Find({ param($node) $node -is [System.Management.Automation.Language.CommandAst] -and $node.GetCommandName() -eq $Name }, $true)
			$command | Should -Not -BeNullOrEmpty -Because "the script calls $Name"
			$command.Extent.StartOffset
		}
		$cordon = $script:scriptAst.Find({ param($node) $node -is [System.Management.Automation.Language.StringConstantExpressionAst] -and $node.Value -eq 'cordon' }, $true)

		(& $offsetOf 'Test-NodeDeltaContainerdStack') | Should -BeLessThan $cordon.Extent.StartOffset
		(& $offsetOf 'Assert-ContainerdArtifactsComplete') | Should -BeLessThan $cordon.Extent.StartOffset
	}

	It 'reads the stack of the node with the probe command' {
		Mock Invoke-CmdOnVmViaSSHKey {
			[pscustomobject]@{ Success = $true; Output = @('K2S_CONTAINERD_STACK containerd ok containerd github.com/containerd/containerd/v2 v2.4.3 abc') }
		}

		$null = Get-NodeContainerdStack -UserName 'user' -IpAddress '172.19.1.110'

		Should -Invoke Invoke-CmdOnVmViaSSHKey -Exactly 1 -ParameterFilter { $CmdToExecute -eq (Get-ContainerdStackProbeCommand) -and $IgnoreErrors }
	}
}

Describe 'Update-NodeContainerdBinaries' -Tag 'unit', 'ci', 'upgrade' {
	BeforeEach {
		$artifactsDir = Join-Path $TestDrive ([guid]::NewGuid().ToString('N'))
		New-Item -ItemType Directory -Path $artifactsDir | Out-Null
		foreach ($name in 'containerd-2.4.3-linux-amd64.tar.gz', 'SHA256SUMS', 'VERSIONS') {
			[System.IO.File]::WriteAllText((Join-Path $artifactsDir $name), $name)
		}
		$script:commands = [System.Collections.ArrayList]@()
		Mock Invoke-CmdOnVmViaSSHKey { $null = $script:commands.Add($CmdToExecute); [pscustomobject]@{ Success = $true; Output = @() } }
		Mock Copy-ToRemoteComputerViaSshKey { }
		Mock Invoke-RemoteScript { }
	}

	It 'installs the binaries of the package and restarts containerd and BuildKit' {
		Update-NodeContainerdBinaries -UserName 'user' -IpAddress '172.19.1.110' -ArtifactsDir $artifactsDir -InstallScriptPath 'C:\k2s\install-containerd-artifacts.sh'

		Should -Invoke Copy-ToRemoteComputerViaSshKey -Exactly 3 -ParameterFilter { $Target -eq '/tmp/k2s-node-upgrade-containerd' }
		Should -Invoke Invoke-RemoteScript -Exactly 1 -ParameterFilter {
			$LocalScriptPath -eq 'C:\k2s\install-containerd-artifacts.sh' -and ($Arguments -join ' ') -eq '--binaries-only /tmp/k2s-node-upgrade-containerd'
		}
		$script:commands | Should -Contain 'sudo systemctl restart containerd buildkit 2>&1'
		$script:commands | Should -Contain (Get-LinuxContainerRuntimeReadinessCommand -Runtime 'containerd')
		$script:commands[-1] | Should -Be 'sudo rm -rf /tmp/k2s-node-upgrade-containerd'
	}

	It 'cleans up and does not restart the services when the install fails' {
		Mock Invoke-RemoteScript { throw 'not installed by K2s' }

		{ Update-NodeContainerdBinaries -UserName 'user' -IpAddress '172.19.1.110' -ArtifactsDir $artifactsDir -InstallScriptPath 'C:\k2s\install.sh' } | Should -Throw '*not installed by K2s*'

		$script:commands | Should -Not -Contain 'sudo systemctl restart containerd buildkit 2>&1'
		$script:commands[-1] | Should -Be 'sudo rm -rf /tmp/k2s-node-upgrade-containerd'
	}
}

Describe 'Disable-NodeCrioRuntime' -Tag 'unit', 'ci', 'upgrade' {
	It 'fails when CRI-O is still active' {
		Mock Invoke-CmdOnVmViaSSHKey { [pscustomobject]@{ Success = ($CmdToExecute -notlike '*is-active*'); Output = @() } }

		{ Disable-NodeCrioRuntime -UserName 'user' -IpAddress '172.19.1.110' } | Should -Throw '*CRI-O is still active*'
	}
}

Describe 'Import-OciImages' -Tag 'unit', 'ci', 'upgrade' {
	BeforeEach {
		$imagesDir = Join-Path $TestDrive ([guid]::NewGuid().ToString('N'))
		New-Item -ItemType Directory -Path $imagesDir | Out-Null
		[System.IO.File]::WriteAllText((Join-Path $imagesDir 'pause.tar'), 'image')
		Mock Copy-ToRemoteComputerViaSshKey { }
		Mock Invoke-CmdOnVmViaSSHKey { [pscustomobject]@{ Success = ($CmdToExecute -notlike '*images import*' -and $CmdToExecute -notlike '*buildah pull*'); Output = @() } }
	}

	It 'imports with ctr on containerd and fails when the import fails' {
		{ Import-OciImages -UserName 'user' -IpAddress '172.19.1.110' -ImagesDir $imagesDir -Runtime 'containerd' } | Should -Throw "*Failed to import image 'pause.tar'*"

		Should -Invoke Invoke-CmdOnVmViaSSHKey -ParameterFilter { $CmdToExecute -like 'sudo ctr -n k8s.io images import --local --sync-fs /tmp/k2s-node-upgrade-images/pause.tar*' }
	}

	It 'keeps importing with buildah on CRI-O when an import fails' {
		{ Import-OciImages -UserName 'user' -IpAddress '172.19.1.110' -ImagesDir $imagesDir -Runtime 'crio' } | Should -Not -Throw

		Should -Invoke Invoke-CmdOnVmViaSSHKey -ParameterFilter { $CmdToExecute -eq 'sudo buildah pull oci-archive:/tmp/k2s-node-upgrade-images/pause.tar 2>&1' }
	}
}
