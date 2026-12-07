# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

BeforeAll {
	[Diagnostics.CodeAnalysis.SuppressMessageAttribute('UseDeclaredVarsMoreThanAssignments', '', Justification = 'Pester Test')]
	$moduleName = (Import-Module "$PSScriptRoot\update.module.psm1" -PassThru -Force).Name
	Mock -ModuleName $moduleName Write-Log {}
}

Describe 'Get-K2sManagedServiceName' -Tag 'unit', 'ci', 'update' {
	It 'returns the K2s-managed Windows services' {
		$services = Get-K2sManagedServiceName
		$services | Should -Contain 'containerd'
		$services | Should -Contain 'kubelet'
		$services | Should -Contain 'kubeproxy'
		$services | Should -Contain 'flanneld'
		$services | Should -Contain 'dnsproxy'
		$services | Should -Contain 'httpproxy'
		$services | Should -Contain 'windows_exporter'
		$services | Should -Contain 'docker'
	}

	It 'contains no duplicate entries' {
		$services = Get-K2sManagedServiceName
		($services | Sort-Object -Unique).Count | Should -Be $services.Count
	}
}

Describe 'Test-DeltaUpgradeVersionIsValid' -Tag 'unit', 'ci', 'update' {
	It 'allows delta updates within the same major version' {
		InModuleScope $moduleName {
			Test-DeltaUpgradeVersionIsValid -VersionInstalled '1.8.1' -VersionToBeUsed '1.9.0' | Should -BeTrue
		}
	}

	It 'rejects delta updates across major versions' {
		InModuleScope $moduleName {
			Test-DeltaUpgradeVersionIsValid -VersionInstalled '1.8.1' -VersionToBeUsed '2.0.0' | Should -BeFalse
		}
	}
}

Describe 'Get-UpdateVmModulePath' -Tag 'unit', 'ci', 'update' {
	It 'uses the active installation module while running from a delta package' {
		InModuleScope $moduleName -Parameters @{ installFolder = $TestDrive } {
			$script:runningFromDelta = $true
			Mock Get-ClusterInstalledFolder { $installFolder }

			$result = Get-UpdateVmModulePath

			$result | Should -Be (Join-Path $installFolder 'lib\modules\windows\node\k2s.node.module\linuxnode\vm\vm.module.psm1')
		}
	}

	It 'uses the module adjacent to the update module outside a delta package' {
		InModuleScope $moduleName {
			$script:runningFromDelta = $false

			$result = Get-UpdateVmModulePath

			$result | Should -Be "$PSScriptRoot\..\..\..\node\k2s.node.module\linuxnode\vm\vm.module.psm1"
		}
	}
}

