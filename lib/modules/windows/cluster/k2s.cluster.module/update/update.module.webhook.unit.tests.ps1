# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

BeforeAll {
	# The real Test-ClusterIPWebhookAuthRunActive of the common-setup module, loaded without importing that module.
	$commonSetupPath = (Resolve-Path (Join-Path $PSScriptRoot '..\..\..\node\k2s.node.module\linuxnode\distros\common-setup.module.psm1')).Path
	$commonSetupAst = [System.Management.Automation.Language.Parser]::ParseFile($commonSetupPath, [ref]$null, [ref]$null)
	$runActiveDefinition = $commonSetupAst.Find({
			param($node)
			$node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -ceq 'Test-ClusterIPWebhookAuthRunActive'
		}, $true).Extent.Text

	# Stubs for the vm and common-setup helpers. They fail if a test forgets to mock them, so no real SSH runs.
	$stubModule = New-Module -Name 'update-webhook-test-stubs' -ArgumentList $runActiveDefinition -ScriptBlock {
		param($runActiveDefinition)
		function Invoke-CmdOnControlPlaneViaSSHKey { param($CmdToExecute, $Timeout, $Retries, [switch]$IgnoreErrors) throw "unmocked remote command: $CmdToExecute" }
		function Copy-ToControlPlaneViaSSHKey { param($Source, $Target, [switch]$IgnoreErrors) throw "unmocked copy: $Source" }
		function Invoke-ClusterIPWebhookAuthCommand { param($Command, [switch]$Force, $InstallationPath, $Operation) throw "unmocked webhook auth: $Command" }
		function Assert-ClusterIPWebhookAuthResult { param($Result, $Command, $Operation) throw 'unmocked assert' }
		function Assert-ClusterIPWebhookVerifyResult { param($Result, $Operation) throw 'unmocked verify assert' }
		# Commands of other modules called by PerformClusterUpdate; the update module does not import them.
		function Get-SetupInfo { throw 'unmocked Get-SetupInfo' }
		function Stop-ClusterNode { param($SetupName, [switch]$ShowLogs) throw 'unmocked Stop-ClusterNode' }
		function Start-ClusterNode { param($SetupName, [switch]$ShowLogs) throw 'unmocked Start-ClusterNode' }
		function Wait-ForAPIServer { param($TimeoutSeconds) throw 'unmocked Wait-ForAPIServer' }
		function Get-NodeReadySummary { throw 'unmocked Get-NodeReadySummary' }
		function Set-CrioOfflineImageRetention { param($ExecuteRemoteCommand) throw 'unmocked Set-CrioOfflineImageRetention' }
		function Export-SystemImageArchivesToWindowsHost { param($TargetPath) throw 'unmocked Export-SystemImageArchivesToWindowsHost' }
		. ([scriptblock]::Create($runActiveDefinition))
		Export-ModuleMember -Function *
	}
	$stubModule | Import-Module -Global -Force

	[Diagnostics.CodeAnalysis.SuppressMessageAttribute('UseDeclaredVarsMoreThanAssignments', '', Justification = 'Pester Test')]
	$moduleName = (Import-Module "$PSScriptRoot\update.module.psm1" -PassThru -Force).Name
	Mock -ModuleName $moduleName Write-Log {}

	$targetInstall = Join-Path $TestDrive 'k'
	$manifestDir = Join-Path $targetInstall 'lib\manifests\clusterip-webhook'
	New-Item -ItemType Directory -Path $manifestDir -Force | Out-Null
	foreach ($file in 'namespace.yaml', 'rbac.yaml', 'webhook-config.yaml', 'deployment.yaml') {
		Set-Content -LiteralPath (Join-Path $manifestDir $file) -Value '# test'
	}
}

AfterAll {
	Remove-Module -Name 'update-webhook-test-stubs' -Force -ErrorAction SilentlyContinue
}

