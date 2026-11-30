# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

BeforeAll {
	# Stubs for the vm and common-setup helpers. They fail if a test forgets to mock them, so no real SSH runs.
	$stubModule = New-Module -Name 'update-webhook-test-stubs' -ScriptBlock {
		function Invoke-CmdOnControlPlaneViaSSHKey { param($CmdToExecute, $Timeout, $Retries, [switch]$IgnoreErrors) throw "unmocked remote command: $CmdToExecute" }
		function Copy-ToControlPlaneViaSSHKey { param($Source, $Target, [switch]$IgnoreErrors) throw "unmocked copy: $Source" }
		function Invoke-ClusterIPWebhookAuthCommand { param($Command, [switch]$Force, $InstallationPath, $Operation) throw "unmocked webhook auth: $Command" }
		function Assert-ClusterIPWebhookAuthResult { param($Result, $Command, $Operation) throw 'unmocked assert' }
		function Assert-ClusterIPWebhookVerifyResult { param($Result, $Operation) throw 'unmocked verify assert' }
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
				[pscustomobject]@{ Command = $Command; Status = 'Succeeded' }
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
			Restore-ClusterIPWebhook -TargetInstallPath $Target | Should -BeTrue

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
			Restore-ClusterIPWebhook -TargetInstallPath $Target | Should -BeTrue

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
			Restore-ClusterIPWebhook -TargetInstallPath $Target | Should -BeTrue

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

			Restore-ClusterIPWebhook -TargetInstallPath $Target | Should -BeFalse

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

			Restore-ClusterIPWebhook -TargetInstallPath $Target | Should -BeFalse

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

			Restore-ClusterIPWebhook -TargetInstallPath $Target | Should -BeFalse

			@($script:events | Where-Object { $_ -like 'auth:*' }).Count | Should -Be 0
			@($script:events | Where-Object { $_ -like 'ssh:*deployment.yaml' }).Count | Should -Be 0
		}
	}

	It 'fails the update if the webhook verification fails' {
		InModuleScope $moduleName -Parameters @{ Target = $targetInstall } {
			param($Target)
			$script:failVerify = $true

			Restore-ClusterIPWebhook -TargetInstallPath $Target | Should -BeFalse

			$script:events | Should -Contain 'auth:verify'
			$script:events | Should -Not -Contain 'ssh:rm -rf /tmp/clusterip-webhook-update'
		}
	}

	It 'does not verify if the rollout fails' {
		InModuleScope $moduleName -Parameters @{ Target = $targetInstall } {
			param($Target)
			$script:failRemote['*rollout status*'] = $true

			Restore-ClusterIPWebhook -TargetInstallPath $Target | Should -BeFalse

			$script:events | Should -Not -Contain 'auth:verify'
		}
	}

	It 'stops before any remote change if the helpers are unavailable' {
		InModuleScope $moduleName -Parameters @{ Target = $targetInstall } {
			param($Target)
			Mock Import-ClusterIPWebhookAuthHelper { $false }

			Restore-ClusterIPWebhook -TargetInstallPath $Target | Should -BeFalse

			$script:events.Count | Should -Be 0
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