Describe 'Confirm-UpdateInstallationHome' -Tag 'unit', 'ci', 'update' {
	It 'reads the persisted folder and preserves other setup fields' {
		InModuleScope $moduleName -Parameters @{ setupPath = (Join-Path $TestDrive 'setup.json') } {
			@{ InstallFolder = 'C:\k2s-delta'; Version = '2.1.0'; ClusterName = 'k2s' } |
				ConvertTo-Json | Set-Content -LiteralPath $setupPath
			$before = Get-Content -LiteralPath $setupPath -Raw

			{ Confirm-UpdateInstallationHome -SetupConfigPath $setupPath -ExpectedInstallPath 'c:\k2s-delta\' } | Should -Not -Throw
			Get-Content -LiteralPath $setupPath -Raw | Should -Be $before
		}
	}

	It 'rejects a stale authoritative file even if the config accessor reports the new folder' {
		InModuleScope $moduleName -Parameters @{ setupPath = (Join-Path $TestDrive 'setup.json') } {
			@{ InstallFolder = 'C:\k2s' } | ConvertTo-Json | Set-Content -LiteralPath $setupPath
			Mock Get-ConfigInstallFolder { 'C:\k2s-delta' }

			{ Confirm-UpdateInstallationHome -SetupConfigPath $setupPath -ExpectedInstallPath 'C:\k2s-delta' } |
				Should -Throw '*expected*C:\k2s-delta*found*C:\k2s*'
		}
	}

	It 'rejects missing or invalid setup files' {
		InModuleScope $moduleName -Parameters @{ setupPath = (Join-Path $TestDrive 'invalid-setup.json') } {
			{ Confirm-UpdateInstallationHome -SetupConfigPath $setupPath -ExpectedInstallPath 'C:\k2s-delta' } | Should -Throw
			Set-Content -LiteralPath $setupPath -Value 'invalid json'
			{ Confirm-UpdateInstallationHome -SetupConfigPath $setupPath -ExpectedInstallPath 'C:\k2s-delta' } | Should -Throw
			Set-Content -LiteralPath $setupPath -Value '{}'
			{ Confirm-UpdateInstallationHome -SetupConfigPath $setupPath -ExpectedInstallPath 'C:\k2s-delta' } | Should -Throw
		}
	}
}

Describe 'Set-UpdateSetupConfigValue' -Tag 'unit', 'ci', 'update' {
	It 'updates the authoritative setup file and preserves unrelated fields' {
		InModuleScope $moduleName -Parameters @{ setupPath = (Join-Path $TestDrive 'setup.json') } {
			@{
				InstallFolder     = 'C:\k2s-delta'
				KubernetesVersion = 'v1.36.4'
				Version           = '2.0.0'
			} | ConvertTo-Json | Set-Content -LiteralPath $setupPath

			Set-UpdateSetupConfigValue -SetupConfigPath $setupPath -Key 'KubernetesVersion' -Value 'v1.37.3'

			$setup = Get-Content -LiteralPath $setupPath -Raw | ConvertFrom-Json
			$setup.KubernetesVersion | Should -Be 'v1.37.3'
			$setup.InstallFolder | Should -Be 'C:\k2s-delta'
			$setup.Version | Should -Be '2.0.0'
		}
	}

	It 'fails when the requested value was not persisted' {
		InModuleScope $moduleName -Parameters @{ setupPath = (Join-Path $TestDrive 'setup.json') } {
			@{ KubernetesVersion = 'v1.36.4' } | ConvertTo-Json | Set-Content -LiteralPath $setupPath
			Mock Set-ConfigValue {}

			{ Set-UpdateSetupConfigValue -SetupConfigPath $setupPath -Key 'KubernetesVersion' -Value 'v1.37.3' } |
				Should -Throw "*expected 'v1.37.3'*found 'v1.36.4'*"
		}
	}
}

Describe 'Confirm-DeltaKubernetesVersion' -Tag 'unit', 'ci', 'update' {
	It '<name>' -TestCases @(
		@{ name = 'uses destination kubectl despite the old imported client'; client = 'v1.37.3'; server = 'v1.37.3'; code = 0; invalidJson = $false; errorPattern = $null }
		@{ name = 'rejects a server rollback'; client = 'v1.37.3'; server = 'v1.36.4'; code = 0; invalidJson = $false; errorPattern = '*server*v1.36.4*' }
		@{ name = 'rejects a stale destination client'; client = 'v1.36.4'; server = 'v1.37.3'; code = 0; invalidJson = $false; errorPattern = '*client*v1.36.4*' }
		@{ name = 'rejects a failed kubectl query'; client = 'v1.37.3'; server = 'v1.37.3'; code = 1; invalidJson = $false; errorPattern = '*query failed*exit code 1*' }
		@{ name = 'rejects malformed version JSON'; client = ''; server = ''; code = 0; invalidJson = $true; errorPattern = '*' }
		@{ name = 'accepts valid JSON with a stderr warning'; client = 'v1.37.3'; server = 'v1.37.3'; code = 0; invalidJson = $false; errorPattern = $null; stderrMessage = 'transport warning' }
		@{ name = 'includes stderr in a failed query error'; client = ''; server = ''; code = 1; invalidJson = $false; errorPattern = '*connection refused*'; stderrMessage = 'connection refused' }
	) {
		param($client, $server, $code, $invalidJson, $errorPattern, $stderrMessage)
		InModuleScope $moduleName -Parameters @{
			installPath = (Join-Path $TestDrive 'new installation')
			client = $client; server = $server; code = $code; invalidJson = $invalidJson; errorPattern = $errorPattern; stderrMessage = $stderrMessage
		} {
			$kubectlPath = Join-Path $installPath 'bin\kube\kubectl.exe'
			$configPath = Join-Path $installPath 'config'
			Mock Test-Path { $true }
			function Get-K8sVersionInfo { throw 'Must not query the old installation client' }
			$script:versionQueryArguments = $null
			Set-Item -Path "Function:$kubectlPath" -Value {
				$script:versionQueryArguments = $args
				if ($stderrMessage) { Write-Error $stderrMessage -ErrorAction Continue }
				$global:LASTEXITCODE = $code
				if ($invalidJson) { return 'not json' }
				@{ clientVersion = @{ gitVersion = $client }; serverVersion = @{ gitVersion = $server } } | ConvertTo-Json
			}
			try {
				if ($errorPattern) {
					{ Confirm-DeltaKubernetesVersion -ExpectedVersion 'v1.37.3' -InstallPath $installPath } |
						Should -Throw $errorPattern
				} else {
					Confirm-DeltaKubernetesVersion -ExpectedVersion 'v1.37.3' -InstallPath $installPath
				}
				($script:versionQueryArguments -join '|') |
					Should -Be "--kubeconfig|$configPath|--request-timeout=30s|version|-o|json"
			} finally {
				Remove-Item -LiteralPath "Function:$kubectlPath"
			}
		}
	}

	It 'rejects missing destination artifacts rather than falling back to PATH' {
		InModuleScope $moduleName -Parameters @{ installPath = $TestDrive } {
			Mock Test-Path { $false }
			{ Confirm-DeltaKubernetesVersion -ExpectedVersion 'v1.37.3' -InstallPath $installPath } |
				Should -Throw '*verification requires*'
		}
	}
}

Describe 'PerformClusterUpdate stopped-cluster preflight' -Tag 'unit', 'ci', 'update' {
	It 'rejects <label> before reading the manifest or changing the installation' -TestCases @(
		@{ label = 'a stopped cluster'; setupName = 'k2s' }
		@{ label = 'an absent setup'; setupName = $null }
	) {
		param($setupName)
		InModuleScope $moduleName -Parameters @{ setupName = $setupName; root = $TestDrive } {
			function Get-SetupInfo {}
			function Get-RunningState {}
			Mock Test-Path { $true }
			Mock Get-SetupConfigFilePath { Join-Path $root 'setup.json' }
			Mock Get-SetupInfo { @{ Name = $setupName } }
			Mock Get-RunningState { @{ IsRunning = $false } }
			Mock Get-Content { throw 'Must not read the manifest' }
			Mock Set-K2sInstallationHome { throw 'Must not relocate' }
			Mock Set-UpdateSetupConfigValue { throw 'Must not update metadata' }

			PerformClusterUpdate | Should -BeFalse

			Should -Invoke Get-Content -Times 0 -Exactly
			Should -Invoke Set-K2sInstallationHome -Times 0 -Exactly
			Should -Invoke Set-UpdateSetupConfigValue -Times 0 -Exactly
			Should -Invoke Write-Log -Times 1 -ParameterFilter { $Messages -like '*requires a running cluster*' }
		}
	}

	It 'rejects a containerd cluster with <label> after reading the manifest and before changing the installation' -TestCases @(
		@{ label = 'a delta without a containerd stack'; manifestStack = $null; expectedMessage = '*does not contain the containerd stack*No update changes have been applied*' }
		@{ label = 'a delta with another containerd stack'; manifestStack = @{ containerd = '2.4.4'; runc = '1.5.3'; nerdctl = '2.4.2'; buildkit = '0.35.1' }; expectedMessage = '*containerd installed 2.4.3, delta 2.4.4*k2s system upgrade*No update changes have been applied*' }
	) {
		param($manifestStack, $expectedMessage)
		InModuleScope $moduleName -Parameters @{ root = $TestDrive; manifestStack = $manifestStack; expectedMessage = $expectedMessage } {
			function Get-SetupInfo {}
			function Get-RunningState {}
			function Get-ConfigLinuxContainerRuntime {}
			Mock Test-Path { $true }
			Mock Get-SetupConfigFilePath { Join-Path $root 'setup.json' }
			Mock Get-SetupInfo { @{ Name = 'k2s' } }
			Mock Get-RunningState { @{ IsRunning = $true } }
			Mock Get-ConfigLinuxContainerRuntime { 'containerd' }
			Mock Get-Content { @{ AddedCount = 0; ChangedCount = 0; RemovedCount = 0; LinuxContainerdStack = $manifestStack } | ConvertTo-Json }
			Mock Get-InstalledLinuxContainerdStack { [pscustomobject]@{ State = 'Present'; Versions = [ordered]@{ containerd = '2.4.3'; runc = '1.5.3'; nerdctl = '2.4.2'; buildkit = '0.35.1' }; Errors = @() } }
			Mock Get-ClusterInstalledFolder { throw 'Must not detect the target' }
			Mock Set-K2sInstallationHome { throw 'Must not relocate' }

			PerformClusterUpdate | Should -BeFalse

			Should -Invoke Get-InstalledLinuxContainerdStack -Times 1 -Exactly
			Should -Invoke Get-ClusterInstalledFolder -Times 0 -Exactly
			Should -Invoke Set-K2sInstallationHome -Times 0 -Exactly
			Should -Invoke Write-Log -Times 1 -ParameterFilter { $Messages -like $expectedMessage }
		}
	}

	It 'continues on a containerd cluster when the delta keeps the installed containerd stack' {
		InModuleScope $moduleName -Parameters @{ root = $TestDrive } {
			function Get-SetupInfo {}
			function Get-RunningState {}
			function Get-ConfigLinuxContainerRuntime {}
			$stack = [ordered]@{ containerd = '2.4.3'; runc = '1.5.3'; nerdctl = '2.4.2'; buildkit = '0.35.1' }
			Mock Test-Path { $true }
			Mock Get-SetupConfigFilePath { Join-Path $root 'setup.json' }
			Mock Get-SetupInfo { @{ Name = 'k2s' } }
			Mock Get-RunningState { @{ IsRunning = $true } }
			Mock Get-ConfigLinuxContainerRuntime { 'containerd' }
			Mock Get-Content { @{ AddedCount = 0; ChangedCount = 0; RemovedCount = 0; LinuxContainerdStack = $stack } | ConvertTo-Json }
			Mock Get-InstalledLinuxContainerdStack { [pscustomobject]@{ State = 'Present'; Versions = $stack; Errors = @() } }
			Mock Get-ClusterInstalledFolder { throw 'target detection reached' }

			PerformClusterUpdate | Should -BeFalse

			Should -Invoke Get-ClusterInstalledFolder -Times 1 -Exactly
			Should -Invoke Write-Log -Times 0 -ParameterFilter { $Messages -like '*No update changes have been applied*' }
		}
	}
}

Describe 'Test-DeltaLinuxRuntimeCompatibility' -Tag 'unit', 'ci', 'update' {
	BeforeAll {
		$script:installed = [pscustomobject]@{ State = 'Present'; Versions = [ordered]@{ containerd = '2.4.3'; runc = '1.5.3'; nerdctl = '2.4.2'; buildkit = '0.35.1' }; Errors = @() }
	}

	It 'accepts any delta on a CRI-O cluster' {
		InModuleScope $moduleName {
			(Test-DeltaLinuxRuntimeCompatibility -Runtime 'crio').Compatible | Should -BeTrue
		}
	}

	It 'accepts a delta with the installed stack from a manifest' {
		InModuleScope $moduleName -Parameters @{ installed = $script:installed } {
			$deltaStack = '{"containerd":"2.4.3","runc":"1.5.3","nerdctl":"2.4.2","buildkit":"0.35.1"}' | ConvertFrom-Json

			(Test-DeltaLinuxRuntimeCompatibility -Runtime 'containerd' -DeltaStack $deltaStack -InstalledStack $installed).Compatible | Should -BeTrue
		}
	}

	It 'rejects <label>' -TestCases @(
		@{ label = 'an unknown runtime'; runtime = 'docker'; deltaStack = $null; installedState = 'Present'; expected = "*Linux nodes run 'docker'*" }
		@{ label = 'a delta without a stack'; runtime = 'containerd'; deltaStack = $null; installedState = 'Present'; expected = '*does not contain the containerd stack*' }
		@{ label = 'a delta that lacks a component'; runtime = 'containerd'; deltaStack = @{ containerd = '2.4.3'; runc = '1.5.3'; nerdctl = '2.4.2' }; installedState = 'Present'; expected = '*buildkit installed 0.35.1, delta none*' }
		@{ label = 'a delta with another runc'; runtime = 'containerd'; deltaStack = @{ containerd = '2.4.3'; runc = '1.5.4'; nerdctl = '2.4.2'; buildkit = '0.35.1' }; installedState = 'Present'; expected = '*runc installed 1.5.3, delta 1.5.4*' }
		@{ label = 'an unreadable installed stack'; runtime = 'containerd'; deltaStack = @{ containerd = '2.4.3' }; installedState = 'Invalid'; expected = '*cannot be determined (runc: no probe result)*' }
		@{ label = 'a control plane without containerd'; runtime = 'containerd'; deltaStack = @{ containerd = '2.4.3' }; installedState = 'Absent'; expected = '*cannot be determined (containerd is not installed)*' }
	) {
		param($runtime, $deltaStack, $installedState, $expected)
		InModuleScope $moduleName -Parameters @{ runtime = $runtime; deltaStack = $deltaStack; installedState = $installedState; expected = $expected; installed = $script:installed } {
			$installedStack = if ($installedState -eq 'Present') { $installed } else { [pscustomobject]@{ State = $installedState; Versions = $null; Errors = @('runc: no probe result') } }

			$result = Test-DeltaLinuxRuntimeCompatibility -Runtime $runtime -DeltaStack $deltaStack -InstalledStack $installedStack

			$result.Compatible | Should -BeFalse
			$result.Message | Should -BeLike $expected
		}
	}
}

Describe 'Get-InstalledLinuxContainerdStack' -Tag 'unit', 'ci', 'update' {
	BeforeAll {
		Import-Module "$PSScriptRoot\..\..\..\node\k2s.node.module\linuxnode\runtime\container-runtime.module.psm1" -Force
	}

	It 'reads the stack of the control plane' {
		InModuleScope $moduleName {
			function Invoke-CmdOnControlPlaneViaSSHKey { param($CmdToExecute, $Timeout, $Retries, [switch]$IgnoreErrors) }
			Mock Invoke-CmdOnControlPlaneViaSSHKey { [pscustomobject]@{ Success = $true; ExitCode = 0; Output = @('K2S_STACK containerd ok containerd v2.4.3', 'K2S_STACK runc ok runc version 1.5.3', 'K2S_STACK nerdctl ok nerdctl version 2.4.2', 'K2S_STACK buildkit ok buildkitd v0.35.1') } }

			$stack = Get-InstalledLinuxContainerdStack

			$stack.State | Should -Be 'Present'
			$stack.Versions['buildkit'] | Should -Be '0.35.1'
			Should -Invoke Invoke-CmdOnControlPlaneViaSSHKey -Times 1 -Exactly -ParameterFilter { $IgnoreErrors -and $CmdToExecute -like '*K2S_STACK*' }
		}
	}

	It 'reports a failed probe as invalid' {
		InModuleScope $moduleName {
			function Invoke-CmdOnControlPlaneViaSSHKey { param($CmdToExecute, $Timeout, $Retries, [switch]$IgnoreErrors) }
			Mock Invoke-CmdOnControlPlaneViaSSHKey { [pscustomobject]@{ Success = $false; ExitCode = 255; Output = 'Connection refused' } }

			$stack = Get-InstalledLinuxContainerdStack

			$stack.State | Should -Be 'Invalid'
			$stack.Errors | Should -BeLike '*exit code 255*Connection refused*'
		}
	}
}

Describe 'Get-DeltaTargetKubernetesVersion' -Tag 'unit', 'ci', 'update' {
	It 'uses the target Kubernetes version declared by the manifest' {
		InModuleScope $moduleName {
			$manifest = [pscustomobject]@{
				TargetKubernetesVersion = 'v1.37.3'
				DebianDeltaRelativePath = $null
			}

			Get-DeltaTargetKubernetesVersion -Manifest $manifest -DeltaRoot $TestDrive |
				Should -Be 'v1.37.3'
		}
	}

	It 'uses the expected version marker for an older manifest' {
		InModuleScope $moduleName -Parameters @{ deltaRoot = $TestDrive } {
			$debianDelta = Join-Path $deltaRoot 'debian-delta'
			New-Item -ItemType Directory -Path $debianDelta -Force | Out-Null
			Set-Content -LiteralPath (Join-Path $debianDelta 'expected-k8s-version') -Value '1.37.3'
			$manifest = [pscustomobject]@{
				DebianDeltaRelativePath = 'debian-delta'
			}

			Get-DeltaTargetKubernetesVersion -Manifest $manifest -DeltaRoot $deltaRoot |
				Should -Be 'v1.37.3'
		}
	}
}

Describe 'Copy-UnchangedInstallationFiles' -Tag 'unit', 'ci', 'update' {
	BeforeEach {
		$old = Join-Path $TestDrive 'old'
		$new = Join-Path $TestDrive 'new'
		New-Item -ItemType Directory -Path $old -Force | Out-Null
		New-Item -ItemType Directory -Path $new -Force | Out-Null

		# Previous installation (seed source)
		Set-Content -Path (Join-Path $old 'a.txt') -Value 'old-a' -NoNewline
		New-Item -ItemType Directory -Path (Join-Path $old 'sub') -Force | Out-Null
		Set-Content -Path (Join-Path $old 'sub\b.txt') -Value 'old-b' -NoNewline
		New-Item -ItemType Directory -Path (Join-Path $old 'wholedir') -Force | Out-Null
		Set-Content -Path (Join-Path $old 'wholedir\old1.txt') -Value 'old-1' -NoNewline
		Set-Content -Path (Join-Path $old 'wholedir\old2.txt') -Value 'old-2' -NoNewline
		New-Item -ItemType Directory -Path (Join-Path $old 'otherdir') -Force | Out-Null
		Set-Content -Path (Join-Path $old 'otherdir\c.txt') -Value 'old-c' -NoNewline

		# New installation (delta package directory) - already contains changed + wholesale files
		Set-Content -Path (Join-Path $new 'a.txt') -Value 'new-a' -NoNewline
		New-Item -ItemType Directory -Path (Join-Path $new 'wholedir') -Force | Out-Null
		Set-Content -Path (Join-Path $new 'wholedir\new1.txt') -Value 'new-1' -NoNewline
	}

	It 'seeds files that are missing in the new folder' {
		Copy-UnchangedInstallationFiles -OldInstallPath $old -NewInstallPath $new -WholesaleDirs @('wholedir', 'otherdir') | Should -BeTrue
		(Test-Path (Join-Path $new 'sub\b.txt')) | Should -BeTrue
		Get-Content (Join-Path $new 'sub\b.txt') -Raw | Should -Be 'old-b'
	}

	It 'does not overwrite files that already exist (changed delta files)' {
		Copy-UnchangedInstallationFiles -OldInstallPath $old -NewInstallPath $new -WholesaleDirs @('wholedir', 'otherdir') | Out-Null
		Get-Content (Join-Path $new 'a.txt') -Raw | Should -Be 'new-a'
	}

	It 'seeds missing files in a wholesale directory without overwriting delta-provided files' {
		# The new folder's wholesale dir already has the delta's new1.txt (a changed file) but is
		# missing old1.txt/old2.txt (unchanged binaries). Those must be seeded so e.g. an unchanged
		# containerd.exe is not lost, while the delta's newer file is preserved.
		Copy-UnchangedInstallationFiles -OldInstallPath $old -NewInstallPath $new -WholesaleDirs @('wholedir', 'otherdir') | Out-Null
		(Test-Path (Join-Path $new 'wholedir\old1.txt')) | Should -BeTrue
		(Test-Path (Join-Path $new 'wholedir\old2.txt')) | Should -BeTrue
		(Test-Path (Join-Path $new 'wholedir\new1.txt')) | Should -BeTrue
		Get-Content (Join-Path $new 'wholedir\new1.txt') -Raw | Should -Be 'new-1'
	}

	It 'seeds an empty wholesale directory from the previous installation (offline-package case)' {
		# Reproduces the real failure: bin\containerd is staged EMPTY in the delta (binaries live in
		# WindowsNodeArtifacts.zip), so its unchanged binaries must be seeded or containerd cannot start.
		New-Item -ItemType Directory -Path (Join-Path $new 'wholedir-empty') -Force | Out-Null
		New-Item -ItemType Directory -Path (Join-Path $old 'wholedir-empty') -Force | Out-Null
		Set-Content -Path (Join-Path $old 'wholedir-empty\containerd.exe') -Value 'binary' -NoNewline
		Copy-UnchangedInstallationFiles -OldInstallPath $old -NewInstallPath $new -WholesaleDirs @('wholedir-empty') | Out-Null
		(Test-Path (Join-Path $new 'wholedir-empty\containerd.exe')) | Should -BeTrue
	}

	It 'seeds wholesale directories that did not change (absent in the new folder)' {
		Copy-UnchangedInstallationFiles -OldInstallPath $old -NewInstallPath $new -WholesaleDirs @('wholedir', 'otherdir') | Out-Null
		(Test-Path (Join-Path $new 'otherdir\c.txt')) | Should -BeTrue
		Get-Content (Join-Path $new 'otherdir\c.txt') -Raw | Should -Be 'old-c'
	}
}

Describe 'Remove-DeltaPackageArtifact' -Tag 'unit', 'ci', 'update' {
	It 'removes delta-only artifacts and keeps installation files' {
		$install = Join-Path $TestDrive 'install'
		New-Item -ItemType Directory -Path $install -Force | Out-Null
		Set-Content -Path (Join-Path $install 'delta-manifest.json') -Value '{}' -NoNewline
		New-Item -ItemType Directory -Path (Join-Path $install 'image-delta') -Force | Out-Null
		Set-Content -Path (Join-Path $install 'image-delta\img.tar') -Value 'x' -NoNewline
		New-Item -ItemType Directory -Path (Join-Path $install 'debian-delta') -Force | Out-Null
		Set-Content -Path (Join-Path $install 'k2s.exe') -Value 'binary' -NoNewline

		Remove-DeltaPackageArtifact -InstallPath $install

		(Test-Path (Join-Path $install 'delta-manifest.json')) | Should -BeFalse
		(Test-Path (Join-Path $install 'image-delta')) | Should -BeFalse
		(Test-Path (Join-Path $install 'debian-delta')) | Should -BeFalse
		(Test-Path (Join-Path $install 'k2s.exe')) | Should -BeTrue
	}

	It 'does not fail when no delta artifacts are present' {
		$install = Join-Path $TestDrive 'install2'
		New-Item -ItemType Directory -Path $install -Force | Out-Null
		Set-Content -Path (Join-Path $install 'k2s.exe') -Value 'binary' -NoNewline
		{ Remove-DeltaPackageArtifact -InstallPath $install } | Should -Not -Throw
		(Test-Path (Join-Path $install 'k2s.exe')) | Should -BeTrue
	}
}

Describe 'Set-K2sInstallationHome' -Tag 'unit', 'ci', 'update' {
	It 'returns false when the services module is missing at the destination' {
		# Empty destination: lib\...\services.module.psm1 is absent, so the function aborts early
		# before touching any service, machine environment variable, or setup.json. This intentionally
		# returns before importing any module so the test never loads a stub named 'services.module'.
		$to = Join-Path $TestDrive 'to-no-services'
		New-Item -ItemType Directory -Path $to -Force | Out-Null
		$result = Set-K2sInstallationHome -FromPath (Join-Path $TestDrive 'from') -ToPath $to
		$result | Should -BeFalse
	}
}

Describe 'Select-PrunableRemovedFile' -Tag 'unit', 'ci', 'update' {
	It 'keeps genuine removals outside bin and wholesale directories' {
		$removed = @('lib/manifests/clusterip-webhook/certgen-create-job.yaml', 'cfg/old-thing.yaml')
		$result = Select-PrunableRemovedFile -RemovedFiles $removed -WholesaleDirs @('bin/cni', 'bin/containerd')
		$result | Should -Contain 'lib/manifests/clusterip-webhook/certgen-create-job.yaml'
		$result | Should -Contain 'cfg/old-thing.yaml'
		$result.Count | Should -Be 2
	}

	It 'never prunes essential binaries or other files under bin/' {
		# Reproduces the real-world false positives that broke the re-home (nssm.exe deleted).
		$removed = @('bin/nssm.exe', 'bin/helm.exe', 'bin/jq.exe', 'bin/crictl.yaml', 'bin/containerd/ctr.exe')
		$result = Select-PrunableRemovedFile -RemovedFiles $removed -WholesaleDirs @('bin/containerd')
		$result.Count | Should -Be 0
	}

	It 'excludes files under an explicit wholesale directory even outside bin' {
		$removed = @('addons/registry/old.yaml', 'data/stale.txt')
		$result = Select-PrunableRemovedFile -RemovedFiles $removed -WholesaleDirs @('addons/registry')
		$result | Should -Not -Contain 'addons/registry/old.yaml'
		$result | Should -Contain 'data/stale.txt'
	}

	It 'handles backslash separators and empty entries' {
		$removed = @('bin\nssm.exe', '', 'lib\foo\bar.yaml')
		$result = Select-PrunableRemovedFile -RemovedFiles $removed -WholesaleDirs @()
		$result | Should -Not -Contain 'bin\nssm.exe'
		$result | Should -Contain 'lib\foo\bar.yaml'
		$result.Count | Should -Be 1
	}
}

Describe 'Get-GuestConfigApplyAllowlist' -Tag 'unit', 'ci', 'update' {
	It 'allows only /usr/local/bin host tools by default' {
		$allow = Get-GuestConfigApplyAllowlist
		$allow | Should -Contain '/usr/local/bin/'
		$allow.Count | Should -Be 1
	}
}

Describe 'Test-GuestConfigApplyAllowed' -Tag 'unit', 'ci', 'update' {
	It 'permits the Linux helm and yq host tools' {
		Test-GuestConfigApplyAllowed 'usr/local/bin/helm' | Should -BeTrue
		Test-GuestConfigApplyAllowed 'usr/local/bin/yq' | Should -BeTrue
	}

	It 'permits the Linux kubectl-krew host tool' {
		Test-GuestConfigApplyAllowed 'usr/local/bin/kubectl-krew' | Should -BeTrue
		Test-GuestConfigApplyAllowed '/usr/local/bin/kubectl-krew' | Should -BeTrue
	}

	It 'permits absolute and backslash forms of allowlisted paths' {
		Test-GuestConfigApplyAllowed '/usr/local/bin/helm' | Should -BeTrue
		Test-GuestConfigApplyAllowed 'usr\local\bin\yq' | Should -BeTrue
	}

	It 'rejects cluster-identity files even though creation already excludes them' {
		Test-GuestConfigApplyAllowed 'etc/kubernetes/admin.conf' | Should -BeFalse
		Test-GuestConfigApplyAllowed 'etc/kubernetes/pki/ca.crt' | Should -BeFalse
		Test-GuestConfigApplyAllowed 'var/lib/kubelet/config.yaml' | Should -BeFalse
	}

	It 'rejects other system binaries outside the allowlist' {
		Test-GuestConfigApplyAllowed 'usr/bin/helm' | Should -BeFalse
		Test-GuestConfigApplyAllowed 'lib/systemd/system/kubelet.service' | Should -BeFalse
	}

	It 'rejects the containerd runtime stack binary <_>' -ForEach @(
		'usr/local/bin/containerd', '/usr/local/bin/containerd-shim-runc-v2', 'usr/local/bin/ctr',
		'usr\local\bin\nerdctl', 'usr/local/bin/buildkitd', 'usr/local/bin/buildctl', 'usr/local/sbin/runc'
	) {
		Test-GuestConfigApplyAllowed $_ | Should -BeFalse
	}

	It 'rejects empty or null input' {
		Test-GuestConfigApplyAllowed '' | Should -BeFalse
		Test-GuestConfigApplyAllowed $null | Should -BeFalse
	}
}

Describe 'Invoke-GuestConfigDeltaApply' -Tag 'unit', 'ci', 'update' {
	It 'returns success with nothing applied when the manifest has no guest-config payload' {
		$manifest = [pscustomobject]@{ GuestConfigRelativePath = $null }
		$result = Invoke-GuestConfigDeltaApply -DeltaRoot $TestDrive -Manifest $manifest
		$result.Success | Should -BeTrue
		$result.Applied.Count | Should -Be 0
	}

	It 'skips all entries and never reaches the VM when only non-allowlisted files are present' {
		$deltaRoot = Join-Path $TestDrive 'delta'
		$guestDir = Join-Path $deltaRoot 'guest-config'
		New-Item -ItemType Directory -Path (Join-Path $guestDir 'etc\kubernetes') -Force | Out-Null
		Set-Content -Path (Join-Path $guestDir 'etc\kubernetes\admin.conf') -Value 'secret' -NoNewline
		$manifest = [pscustomobject]@{
			GuestConfigRelativePath = 'guest-config'
			GuestConfigDiff         = [pscustomobject]@{ CopiedFiles = @('etc/kubernetes/admin.conf') }
		}
		$result = Invoke-GuestConfigDeltaApply -DeltaRoot $deltaRoot -Manifest $manifest
		$result.Applied.Count | Should -Be 0
		$result.Skipped | Should -Contain 'etc/kubernetes/admin.conf'
	}
}

Describe 'Invoke-CommandInMasterVM' -Tag 'unit', 'ci', 'update' {
	It 'rejects script argument <Argument> that could break out of the remote command line' -ForEach @(
		@{ Argument = "crio'; reboot" }
		@{ Argument = 'crio containerd' }
		@{ Argument = 'crio$(id)' }
	) {
		$scriptPath = Join-Path $TestDrive 'apply.sh'
		Set-Content -Path $scriptPath -Value 'exit 0'
		{ Invoke-CommandInMasterVM -ScriptPath $scriptPath -ScriptArguments @('--linux-runtime', $Argument) } |
			Should -Throw '*ScriptArguments*'
	}
}

Describe 'Get-InstalledLinuxContainerRuntime' -Tag 'unit', 'ci', 'update' {
	It 'returns crio for installations without a selectable Linux container runtime' {
		Mock -ModuleName $moduleName Get-Command { $null } -ParameterFilter { $Name -eq 'Get-ConfigLinuxContainerRuntime' }
		InModuleScope $moduleName { Get-InstalledLinuxContainerRuntime } | Should -Be 'crio'
	}
}

Describe 'Get-DeltaLinuxImageImportCommand' -Tag 'unit', 'ci', 'update' {
	BeforeEach {
		Mock -ModuleName $moduleName Get-Command { $null } -ParameterFilter { $Name -eq 'Get-LinuxContainerRuntimeImageImportCommand' }
	}

	It 'imports with Buildah on CRI-O installations without the runtime command builder' {
		InModuleScope $moduleName { Get-DeltaLinuxImageImportCommand -Runtime crio -ArchivePath '/tmp/i/a.tar' } |
			Should -Be 'sudo buildah pull oci-archive:/tmp/i/a.tar 2>&1'
	}

	It 'fails for containerd when the runtime command builder is missing' {
		{ InModuleScope $moduleName { Get-DeltaLinuxImageImportCommand -Runtime containerd -ArchivePath '/tmp/i/a.tar' } } |
			Should -Throw '*cannot import images into containerd*'
	}
}

Describe 'Get-DeltaLinuxImageNames' -Tag 'unit', 'ci', 'update' {
	It 'returns the added and changed Linux images with names safe for a shell command' {
		$manifest = [pscustomobject]@{
			ContainerImageDiff = [pscustomobject]@{
				AddedImages   = @(
					[pscustomobject]@{ FullName = 'registry.k8s.io/kube-apiserver:v1.35.0'; Platform = 'linux' }
					[pscustomobject]@{ FullName = 'shsk2s.azurecr.io/pause-win:v1.5.0'; Platform = 'windows' }
					[pscustomobject]@{ FullName = 'evil:1;reboot'; Platform = 'linux' }
				)
				ChangedImages = @(
					[pscustomobject]@{ FullName = 'docker.io/flannel/flannel:v0.27.0'; Platform = 'linux' }
				)
				RemovedImages = @(
					[pscustomobject]@{ FullName = 'registry.k8s.io/kube-apiserver:v1.34.0'; Platform = 'linux' }
				)
			}
		}
		$names = InModuleScope $moduleName -Parameters @{ Manifest = $manifest } { param($Manifest) Get-DeltaLinuxImageNames -Manifest $Manifest }
		$names | Should -Be @('docker.io/flannel/flannel:v0.27.0', 'registry.k8s.io/kube-apiserver:v1.35.0')
	}

	It 'returns nothing for a manifest without an image diff' {
		$names = InModuleScope $moduleName { Get-DeltaLinuxImageNames -Manifest ([pscustomobject]@{ AddedCount = 1 }) }
		@($names).Count | Should -Be 0
	}
}