Describe 'Restore-ClusterIPWebhook webhook client authentication' -Tag 'unit', 'ci', 'update' {
	BeforeEach {
		InModuleScope $moduleName {
			$script:events = [System.Collections.Generic.List[string]]::new()
			$script:failRemote = @{}
			$script:failAssert = $null
			$script:throwInvoke = $null
			$script:failVerify = $false
			$script:authOutcome = @{}
			$script:authCalls = [System.Collections.Generic.List[object]]::new()
			$script:logs = [System.Collections.Generic.List[string]]::new()

			Mock Write-Log { $script:logs.Add(($Messages -join ' ')) }
			Mock Copy-ToControlPlaneViaSSHKey { $script:events.Add("copy:$(Split-Path $Source -Leaf)") }
			Mock Invoke-CmdOnControlPlaneViaSSHKey {
				$script:events.Add("ssh:$CmdToExecute")
				$failed = $false
				foreach ($pattern in $script:failRemote.Keys) {
					if ($CmdToExecute -like $pattern) { $failed = $true }
				}
				$output = ''
				if ($CmdToExecute -like '*caBundle*') { $output = 'Y2E=' }
				if ($CmdToExecute -like '*apply -f*deployment.yaml') { $output = 'deployment.apps/clusterip-webhook configured' }
				[pscustomobject]@{ Success = (-not $failed); Output = $output; ExitCode = $(if ($failed) { 1 } else { 0 }) }
			}
			Mock Invoke-ClusterIPWebhookAuthCommand {
				$script:events.Add("auth:$Command")
				$script:authCalls.Add([pscustomobject]@{ Command = $Command; InstallationPath = $InstallationPath; Operation = $Operation; Force = [bool]$Force })
				if ($script:throwInvoke -ceq $Command) { throw "outcome of $Command unknown. Update aborted; no automatic rollback is performed." }
				$outcome = $script:authOutcome[$Command]
				if ($null -ne $outcome) {
					return [pscustomobject]@{ Command = $Command; Status = $outcome.Status; RemoteProcessState = $outcome.RemoteProcessState }
				}
				[pscustomobject]@{ Command = $Command; Status = 'Succeeded'; RemoteProcessState = 'Exited' }
			}
			Mock Assert-ClusterIPWebhookAuthResult {
				$script:events.Add("assert:$Command/$Operation")
				if ($script:failAssert -ceq $Command) { throw "clusterip-webhook-auth.sh $Command failed. Update aborted; no automatic rollback is performed." }
			}
			Mock Assert-ClusterIPWebhookVerifyResult {
				$script:events.Add("assert-verify:$Operation")
				if ($script:failVerify) { throw 'clusterip-webhook-auth.sh verify failed. Update aborted; no automatic rollback is performed.' }
			}
		}
	}

	It 'provisions, configures kube-apiserver and publishes the client CA before the Deployment and verifies after the rollout' {
		InModuleScope $moduleName -Parameters @{ Target = $targetInstall } {
			param($Target)
			$restore = Restore-ClusterIPWebhook -TargetInstallPath $Target

			$restore.Succeeded | Should -BeTrue
			$restore.RemoteRunMayBeActive | Should -BeFalse

			$order = @($script:events)
			$index = { param($entry) [array]::IndexOf($order, $entry) }
			$rbac = & $index 'ssh:kubectl apply -f /tmp/clusterip-webhook-update/rbac.yaml'
			$provision = & $index 'auth:provision'
			$ensure = & $index 'auth:ensure-apiserver'
			$publish = & $index 'auth:publish'
			$deployment = & $index 'ssh:kubectl apply -f /tmp/clusterip-webhook-update/deployment.yaml'
			$rollout = & $index 'ssh:kubectl rollout status deployment/clusterip-webhook -n k2s-webhook --timeout=120s'
			$verify = & $index 'auth:verify'

			$rbac | Should -BeGreaterThan -1
			$provision | Should -BeGreaterThan $rbac
			$ensure | Should -BeGreaterThan $provision
			$publish | Should -BeGreaterThan $ensure
			$deployment | Should -BeGreaterThan $publish
			$rollout | Should -BeGreaterThan $deployment
			$verify | Should -BeGreaterThan $rollout
			$order | Should -Contain 'assert:provision/Update'
			$order | Should -Contain 'assert:ensure-apiserver/Update'
			$order | Should -Contain 'assert:publish/Update'
			$order | Should -Contain 'assert-verify:Update'
		}
	}

	It 'runs every webhook auth command of the target installation as an update without --force' {
		InModuleScope $moduleName -Parameters @{ Target = $targetInstall } {
			param($Target)
			(Restore-ClusterIPWebhook -TargetInstallPath $Target).Succeeded | Should -BeTrue

			@($script:authCalls | ForEach-Object { $_.Command }) | Should -Be @('provision', 'ensure-apiserver', 'publish', 'verify')
			foreach ($call in $script:authCalls) {
				$call.InstallationPath | Should -BeExactly $Target
				$call.Operation | Should -BeExactly 'Update'
				$call.Force | Should -BeFalse
			}
		}
	}

	It 'ends with the verification: only the removal of the copied manifests follows it' {
		# provision may reissue client.crt of a configured kube-apiserver; verify settles that certificate rotation, so
		# nothing may change the certificate or the webhook after it.
		InModuleScope $moduleName -Parameters @{ Target = $targetInstall } {
			param($Target)
			(Restore-ClusterIPWebhook -TargetInstallPath $Target).Succeeded | Should -BeTrue

			$order = @($script:events)
			$verify = [array]::IndexOf($order, 'auth:verify')
			$verify | Should -BeGreaterThan -1
			@($order[($verify + 1)..($order.Count - 1)]) | Should -Be @('assert-verify:Update', 'ssh:rm -rf /tmp/clusterip-webhook-update')
			@($script:authCalls | Where-Object { $_.Command -ceq 'renew' }) | Should -HaveCount 0
		}
	}

	It 'does not apply the Deployment if <Command> fails' -ForEach @(
		@{ Command = 'provision' }
		@{ Command = 'ensure-apiserver' }
		@{ Command = 'publish' }
	) {
		InModuleScope $moduleName -Parameters @{ Target = $targetInstall; Command = $Command } {
			param($Target, $Command)
			$script:failAssert = $Command

			$restore = Restore-ClusterIPWebhook -TargetInstallPath $Target

			$restore.Succeeded | Should -BeFalse
			# The run exited with a failure: it is no longer active.
			$restore.RemoteRunMayBeActive | Should -BeFalse
			$restore.RemoteProcessState | Should -BeExactly 'Exited'

			$commands = @('provision', 'ensure-apiserver', 'publish')
			$later = $commands[([array]::IndexOf($commands, $Command) + 1)..2]
			foreach ($next in @($later | Where-Object { $_ })) {
				if ($next -cne $Command) { $script:events | Should -Not -Contain "auth:$next" }
			}
			$script:events | Should -Not -Contain 'auth:verify'
			@($script:events | Where-Object { $_ -like 'ssh:*webhook-config.yaml' -or $_ -like 'ssh:*deployment.yaml' -or $_ -like 'ssh:*rollout*' }).Count | Should -Be 0
			@($script:logs | Where-Object { $_ -like "*clusterip-webhook-auth.sh $Command failed. Update aborted*" }).Count | Should -Be 1
		}
	}

	It 'does not apply the Deployment if the outcome of a webhook auth command is unknown' {
		InModuleScope $moduleName -Parameters @{ Target = $targetInstall } {
			param($Target)
			$script:throwInvoke = 'ensure-apiserver'

			$restore = Restore-ClusterIPWebhook -TargetInstallPath $Target

			$restore.Succeeded | Should -BeFalse
			# No result: the remote run may still be active.
			$restore.RemoteRunMayBeActive | Should -BeTrue
			$restore.RemoteProcessState | Should -BeExactly 'Undetermined'
			$script:events | Should -Not -Contain 'auth:publish'
			@($script:events | Where-Object { $_ -like 'ssh:*deployment.yaml' }).Count | Should -Be 0
		}
	}

	It 'does not provision or apply the Deployment if applying the <Manifest> fails' -ForEach @(
		@{ Manifest = 'namespace.yaml' }
		@{ Manifest = 'rbac.yaml' }
	) {
		InModuleScope $moduleName -Parameters @{ Target = $targetInstall; Manifest = $Manifest } {
			param($Target, $Manifest)
			$script:failRemote["*apply -f*$Manifest"] = $true

			(Restore-ClusterIPWebhook -TargetInstallPath $Target).Succeeded | Should -BeFalse

			@($script:events | Where-Object { $_ -like 'auth:*' }).Count | Should -Be 0
			@($script:events | Where-Object { $_ -like 'ssh:*deployment.yaml' }).Count | Should -Be 0
		}
	}

	It 'fails the update if the webhook verification fails' {
		InModuleScope $moduleName -Parameters @{ Target = $targetInstall } {
			param($Target)
			$script:failVerify = $true

			(Restore-ClusterIPWebhook -TargetInstallPath $Target).Succeeded | Should -BeFalse

			$script:events | Should -Contain 'auth:verify'
			$script:events | Should -Not -Contain 'ssh:rm -rf /tmp/clusterip-webhook-update'
		}
	}

	It 'does not verify if the rollout fails' {
		InModuleScope $moduleName -Parameters @{ Target = $targetInstall } {
			param($Target)
			$script:failRemote['*rollout status*'] = $true

			(Restore-ClusterIPWebhook -TargetInstallPath $Target).Succeeded | Should -BeFalse

			$script:events | Should -Not -Contain 'auth:verify'
		}
	}

	It 'stops before any remote change if the helpers are unavailable' {
		InModuleScope $moduleName -Parameters @{ Target = $targetInstall } {
			param($Target)
			Mock Import-ClusterIPWebhookAuthHelper { $false }

			(Restore-ClusterIPWebhook -TargetInstallPath $Target).Succeeded | Should -BeFalse

			$script:events.Count | Should -Be 0
		}
	}

	Context 'recovery of a relocating update after the webhook restoration failed' {
		BeforeEach {
			InModuleScope $moduleName {
				$script:recovery = [System.Collections.Generic.List[string]]::new()
				Mock Set-K2sInstallationHome { $script:recovery.Add("rehome:$FromPath->$ToPath"); $true }
				# The k2s.exe of both folders is reported missing, so 'k2s stop' and 'k2s start' are only attempted.
				$script:realTestPath = Get-Command -Name Test-Path -CommandType Cmdlet
				Mock Test-Path { & $script:realTestPath @PesterBoundParameters }
				Mock Test-Path -ParameterFilter { $LiteralPath -like '*k2s.exe' } { $script:recovery.Add("k2s.exe:$LiteralPath"); $false }
				function script:Invoke-TestRecovery {
					param($WebhookRestoreResult)
					Invoke-DeltaUpdateRecovery -OldInstallPath 'C:\k2s-old' -NewInstallPath 'C:\k2s-new' -Relocate $true -RelocationDone $true `
						-RelocateServicesStopped $true -WasRunning $true -ClusterStartedFromNew $true -WebhookRestoreResult $WebhookRestoreResult
				}
			}
		}

		It 'does not stop, re-home or restart while <Command> may still be running (<Status>, <State>)' -ForEach @(
			@{ Command = 'ensure-apiserver'; Status = 'Unknown'; State = 'Running' }
			@{ Command = 'verify'; Status = 'Unknown'; State = 'Running' }
			@{ Command = 'provision'; Status = 'Unknown'; State = 'Undetermined' }
			@{ Command = 'verify'; Status = 'Unknown'; State = 'Undetermined' }
			@{ Command = 'publish'; Status = 'Busy'; State = 'NotStarted' }
		) {
			InModuleScope $moduleName -Parameters @{ Target = $targetInstall; Command = $Command; Status = $Status; State = $State } {
				param($Target, $Command, $Status, $State)
				$script:authOutcome[$Command] = @{ Status = $Status; RemoteProcessState = $State }
				if ($Command -ceq 'verify') { $script:failVerify = $true } else { $script:failAssert = $Command }

				$restore = Restore-ClusterIPWebhook -TargetInstallPath $Target
				$restore.Succeeded | Should -BeFalse
				$restore.RemoteRunMayBeActive | Should -BeTrue
				$restore.RemoteProcessState | Should -BeExactly $State

				Invoke-TestRecovery -WebhookRestoreResult $restore

				$script:recovery.Count | Should -Be 0
				Should -Invoke Set-K2sInstallationHome -Times 0 -Exactly
				@($script:logs | Where-Object { $_ -like "*may still be running (remote process state: $State)*" }).Count | Should -Be 1
				@($script:logs | Where-Object { $_ -like "*installation stays in 'C:\k2s-new'*" }).Count | Should -Be 1
				@($script:logs | Where-Object { $_ -like '*Manual recovery may be required*' }).Count | Should -Be 1
			}
		}

		It 'does not stop, re-home or restart if a webhook auth command returned no result' {
			InModuleScope $moduleName -Parameters @{ Target = $targetInstall } {
				param($Target)
				$script:throwInvoke = 'ensure-apiserver'

				Invoke-TestRecovery -WebhookRestoreResult (Restore-ClusterIPWebhook -TargetInstallPath $Target)

				$script:recovery.Count | Should -Be 0
			}
		}

		It 'stops the new folder, re-homes and restarts the previous folder after a confirmed failure of <Command> (<Status>, <State>)' -ForEach @(
			@{ Command = 'ensure-apiserver'; Status = 'Failed'; State = 'Exited' }
			@{ Command = 'verify'; Status = 'Failed'; State = 'Exited' }
			@{ Command = 'provision'; Status = 'StagingFailed'; State = 'NotStarted' }
		) {
			InModuleScope $moduleName -Parameters @{ Target = $targetInstall; Command = $Command; Status = $Status; State = $State } {
				param($Target, $Command, $Status, $State)
				$script:authOutcome[$Command] = @{ Status = $Status; RemoteProcessState = $State }
				if ($Command -ceq 'verify') { $script:failVerify = $true } else { $script:failAssert = $Command }

				$restore = Restore-ClusterIPWebhook -TargetInstallPath $Target
				$restore.Succeeded | Should -BeFalse
				$restore.RemoteRunMayBeActive | Should -BeFalse

				Invoke-TestRecovery -WebhookRestoreResult $restore

				@($script:recovery) | Should -Be @('k2s.exe:C:\k2s-new\k2s.exe', 'rehome:C:\k2s-new->C:\k2s-old', 'k2s.exe:C:\k2s-old\k2s.exe')
				@($script:logs | Where-Object { $_ -like '*may still be running*' }).Count | Should -Be 0
			}
		}

		It 'rolls back as before if the webhook restoration failed outside the auth commands' {
			InModuleScope $moduleName -Parameters @{ Target = $targetInstall } {
				param($Target)
				$script:failRemote['*rollout status*'] = $true

				Invoke-TestRecovery -WebhookRestoreResult (Restore-ClusterIPWebhook -TargetInstallPath $Target)

				@($script:recovery) | Should -Be @('k2s.exe:C:\k2s-new\k2s.exe', 'rehome:C:\k2s-new->C:\k2s-old', 'k2s.exe:C:\k2s-old\k2s.exe')
			}
		}

		It 'rolls back as before if the update failed <Label>' -ForEach @(
			@{ Label = 'before the webhook restoration'; Restored = $false }
			@{ Label = 'after a successful webhook restoration'; Restored = $true }
		) {
			InModuleScope $moduleName -Parameters @{ Target = $targetInstall; Restored = $Restored } {
				param($Target, $Restored)
				$restore = $null
				if ($Restored) {
					$restore = Restore-ClusterIPWebhook -TargetInstallPath $Target
					$restore.Succeeded | Should -BeTrue
					$restore.RemoteRunMayBeActive | Should -BeFalse
				}

				Invoke-TestRecovery -WebhookRestoreResult $restore

				@($script:recovery) | Should -Be @('k2s.exe:C:\k2s-new\k2s.exe', 'rehome:C:\k2s-new->C:\k2s-old', 'k2s.exe:C:\k2s-old\k2s.exe')
			}
		}
	}

	Context 'delta update (PerformClusterUpdate) of a running cluster' {
		BeforeAll {
			# An empty delta package extracted on top of the installation: the update is applied in place.
			Set-Content -LiteralPath (Join-Path $targetInstall 'delta-manifest.json') -Value '{ "BaseVersion": "1.9.0", "TargetVersion": "1.9.1", "Added": [], "Changed": [], "Removed": [], "WholeDirectories": [] }'
		}

		BeforeEach {
			InModuleScope $moduleName -Parameters @{ Target = $targetInstall } {
				param($Target)
				$script:updateRoot = $Target
				$script:recoveryCall = $null
				Mock Get-SetupConfigFilePath { Join-Path $script:updateRoot 'setup.json' }
				Mock Get-SetupInfo { @{ Name = 'k2s' } }
				Mock Get-RunningState { @{ IsRunning = $true } }
				Mock Get-ClusterInstalledFolder { $script:updateRoot }
				Mock Get-ProductVersionGivenKubePath { '1.9.0' }
				Mock Test-DeltaUpgradeVersionIsValid { $true }
				Mock Stop-ClusterNode { $script:events.Add('stop-cluster') }
				Mock Start-ClusterNode { $script:events.Add('start-cluster') }
				Mock Set-CrioOfflineImageRetention { $script:events.Add('crio-retention') }
				Mock Export-SystemImageArchivesToWindowsHost { $script:events.Add('export-images') }
				Mock Wait-ForAPIServer {}
				Mock Get-NodeReadySummary { 'Ready' }
				Mock Restore-CoreDnsEtcdConfiguration { $script:events.Add('coredns'); $true }
				Mock Invoke-DeltaUpdateRecovery {
					$script:events.Add('recovery')
					$script:recoveryCall = [pscustomobject]@{ Relocate = $Relocate; WasRunning = $WasRunning; WebhookRestoreResult = $WebhookRestoreResult }
				}
				Mock Set-UpdateSetupConfigValue { $script:events.Add("setup:$Key=$Value") }
				Mock Confirm-UpdateInstallationHome { $script:events.Add('confirm-home') }
				# The test changes nothing on this host: no relocation, no service or process is stopped, the kubelet flags
				# are not read and Kubernetes is not queried.
				Mock Get-K2sManagedServiceName { throw 'must not relocate' }
				Mock Stop-Service { throw 'must not stop a service' }
				Mock Stop-Process { throw 'must not stop a process' }
				$script:realTestPath = Get-Command -Name Test-Path -CommandType Cmdlet
				Mock Test-Path { & $script:realTestPath @PesterBoundParameters }
				Mock Test-Path -ParameterFilter { $LiteralPath -like '*kubeadm-flags.env' } { $false }
				Mock Confirm-DeltaKubernetesVersion { throw 'must not query Kubernetes' }
				function script:Invoke-TestUpdate {
					Push-Location -LiteralPath $script:updateRoot
					try { PerformClusterUpdate } finally { Pop-Location }
				}
			}
		}

		It 'succeeds without touching the webhook after its verification (deployment <Change>)' -ForEach @(
			@{ Change = 'configured'; Restarts = 0 }
			@{ Change = 'unchanged'; Restarts = 1 }
		) {
			InModuleScope $moduleName -Parameters @{ Change = $Change; Restarts = $Restarts } {
				param($Change, $Restarts)
				$script:deploymentApplyOutput = "deployment.apps/clusterip-webhook $Change"
				Mock Invoke-CmdOnControlPlaneViaSSHKey -ParameterFilter { $CmdToExecute -like '*apply -f*deployment.yaml' } {
					$script:events.Add("ssh:$CmdToExecute")
					[pscustomobject]@{ Success = $true; Output = $script:deploymentApplyOutput; ExitCode = 0 }
				}

				Invoke-TestUpdate | Should -BeTrue

				$order = @($script:events)
				$verify = [array]::IndexOf($order, 'auth:verify')
				$verify | Should -BeGreaterThan -1
				# Only the removal of the copied manifests and the update of the installation metadata follow the verification.
				@($order[($verify + 1)..($order.Count - 1)]) | Should -Be @('assert-verify:Update', 'ssh:rm -rf /tmp/clusterip-webhook-update', 'setup:Version=1.9.1', 'confirm-home')
				# The restoration restarts an unchanged Deployment to regenerate the certificate, before the verification.
				$restartIndexes = @(for ($i = 0; $i -lt $order.Count; $i++) { if ($order[$i] -like 'ssh:*rollout restart*') { $i } })
				$restartIndexes.Count | Should -Be $Restarts
				foreach ($restartIndex in $restartIndexes) { $restartIndex | Should -BeLessThan $verify }
				Should -Invoke Invoke-DeltaUpdateRecovery -Times 0 -Exactly
			}
		}

		It 'runs the other update phases unchanged and numbers the phases consistently' {
			InModuleScope $moduleName {
				Invoke-TestUpdate | Should -BeTrue

				$expected = @('Manifest', 'DetectTarget', 'VersionValidation', 'DebianPackages', 'GuestConfigApply', 'StopCluster',
					'WindowsArtifacts', 'CleanKubeletFlags', 'RestartCluster', 'ContainerImages', 'Hooks', 'Health', 'CoreDnsRestore',
					'WebhookRestore', 'UpdateVersion')
				@($script:logs | Where-Object { $_ -match '^\[Update\] Phase \d+/\d+: ' }) |
					Should -Be @(for ($i = 0; $i -lt $expected.Count; $i++) { '[Update] Phase {0}/{1}: {2}' -f ($i + 1), $expected.Count, $expected[$i] })
				@($script:logs | Where-Object { $_ -like '*applying update in place*' }).Count | Should -Be 1
				@($script:events | Where-Object { $_ -notmatch '^(ssh|copy|auth|assert|assert-verify):' }) |
					Should -Be @('stop-cluster', 'start-cluster', 'crio-retention', 'export-images', 'coredns', 'setup:Version=1.9.1', 'confirm-home')
				Should -Invoke Restore-CoreDnsEtcdConfiguration -Times 1 -Exactly -ParameterFilter { $ControlPlaneIp -eq '172.19.1.100' }
			}
		}

		It 'does not report success if <Label>' -ForEach @(
			@{ Label = 'the webhook verification fails'; FailVerify = $true; FailRollout = $false; VerifyState = $null; MayBeActive = $false; Expected = '*ClusterIP webhook restoration failed*' }
			@{ Label = 'the webhook rollout fails'; FailVerify = $false; FailRollout = $true; VerifyState = $null; MayBeActive = $false; Expected = '*ClusterIP webhook restoration failed*' }
			@{ Label = 'the webhook verification may still be running'; FailVerify = $true; FailRollout = $false; VerifyState = 'Running'; MayBeActive = $true; Expected = '*may still be running (remote process state: Running)*' }
		) {
			InModuleScope $moduleName -Parameters @{ FailVerify = $FailVerify; FailRollout = $FailRollout; VerifyState = $VerifyState; MayBeActive = $MayBeActive; Expected = $Expected } {
				param($FailVerify, $FailRollout, $VerifyState, $MayBeActive, $Expected)
				$script:failVerify = $FailVerify
				if ($FailRollout) { $script:failRemote['*rollout status*'] = $true }
				if ($VerifyState) { $script:authOutcome['verify'] = @{ Status = 'Unknown'; RemoteProcessState = $VerifyState } }

				{ Invoke-TestUpdate } | Should -Throw $Expected

				# The failure is passed with the restoration result to the recovery, as before; nothing follows it.
				@($script:events)[-1] | Should -BeExactly 'recovery'
				Should -Invoke Invoke-DeltaUpdateRecovery -Times 1 -Exactly
				$script:recoveryCall.Relocate | Should -BeFalse
				$script:recoveryCall.WasRunning | Should -BeTrue
				$script:recoveryCall.WebhookRestoreResult.Succeeded | Should -BeFalse
				$script:recoveryCall.WebhookRestoreResult.RemoteRunMayBeActive | Should -Be $MayBeActive
				@($script:events | Where-Object { $_ -like 'ssh:*rollout restart*' }).Count | Should -Be 0
				Should -Invoke Set-UpdateSetupConfigValue -Times 0 -Exactly
				Should -Invoke Confirm-UpdateInstallationHome -Times 0 -Exactly
			}
		}
	}
}

Describe 'Import-ClusterIPWebhookAuthHelper' -Tag 'unit', 'ci', 'update' {
	It 'uses already loaded helpers without importing a module' {
		InModuleScope $moduleName {
			Mock Import-Module {}
			Import-ClusterIPWebhookAuthHelper -TargetInstallPath 'C:\does-not-exist' | Should -BeTrue
			Should -Invoke Import-Module -Times 0
		}
	}

	It 'imports the common-setup module of the target installation if a helper is missing' {
		InModuleScope $moduleName -Parameters @{ Target = $targetInstall } {
			param($Target)
			$modulePath = Join-Path $Target 'lib\modules\windows\node\k2s.node.module\linuxnode\distros\common-setup.module.psm1'
			New-Item -ItemType Directory -Path (Split-Path $modulePath) -Force | Out-Null
			Set-Content -LiteralPath $modulePath -Value '# test'
			$script:imported = $null
			Mock Get-Command { if ($null -eq $script:imported) { $null } else { [pscustomobject]@{ Name = $Name } } }
			Mock Import-Module { $script:imported = "$Name" }

			Import-ClusterIPWebhookAuthHelper -TargetInstallPath $Target | Should -BeTrue

			$script:imported | Should -BeExactly $modulePath
		}
	}

	It 'fails if the common-setup module of the target installation is missing' {
		InModuleScope $moduleName {
			Mock Get-Command { $null }
			Mock Import-Module {}
			Import-ClusterIPWebhookAuthHelper -TargetInstallPath (Join-Path $TestDrive 'missing') | Should -BeFalse
			Should -Invoke Import-Module -Times 0
		}
	}

	It 'fails if the import fails' {
		InModuleScope $moduleName -Parameters @{ Target = $targetInstall } {
			param($Target)
			Mock Get-Command { $null }
			Mock Import-Module { throw 'parse error' }
			Import-ClusterIPWebhookAuthHelper -TargetInstallPath $Target | Should -BeFalse
		}
	}
}
