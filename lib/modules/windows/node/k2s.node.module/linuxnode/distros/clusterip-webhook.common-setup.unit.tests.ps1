# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

# Fresh-install integration of the webhook client authentication (Deploy-ClusterIPWebhook in common-setup.module.psm1).
# Every remote operation is mocked: no SSH, kubectl or wsl.exe call reaches a node. A file-level guard replaces every
# channel to a real Hyper-V VM, WMI/CIM, SSH, SCP, PuTTY and wsl.exe and fails any test that reaches it.

BeforeDiscovery {
    $statusCases = @(
        @{ Command = 'provision'; Status = 'Failed'; Pattern = 'clusterip-webhook-auth.sh provision failed.' }
        @{ Command = 'provision'; Status = 'InvalidUsage'; Pattern = 'as invalid usage' }
        @{ Command = 'provision'; Status = 'Refused'; Pattern = 'custom or incomplete and was not changed' }
        @{ Command = 'provision'; Status = 'PrerequisiteMissing'; Pattern = 'such as openssl or kubectl' }
        @{ Command = 'provision'; Status = 'NotStarted'; Pattern = 'did not start on the control-plane node' }
        @{ Command = 'provision'; Status = 'StagingFailed'; Pattern = 'could not be staged for provision' }
        @{ Command = 'provision'; Status = 'Busy'; Pattern = 'another run holds the lock' }
        @{ Command = 'provision'; Status = 'Unknown'; Pattern = 'is unknown (status ''Unknown''). Do NOT rerun' }
        @{ Command = 'ensure-apiserver'; Status = 'Failed'; Pattern = 'clusterip-webhook-auth.sh ensure-apiserver failed.' }
        @{ Command = 'ensure-apiserver'; Status = 'Refused'; Pattern = 'custom or incomplete and was not changed' }
        @{ Command = 'ensure-apiserver'; Status = 'Busy'; Pattern = 'another run holds the lock' }
        @{ Command = 'ensure-apiserver'; Status = 'Recovered'; Pattern = 'recovery of kube-apiserver was confirmed' }
        @{ Command = 'ensure-apiserver'; Status = 'RecoveryUnconfirmed'; Pattern = 'Manual recovery is required' }
        @{ Command = 'ensure-apiserver'; Status = 'Unknown'; Pattern = 'Do NOT rerun' }
        @{ Command = 'publish'; Status = 'Failed'; Pattern = 'clusterip-webhook-auth.sh publish failed.' }
        @{ Command = 'publish'; Status = 'PrerequisiteMissing'; Pattern = 'such as openssl or kubectl' }
        @{ Command = 'publish'; Status = 'Busy'; Pattern = 'another run holds the lock' }
        @{ Command = 'publish'; Status = 'Unknown'; Pattern = 'Do NOT rerun' }
    )
    $orderCases = @(
        @{ Before = 'copy:deployment.yaml'; After = 'ssh:kubectl wait --for=condition=Ready node --all --timeout=120s' }
        @{ Before = 'ssh:kubectl wait --for=condition=Ready node --all --timeout=120s'; After = 'ssh:kubectl apply -f /tmp/clusterip-webhook/namespace.yaml' }
        @{ Before = 'ssh:kubectl apply -f /tmp/clusterip-webhook/rbac.yaml'; After = 'stage' }
        @{ Before = 'stage'; After = 'auth:provision' }
        @{ Before = 'auth:provision'; After = 'auth:ensure-apiserver' }
        @{ Before = 'auth:ensure-apiserver'; After = 'auth:publish' }
        @{ Before = 'auth:ensure-apiserver'; After = 'ssh:kubectl get mutatingwebhookconfiguration k2s-webhook --ignore-not-found -o name' }
        @{ Before = 'auth:publish'; After = 'ssh:kubectl apply -f /tmp/clusterip-webhook/deployment.yaml' }
        @{ Before = 'ssh:kubectl apply -f /tmp/clusterip-webhook/webhook-config.yaml'; After = 'ssh:kubectl apply -f /tmp/clusterip-webhook/deployment.yaml' }
        @{ Before = 'ssh:kubectl apply -f /tmp/clusterip-webhook/deployment.yaml'; After = 'ssh:kubectl rollout status deployment/clusterip-webhook -n k2s-webhook --timeout=120s' }
        @{ Before = 'ssh:kubectl rollout status deployment/clusterip-webhook -n k2s-webhook --timeout=120s'; After = 'auth:verify' }
        @{ Before = 'auth:verify'; After = 'ssh:rm -rf /tmp/clusterip-webhook' }
    )
    $notInconclusiveVerifyCases = @(
        @{ Name = 'unauthenticated-accepted'; Fixture = 'verify/failed'; Category = $null }
        @{ Name = 'admission-fail-open'; Fixture = $null; Category = 'admission-fail-open' }
        @{ Name = 'webhook-unavailable'; Fixture = $null; Category = 'webhook-unavailable' }
        @{ Name = 'client-cert-rejected'; Fixture = $null; Category = 'client-cert-rejected' }
        @{ Name = 'client-cert-invalid'; Fixture = $null; Category = 'client-cert-invalid' }
        @{ Name = 'webhook-tls-untrusted'; Fixture = $null; Category = 'webhook-tls-untrusted' }
    )
}

BeforeAll {
    $moduleName = (Import-Module "$PSScriptRoot\common-setup.module.psm1" -PassThru -Force).Name
    $repositoryRoot = [IO.Path]::GetFullPath("$PSScriptRoot\..\..\..\..\..\..\..")
    $modulePath = Join-Path $PSScriptRoot 'common-setup.module.psm1'
    $helperModulePath = Join-Path $PSScriptRoot 'clusterip-webhook-auth.module.psm1'
    $manifestDir = Join-Path $repositoryRoot 'lib\manifests\clusterip-webhook'

    # Logs of clusterip-webhook-auth.sh recorded in test/clusterip-webhook-auth.output.txt ("=== <scenario> exit=<n>" sections).
    $scriptLogs = @{}
    $section = $null
    foreach ($line in [IO.File]::ReadAllLines((Join-Path $repositoryRoot 'test\clusterip-webhook-auth.output.txt'))) {
        if ($line -cmatch '\A=== (\S+) exit=([0-9]+)\z') {
            $section = $Matches[1]
            $scriptLogs[$section] = @()
            continue
        }
        if ($null -ne $section) {
            $scriptLogs[$section] += $line
        }
    }
    foreach ($required in @('provision', 'publish', 'verify/ok', 'verify/failed', 'ensure-apiserver/configured', 'ensure-apiserver/rolled-back', 'ensure-apiserver/recovery-unconfirmed', 'ensure-apiserver/locked')) {
        if (-not $scriptLogs.ContainsKey($required)) {
            throw "Fixture section '$required' not found"
        }
    }

    InModuleScope $moduleName -Parameters @{ Logs = $scriptLogs } {
        param($Logs)
        $script:testScriptLogs = $Logs

        # The log of verify when the result is ambiguous: the verify category of clusterip-webhook-auth.sh is inconclusive.
        function script:New-TestVerifyLog {
            param([string]$Category = 'inconclusive', [string]$Detail = 'the webhook assigned 172.21.0.50, but the admission metrics are ambiguous (calls 2, failed 0, failed open 0, rejected 0, reset 0); concurrent admissions?')
            return @(
                '[ClusterIPWebhookAuth] webhook clusterip.k2s.io has failurePolicy Ignore: kube-apiserver admits a Service without it if the call fails; the admission metrics detect this',
                "[ClusterIPWebhookAuth] ERROR: verification failed ($Category): $Detail",
                "K2S-WEBHOOK-AUTH-VERIFY:$Category"
            )
        }

        # A result shaped like the result of Invoke-ClusterIPWebhookAuth.
        function script:New-TestAuthResult {
            param(
                [Parameter(Mandatory = $true)][string]$Command,
                [string]$Status = 'Succeeded',
                [AllowNull()][string]$Reason,
                [AllowNull()]$ExitCode,
                [AllowNull()][AllowEmptyCollection()][string[]]$Log,
                [int]$Attempt = 1,
                [AllowNull()]$PreviousAttempt = $null,
                [AllowNull()]$RemoteProcessState = 'Exited',
                [AllowNull()]$LogComplete = $true,
                [AllowNull()]$Succeeded,
                [AllowNull()]$MarkerFound,
                [string]$RunId = "run-$Command-$Attempt",
                [AllowNull()]$RemotePid = 4242,
                [string[]]$Warnings = @(),
                [AllowNull()]$BusyRunId = $null,
                [AllowNull()]$BusyPid = $null
            )
            $defaults = @{
                Succeeded           = @{ Reason = 'Completed'; ExitCode = 0 }
                Failed              = @{ Reason = 'CommandFailed'; ExitCode = 1 }
                InvalidUsage        = @{ Reason = 'InvalidUsage'; ExitCode = 2 }
                Refused             = @{ Reason = 'Conflict'; ExitCode = 3 }
                PrerequisiteMissing = @{ Reason = 'PrerequisiteMissing'; ExitCode = 4 }
                Recovered           = @{ Reason = 'RolledBack'; ExitCode = 5 }
                RecoveryUnconfirmed = @{ Reason = 'RecoveryUnconfirmed'; ExitCode = 6 }
                Busy                = @{ Reason = 'Locked'; ExitCode = 1 }
                NotStarted          = @{ Reason = 'StartRefused'; ExitCode = $null }
                StagingFailed       = @{ Reason = 'Staging'; ExitCode = $null }
                Unknown             = @{ Reason = 'ProcessVanished'; ExitCode = $null }
            }
            $default = $defaults[$Status]
            if ($null -eq $default) {
                $default = @{ Reason = 'Test'; ExitCode = $null }
            }
            if (-not $PSBoundParameters.ContainsKey('Reason')) { $Reason = $default.Reason }
            if (-not $PSBoundParameters.ContainsKey('ExitCode')) { $ExitCode = $default.ExitCode }
            if (-not $PSBoundParameters.ContainsKey('Succeeded')) { $Succeeded = ($Status -ceq 'Succeeded') }
            if (-not $PSBoundParameters.ContainsKey('MarkerFound')) { $MarkerFound = ($Status -ceq 'Succeeded') }
            if (-not $PSBoundParameters.ContainsKey('Log')) {
                $fixture = switch ("$Command/$Status") {
                    'provision/Succeeded' { 'provision' }
                    'ensure-apiserver/Succeeded' { 'ensure-apiserver/configured' }
                    'publish/Succeeded' { 'publish' }
                    'verify/Succeeded' { 'verify/ok' }
                    'verify/Failed' { 'verify/failed' }
                    'ensure-apiserver/Recovered' { 'ensure-apiserver/rolled-back' }
                    'ensure-apiserver/RecoveryUnconfirmed' { 'ensure-apiserver/recovery-unconfirmed' }
                    'ensure-apiserver/Busy' { 'ensure-apiserver/locked' }
                    default { $null }
                }
                $Log = if ($null -ne $fixture) { @($script:testScriptLogs[$fixture]) } else { @("[ClusterIPWebhookAuth] ERROR: test failure of $Command") }
            }
            $tail = @($Log | Where-Object { $_ -ne '' } | Select-Object -Last 20)
            return [pscustomobject]@{
                Command            = $Command
                Arguments          = @($Command)
                Status             = $Status
                Succeeded          = $Succeeded
                Reason             = $Reason
                Message            = "test message of $Command ($Status)"
                ExitCode           = $ExitCode
                ExpectedMarker     = "K2S-WEBHOOK-AUTH-OK:$Command"
                MarkerFound        = $MarkerFound
                Renewed            = $null
                Warnings           = $Warnings
                RunId              = $RunId
                RunDirectory       = "/var/lib/k2s/webhook-auth/runs/$RunId"
                RemotePid          = $RemotePid
                RemoteProcessState = $RemoteProcessState
                Log                = $Log
                LogTail            = $tail
                LogComplete        = $LogComplete
                ScriptSha256       = ('a' * 64)
                BusyRunId          = $BusyRunId
                BusyPid            = $BusyPid
                Attempt            = $Attempt
                PreviousAttempt    = $PreviousAttempt
            }
        }

        function script:New-TestInconclusiveVerifyResult {
            param([int]$Attempt = 1, [AllowNull()]$PreviousAttempt = $null)
            return New-TestAuthResult -Command 'verify' -Status 'Failed' -Log (New-TestVerifyLog) -Attempt $Attempt -PreviousAttempt $PreviousAttempt
        }
    }

    # Test-safety guard: every channel to a real Hyper-V VM, WMI/CIM, SSH, SCP, PuTTY or wsl.exe is
    # replaced in every module that could reach it. A test that does not mock the call explicitly records a violation
    # and fails, even if the code under test catches the exception.
    $guardModules = [ordered]@{
        $moduleName                     = @('Invoke-CmdOnVmViaSSHKey', 'Invoke-CmdOnControlPlaneViaSSHKey',
            'Invoke-CmdOnControlPlaneViaUserAndPwd', 'Copy-ToRemoteComputerViaSshKey', 'Copy-ToControlPlaneViaSSHKey', 'Copy-FromRemoteComputerViaSSHKey',
            'Copy-FromControlPlaneViaSSHKey', 'Copy-ToRemoteComputerViaUserAndPwd', 'Copy-ToControlPlaneViaUserAndPwd', 'Copy-FromRemoteComputerViaUserAndPwd',
            'Wait-ForSshPossible', 'Wait-ForSSHConnectionToLinuxVMViaSshKey', 'Wait-ForSSHConnectionToLinuxVMViaPwd', 'Copy-ClusterIPWebhookAuthScript',
            'Invoke-ClusterIPWebhookAuth')
        'vm.module'                     = @('Invoke-SSHOnce', 'Invoke-ExeWithAsciiEncoding')
        'clusterip-webhook-auth.module' = @('Invoke-WebhookAuthProcess')
    }
    $guardExternalCommands = @('Get-VM', 'Get-VMIntegrationService', 'Get-VMNetworkAdapter', 'New-VM', 'Start-VM', 'Stop-VM', 'Remove-VM', 'Set-VM',
        'Get-CimInstance', 'Get-CimAssociatedInstance', 'Invoke-CimMethod', 'New-CimSession', 'Get-WmiObject', 'Invoke-WmiMethod', 'Start-Process',
        'ssh.exe', 'scp.exe', 'plink.exe', 'pscp.exe', 'wsl.exe')
    $script:realAccessGuards = @()
    foreach ($guardModule in $guardModules.Keys) {
        $null = Get-Module -Name $guardModule -All -ErrorAction Stop | Select-Object -First 1
        foreach ($command in $guardModules[$guardModule]) {
            $script:realAccessGuards += [pscustomobject]@{ Module = $guardModule; Command = $command; ParameterFilter = $null }
        }
        foreach ($command in $guardExternalCommands) {
            if ($null -ne (Get-Command -Name $command -ErrorAction SilentlyContinue)) {
                $script:realAccessGuards += [pscustomobject]@{ Module = $guardModule; Command = $command; ParameterFilter = $null }
            }
        }
        $script:realAccessGuards += [pscustomobject]@{ Module = $guardModule; Command = 'Get-Command'; ParameterFilter = { "$Name" -match '\A(?:wsl|ssh|scp|plink|pscp)(?:\.exe)?\z' } }
    }
    $global:K2sUnitTestRealAccessViolations = [System.Collections.Generic.List[string]]::new()

    # Installs the guard mocks; called first in the BeforeEach of every Describe so that explicit mocks override them.
    function Enable-UnitTestRealAccessGuard {
        $global:K2sUnitTestRealAccessViolations.Clear()
        foreach ($guard in $script:realAccessGuards) {
            $text = ("`$null = `$global:K2sUnitTestRealAccessViolations.Add('{0}:{1}'); " +
                "throw '[UnitTestGuard] Real call of {1} blocked: unit tests must not reach Hyper-V VMs, WMI/CIM, SSH, SCP, PuTTY or wsl.exe. Mock it explicitly.'") -f $guard.Module, $guard.Command
            $body = [scriptblock]::Create($text)
            if ($null -eq $guard.ParameterFilter) {
                Mock -ModuleName $guard.Module -CommandName $guard.Command -MockWith $body
            }
            else {
                Mock -ModuleName $guard.Module -CommandName $guard.Command -MockWith { Microsoft.PowerShell.Core\Get-Command @PesterBoundParameters }
                Mock -ModuleName $guard.Module -CommandName $guard.Command -MockWith $body -ParameterFilter $guard.ParameterFilter
            }
        }
    }

    function Assert-UnitTestRealAccessGuard {
        $violations = @($global:K2sUnitTestRealAccessViolations)
        $global:K2sUnitTestRealAccessViolations.Clear()
        if ($violations.Count -ne 0) {
            throw "[UnitTestGuard] The test reached a blocked real VM, SSH or wsl.exe channel: $($violations -join ', ')"
        }
    }
}

AfterAll {
    Remove-Variable -Name K2sUnitTestRealAccessViolations -Scope Global -ErrorAction SilentlyContinue
}

Describe 'Unit-test safety guard' -Tag 'unit', 'ci', 'webhook-auth' {
    BeforeEach { Enable-UnitTestRealAccessGuard }
    AfterEach { Assert-UnitTestRealAccessGuard }
    It 'blocks <Command> in <Module>' -ForEach @(
        @{ Module = 'common-setup.module'; Command = 'Invoke-CmdOnVmViaSSHKey'; Invocation = { Invoke-CmdOnVmViaSSHKey -CmdToExecute 'true' -UserName 'remote' -IpAddress '172.19.1.100' } }
        @{ Module = 'common-setup.module'; Command = 'Invoke-CmdOnControlPlaneViaUserAndPwd'; Invocation = { Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute 'true' -RemoteUser 'remote@172.19.1.100' -RemoteUserPwd 'x' } }
        @{ Module = 'common-setup.module'; Command = 'Get-Command'; Invocation = { Get-Command -Name 'wsl.exe' -CommandType Application } }
        @{ Module = 'vm.module'; Command = 'Invoke-SSHOnce'; Invocation = { Invoke-SSHOnce -SshExePath 'ssh.exe' -Params @('-V') } }
        @{ Module = 'clusterip-webhook-auth.module'; Command = 'Invoke-WebhookAuthProcess'; Invocation = { Invoke-WebhookAuthProcess -FilePath 'ssh.exe' -ArgumentList @('-V') -TimeoutSeconds 1 } }
    ) {
        $scriptModule = Get-Module -Name $Module -All | Select-Object -First 1
        { & $scriptModule $Invocation } | Should -Throw "*Real call of $Command blocked*"
        @($global:K2sUnitTestRealAccessViolations) | Should -Be @("$($Module):$Command")
        $global:K2sUnitTestRealAccessViolations.Clear()
    }

    It 'blocks the Hyper-V and CIM cmdlets' {
        $scriptModule = Get-Module -Name 'vm.module' -All | Select-Object -First 1
        $invocations = [ordered]@{
            'Get-VM'                    = { Get-VM -Name 'KubeMaster' -ErrorAction Stop }
            'Get-CimInstance'           = { Get-CimInstance -Namespace 'root\virtualization\v2' -ClassName 'Msvm_ComputerSystem' -ErrorAction Stop }
            'Get-CimAssociatedInstance' = { Get-CimAssociatedInstance -InputObject ([Microsoft.Management.Infrastructure.CimInstance]::new('Msvm_ComputerSystem')) -ErrorAction Stop }
            'Invoke-CimMethod'          = { Invoke-CimMethod -Namespace 'root\virtualization\v2' -ClassName 'Msvm_VirtualSystemManagementService' -MethodName 'GetSummaryInformation' -ErrorAction Stop }
        }
        foreach ($command in $invocations.Keys) {
            if ($null -eq (Get-Command -Name $command -ErrorAction SilentlyContinue)) {
                continue
            }
            { & $scriptModule $invocations[$command] } | Should -Throw "*Real call of $command blocked*"
        }
        $global:K2sUnitTestRealAccessViolations.Clear()
    }

    It 'installs the guard first in the BeforeEach of every Describe of this file' {
        $fileAst = [System.Management.Automation.Language.Parser]::ParseFile((Join-Path $PSScriptRoot 'clusterip-webhook.common-setup.unit.tests.ps1'), [ref]$null, [ref]$null)
        $describes = @($fileAst.EndBlock.Statements | ForEach-Object { $_.PipelineElements } | Where-Object { $_ -is [System.Management.Automation.Language.CommandAst] -and $_.GetCommandName() -eq 'Describe' })
        $describes.Count | Should -BeGreaterThan 4
        foreach ($describe in $describes) {
            $name = $describe.CommandElements[1].Value
            $body = @($describe.CommandElements | Where-Object { $_ -is [System.Management.Automation.Language.ScriptBlockExpressionAst] })[-1].ScriptBlock
            $setups = @($body.EndBlock.Statements | ForEach-Object { $_.PipelineElements } | Where-Object { $_ -is [System.Management.Automation.Language.CommandAst] })
            $beforeEach = @($setups | Where-Object { $_.GetCommandName() -eq 'BeforeEach' })
            $afterEach = @($setups | Where-Object { $_.GetCommandName() -eq 'AfterEach' })
            $beforeEach.Count | Should -Be 1 -Because "Describe '$name' must install the guard"
            $afterEach.Count | Should -Be 1 -Because "Describe '$name' must check the guard"
            $firstStatement = $beforeEach[0].CommandElements[1].ScriptBlock.EndBlock.Statements[0].Extent.Text
            $firstStatement | Should -BeExactly 'Enable-UnitTestRealAccessGuard' -Because "Describe '$name' must install the guard before its explicit mocks"
            $afterEach[0].CommandElements[1].ScriptBlock.EndBlock.Statements[0].Extent.Text | Should -BeExactly 'Assert-UnitTestRealAccessGuard'
        }
    }
}

Describe 'Deploy-ClusterIPWebhook fresh install' -Tag 'unit', 'ci', 'webhook-auth' {
    AfterEach { Assert-UnitTestRealAccessGuard }

    BeforeEach {
        Enable-UnitTestRealAccessGuard
        InModuleScope $moduleName {
            $script:events = [System.Collections.Generic.List[string]]::new()
            $script:logs = [System.Collections.Generic.List[string]]::new()
            $script:consoleLogs = [System.Collections.Generic.List[string]]::new()
            $script:sshCalls = [System.Collections.Generic.List[object]]::new()
            $script:copyCalls = [System.Collections.Generic.List[object]]::new()
            $script:authResults = @{}
            $script:remoteResults = @{}
            $script:configurationListed = $false
            $script:stageError = $null

            Mock Write-Log {
                foreach ($message in @($Messages | Where-Object { $null -ne $_ })) {
                    $script:logs.Add("$message")
                    if ($Console) {
                        $script:consoleLogs.Add("$message")
                    }
                }
            }
            Mock Get-ControlPlaneRemoteUser { 'remote@172.19.1.100' }
            Mock Invoke-CmdOnVmViaSSHKey {
                $script:events.Add("ssh:$CmdToExecute")
                $script:sshCalls.Add([pscustomobject]@{ Command = $CmdToExecute; UserName = $UserName; IpAddress = $IpAddress; Retries = $Retries; IgnoreErrors = [bool]$IgnoreErrors })
                if ($script:remoteResults.ContainsKey($CmdToExecute)) {
                    $configured = $script:remoteResults[$CmdToExecute]
                    if ($configured -is [scriptblock]) {
                        return & $configured
                    }
                    return $configured
                }
                if ($CmdToExecute -ceq 'kubectl get mutatingwebhookconfiguration k2s-webhook --ignore-not-found -o name' -and $script:configurationListed) {
                    return [pscustomobject]@{ Success = $true; Output = @('mutatingwebhookconfiguration.admissionregistration.k8s.io/k2s-webhook'); ExitCode = 0 }
                }
                return [pscustomobject]@{ Success = $true; Output = @(); ExitCode = 0 }
            }
            Mock Copy-ToRemoteComputerViaSshKey {
                $script:events.Add("copy:$(Split-Path -Path $Source -Leaf)")
                $script:copyCalls.Add([pscustomobject]@{ Source = $Source; Target = $Target; UserName = $UserName; IpAddress = $IpAddress })
            }
            Mock Invoke-CmdOnControlPlaneViaUserAndPwd {
                $script:events.Add("pwd:$CmdToExecute")
                [pscustomobject]@{ Success = $true; Output = @(); ExitCode = 0 }
            }
            Mock Copy-ClusterIPWebhookAuthScript {
                $script:events.Add('stage')
                if ($null -ne $script:stageError) {
                    throw $script:stageError
                }
                [pscustomobject]@{ SourcePath = 'C:\k\clusterip-webhook-auth.sh'; Sha256 = ('b' * 64); RemotePath = '/var/lib/k2s/webhook-auth/clusterip-webhook-auth.sh'; Size = 1024 }
            }
            Mock Invoke-ClusterIPWebhookAuth {
                $script:events.Add("auth:$Command")
                $configured = $script:authResults[$Command]
                if ($configured -is [scriptblock]) {
                    return & $configured
                }
                if ($null -ne $configured) {
                    return $configured
                }
                return New-TestAuthResult -Command $Command
            }
        }
    }

    Context 'successful installation' {
        It 'runs every step exactly once in the required order and reports success only at the end' {
            InModuleScope $moduleName {
                Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote'

                @($script:events) | Should -Be @(
                    'ssh:mkdir -p /tmp/clusterip-webhook',
                    'copy:namespace.yaml',
                    'copy:rbac.yaml',
                    'copy:webhook-config.yaml',
                    'copy:deployment.yaml',
                    'ssh:kubectl wait --for=condition=Ready node --all --timeout=120s',
                    'ssh:kubectl apply -f /tmp/clusterip-webhook/namespace.yaml',
                    'ssh:kubectl apply -f /tmp/clusterip-webhook/rbac.yaml',
                    'stage',
                    'auth:provision',
                    'auth:ensure-apiserver',
                    'auth:publish',
                    'ssh:kubectl get mutatingwebhookconfiguration k2s-webhook --ignore-not-found -o name',
                    'ssh:kubectl apply -f /tmp/clusterip-webhook/webhook-config.yaml',
                    'ssh:kubectl apply -f /tmp/clusterip-webhook/deployment.yaml',
                    'ssh:kubectl rollout status deployment/clusterip-webhook -n k2s-webhook --timeout=120s',
                    'auth:verify',
                    'ssh:rm -rf /tmp/clusterip-webhook'
                )
                $script:logs[$script:logs.Count - 1] | Should -BeExactly '[ClusterIP-Webhook] ClusterIP webhook deployed successfully'
                $script:logs | Should -Contain '[ClusterIP-Webhook] kube-apiserver authenticates to the webhook with a client certificate'
                @($script:consoleLogs) | Should -Be @(
                    '[ClusterIP-Webhook] Deploying clusterip-webhook components',
                    '[ClusterIP-Webhook] ClusterIP webhook deployed successfully'
                )
                Should -Invoke Invoke-ClusterIPWebhookAuth -Times 4 -Exactly
                Should -Invoke Copy-ClusterIPWebhookAuthScript -Times 1 -Exactly
            }
        }

        It 'runs <Before> before <After>' -ForEach $orderCases {
            InModuleScope $moduleName -Parameters @{ Before = $Before; After = $After } {
                param($Before, $After)
                Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote'

                $events = @($script:events)
                @($events | Where-Object { $_ -ceq $Before }).Count | Should -Be 1
                @($events | Where-Object { $_ -ceq $After }).Count | Should -Be 1
                [array]::IndexOf($events, $Before) | Should -BeLessThan ([array]::IndexOf($events, $After))
            }
        }

        It 'uses only the SSH key of the control-plane node and never the password path' {
            InModuleScope $moduleName {
                Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' -UserPwd ''

                Should -Invoke Invoke-CmdOnControlPlaneViaUserAndPwd -Times 0 -Exactly
                $script:sshCalls.Count | Should -Be 9
                foreach ($call in $script:sshCalls) {
                    $call.UserName | Should -BeExactly 'remote'
                    $call.IpAddress | Should -BeExactly '172.19.1.100'
                }
                @($script:sshCalls | Where-Object { $_.IgnoreErrors }).Command | Should -Be @('rm -rf /tmp/clusterip-webhook')
            }
        }

        It 'copies the repository manifests to the control-plane node' {
            InModuleScope $moduleName -Parameters @{ ManifestDir = $manifestDir } {
                param($ManifestDir)
                Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote'

                $script:copyCalls.Count | Should -Be 4
                foreach ($call in $script:copyCalls) {
                    $leaf = Split-Path -Path $call.Source -Leaf
                    [IO.Path]::GetFullPath($call.Source) | Should -BeExactly ([IO.Path]::GetFullPath((Join-Path $ManifestDir $leaf)))
                    Test-Path -LiteralPath $call.Source -PathType Leaf | Should -BeTrue
                    $call.Target | Should -BeExactly "/tmp/clusterip-webhook/$leaf"
                    $call.UserName | Should -BeExactly 'remote'
                    $call.IpAddress | Should -BeExactly '172.19.1.100'
                }
            }
        }
    }
    Context 'MutatingWebhookConfiguration' {
        It 'does not re-apply an existing configuration, so the caBundle injected by init-cert is preserved' {
            InModuleScope $moduleName {
                $script:configurationListed = $true
                Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote'

                $script:events | Should -Not -Contain 'ssh:kubectl apply -f /tmp/clusterip-webhook/webhook-config.yaml'
                $script:events | Should -Contain 'ssh:kubectl apply -f /tmp/clusterip-webhook/deployment.yaml'
                @($script:logs -like '[[]ClusterIP-Webhook] MutatingWebhookConfiguration already exists * skipping to preserve caBundle') | Should -HaveCount 1
                $script:events | Should -Contain 'auth:verify'
            }
        }

        It 'decides from the query output and not from a stale LASTEXITCODE (<StaleExitCode>, listed: <Listed>)' -ForEach @(
            @{ StaleExitCode = 1; Listed = $false }
            @{ StaleExitCode = 0; Listed = $false }
            @{ StaleExitCode = 1; Listed = $true }
            @{ StaleExitCode = 0; Listed = $true }
        ) {
            InModuleScope $moduleName -Parameters @{ StaleExitCode = $StaleExitCode; Listed = $Listed } {
                param($StaleExitCode, $Listed)
                $script:configurationListed = $Listed
                $global:LASTEXITCODE = $StaleExitCode
                Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote'

                ($script:events -contains 'ssh:kubectl apply -f /tmp/clusterip-webhook/webhook-config.yaml') | Should -Be (-not $Listed)
            }
        }

        It 'aborts before the Deployment if the configuration cannot be queried' {
            InModuleScope $moduleName {
                $script:remoteResults['kubectl get mutatingwebhookconfiguration k2s-webhook --ignore-not-found -o name'] = [pscustomobject]@{ Success = $false; Output = @('The connection to the server was refused'); ExitCode = 1 }

                { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw '*Remote command failed*kubectl get mutatingwebhookconfiguration*'
                $script:events | Should -Not -Contain 'ssh:kubectl apply -f /tmp/clusterip-webhook/webhook-config.yaml'
                $script:events | Should -Not -Contain 'ssh:kubectl apply -f /tmp/clusterip-webhook/deployment.yaml'
                $script:events | Should -Not -Contain 'auth:verify'
                Should -Invoke Invoke-CmdOnVmViaSSHKey -Times 1 -Exactly -ParameterFilter { $CmdToExecute -like 'kubectl get mutatingwebhookconfiguration*' -and $Retries -eq 3 }
            }
        }

        It 'recognizes the configuration only by its exact name (<Name>)' -ForEach @(
            @{ Name = 'listed'; Output = @('mutatingwebhookconfiguration.admissionregistration.k8s.io/k2s-webhook'); Expected = $true }
            @{ Name = 'listed with CRLF and spaces'; Output = @("  mutatingwebhookconfiguration.admissionregistration.k8s.io/k2s-webhook  `r`n"); Expected = $true }
            @{ Name = 'listed after a warning'; Output = @('Warning: something is deprecated', 'mutatingwebhookconfiguration.admissionregistration.k8s.io/k2s-webhook'); Expected = $true }
            @{ Name = 'listed in a multi-line string'; Output = @("Warning: x`nmutatingwebhookconfiguration.admissionregistration.k8s.io/k2s-webhook"); Expected = $true }
            @{ Name = 'empty'; Output = @(); Expected = $false }
            @{ Name = 'null'; Output = $null; Expected = $false }
            @{ Name = 'other configuration'; Output = @('mutatingwebhookconfiguration.admissionregistration.k8s.io/k2s-webhook-old'); Expected = $false }
            @{ Name = 'other case'; Output = @('mutatingwebhookconfiguration.admissionregistration.k8s.io/K2S-webhook'); Expected = $false }
            @{ Name = 'error text'; Output = @('Error from server (NotFound): mutatingwebhookconfigurations.admissionregistration.k8s.io "k2s-webhook" not found'); Expected = $false }
        ) {
            InModuleScope $moduleName -Parameters @{ Output = $Output; Expected = $Expected } {
                param($Output, $Expected)
                Test-ClusterIPWebhookConfigurationListed -Output $Output | Should -Be $Expected
            }
        }
    }

    Context 'strict remote command wrapper' {
        It 'throws with the exit code and the last 20 output lines when Success is false' {
            InModuleScope $moduleName {
                $script:remoteResults['false-command'] = [pscustomobject]@{ Success = $false; Output = @(1..25 | ForEach-Object { "line $_" }); ExitCode = 7 }

                $failure = { Invoke-ClusterIPWebhookRemoteCommand -Command 'false-command' -UserName 'remote' -IpAddress '172.19.1.100' } | Should -Throw -PassThru
                $message = $failure.Exception.Message
                $message | Should -BeLike "*Remote command failed on 'remote@172.19.1.100' (exit code: 7): false-command*"
                $lines = $message -split "`n"
                $lines | Should -Contain 'Output (last 20 lines):'
                $lines | Should -Contain 'line 6'
                $lines | Should -Contain 'line 25'
                $lines | Should -Not -Contain 'line 5'
            }
        }

        It 'treats a result without a boolean Success = true as a failure (<Name>)' -ForEach @(
            @{ Name = 'no result'; Result = $null; ExitCode = 'none' }
            @{ Name = 'missing Success'; Result = [pscustomobject]@{ Output = @(); ExitCode = 0 }; ExitCode = '0' }
            @{ Name = 'Success as text'; Result = [pscustomobject]@{ Success = 'True'; Output = @(); ExitCode = 0 }; ExitCode = '0' }
            @{ Name = 'Success as number'; Result = [pscustomobject]@{ Success = 1; Output = @(); ExitCode = 0 }; ExitCode = '0' }
            @{ Name = 'Success null'; Result = [pscustomobject]@{ Success = $null; Output = @(); ExitCode = $null }; ExitCode = 'none' }
        ) {
            InModuleScope $moduleName -Parameters @{ Result = $Result; ExitCode = $ExitCode } {
                param($Result, $ExitCode)
                $script:remoteResults['odd-command'] = { $Result }.GetNewClosure()

                { Invoke-ClusterIPWebhookRemoteCommand -Command 'odd-command' -UserName 'remote' -IpAddress '172.19.1.100' } |
                    Should -Throw "*Remote command failed on 'remote@172.19.1.100' (exit code: $ExitCode): odd-command*"
            }
        }

        It 'only logs a failure with -IgnoreErrors and passes Retries and IgnoreErrors through' {
            InModuleScope $moduleName {
                $script:remoteResults['cleanup'] = [pscustomobject]@{ Success = $false; Output = @('rm: cannot remove'); ExitCode = 1 }

                { Invoke-ClusterIPWebhookRemoteCommand -Command 'cleanup' -UserName 'remote' -IpAddress '172.19.1.100' -Retries 2 -IgnoreErrors } | Should -Not -Throw
                @($script:logs | Where-Object { $_ -like "*Remote command failed on 'remote@172.19.1.100' (exit code: 1): cleanup*Ignored." }).Count | Should -Be 1
                Should -Invoke Invoke-CmdOnVmViaSSHKey -Times 1 -Exactly -ParameterFilter { $CmdToExecute -ceq 'cleanup' -and $Retries -eq 2 -and $IgnoreErrors }
            }
        }

        It 'returns the result only with -PassThru' {
            InModuleScope $moduleName {
                $script:remoteResults['query'] = [pscustomobject]@{ Success = $true; Output = @('value'); ExitCode = 0 }

                $result = Invoke-ClusterIPWebhookRemoteCommand -Command 'query' -UserName 'remote' -IpAddress '172.19.1.100' -PassThru
                $result.Output | Should -Be @('value')
                Invoke-ClusterIPWebhookRemoteCommand -Command 'query' -UserName 'remote' -IpAddress '172.19.1.100' | Should -BeNullOrEmpty
            }
        }

        It 'aborts the installation when <Command> fails and runs none of the later steps' -ForEach @(
            @{ Command = 'mkdir -p /tmp/clusterip-webhook'; Later = 'copy:namespace.yaml' }
            @{ Command = 'kubectl wait --for=condition=Ready node --all --timeout=120s'; Later = 'ssh:kubectl apply -f /tmp/clusterip-webhook/namespace.yaml' }
            @{ Command = 'kubectl apply -f /tmp/clusterip-webhook/namespace.yaml'; Later = 'stage' }
            @{ Command = 'kubectl apply -f /tmp/clusterip-webhook/rbac.yaml'; Later = 'stage' }
            @{ Command = 'kubectl apply -f /tmp/clusterip-webhook/webhook-config.yaml'; Later = 'ssh:kubectl apply -f /tmp/clusterip-webhook/deployment.yaml' }
            @{ Command = 'kubectl apply -f /tmp/clusterip-webhook/deployment.yaml'; Later = 'ssh:kubectl rollout status deployment/clusterip-webhook -n k2s-webhook --timeout=120s' }
            @{ Command = 'kubectl rollout status deployment/clusterip-webhook -n k2s-webhook --timeout=120s'; Later = 'auth:verify' }
        ) {
            InModuleScope $moduleName -Parameters @{ Command = $Command; Later = $Later } {
                param($Command, $Later)
                $script:remoteResults[$Command] = [pscustomobject]@{ Success = $false; Output = @('injected failure'); ExitCode = 1 }

                { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw "*Remote command failed on 'remote@172.19.1.100' (exit code: 1): $Command*injected failure*"
                $script:events | Should -Not -Contain $Later
                $script:events | Should -Not -Contain 'auth:verify'
                @($script:logs | Where-Object { $_ -like '*deployed successfully*' }).Count | Should -Be 0
            }
        }

        It 'still succeeds when only the removal of the temporary manifests fails' {
            InModuleScope $moduleName {
                $script:remoteResults['rm -rf /tmp/clusterip-webhook'] = [pscustomobject]@{ Success = $false; Output = @('rm: busy'); ExitCode = 1 }

                { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Not -Throw
                @($script:logs | Where-Object { $_ -like '*deployed successfully*' }).Count | Should -Be 1
            }
        }
    }

    Context 'credentials and target' {
        It 'rejects password-based remote execution before any remote operation' {
            InModuleScope $moduleName {
                { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' -UserPwd 'secret' } | Should -Throw '*Password-based remote execution is not supported*Installation aborted.'
                $script:events.Count | Should -Be 0
                Should -Invoke Invoke-CmdOnControlPlaneViaUserAndPwd -Times 0 -Exactly
                Should -Invoke Invoke-CmdOnVmViaSSHKey -Times 0 -Exactly
            }
        }

        It 'does not include the password in the error message' {
            InModuleScope $moduleName {
                $failure = { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' -UserPwd 'p4ssw0rd-value' } | Should -Throw -PassThru
                $failure.Exception.Message | Should -Not -BeLike '*p4ssw0rd-value*'
            }
        }

        It 'rejects a node other than the control-plane node (<UserName>@<IpAddress>)' -ForEach @(
            @{ UserName = 'other'; IpAddress = '172.19.1.100' }
            @{ UserName = 'remote'; IpAddress = '172.19.1.101' }
            @{ UserName = 'Remote'; IpAddress = '172.19.1.100' }
        ) {
            InModuleScope $moduleName -Parameters @{ UserName = $UserName; IpAddress = $IpAddress } {
                param($UserName, $IpAddress)
                { Deploy-ClusterIPWebhook -IpAddress $IpAddress -UserName $UserName } | Should -Throw "*set up only on the K2s control-plane node 'remote@172.19.1.100', not on '$UserName@$IpAddress'*"
                $script:events.Count | Should -Be 0
            }
        }
    }
    Context 'results of clusterip-webhook-auth.sh' {
        It 'aborts on <Status> of <Command> without retrying and without running later steps' -ForEach $statusCases {
            InModuleScope $moduleName -Parameters @{ Command = $Command; Status = $Status; Pattern = $Pattern } {
                param($Command, $Status, $Pattern)
                $script:authResults[$Command] = New-TestAuthResult -Command $Command -Status $Status -BusyRunId 'run-other' -BusyPid 77

                $failure = { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw -PassThru
                $message = $failure.Exception.Message
                $message | Should -BeLike "*$Pattern*"
                $message | Should -BeLike '`[ClusterIP-Webhook`] *Installation aborted; no automatic rollback is performed.*'
                $message | Should -BeLike "*RunId: run-$Command-1*"
                $message | Should -BeLike "*RunDirectory: /var/lib/k2s/webhook-auth/runs/run-$Command-1*"

                @($script:events | Where-Object { $_ -ceq "auth:$Command" }).Count | Should -Be 1
                $commands = @('provision', 'ensure-apiserver', 'publish', 'verify')
                foreach ($later in $commands[([array]::IndexOf($commands, $Command) + 1)..3]) {
                    $script:events | Should -Not -Contain "auth:$later"
                }
                $script:events | Should -Not -Contain 'ssh:kubectl apply -f /tmp/clusterip-webhook/webhook-config.yaml'
                $script:events | Should -Not -Contain 'ssh:kubectl apply -f /tmp/clusterip-webhook/deployment.yaml'
                $script:events | Should -Not -Contain 'ssh:rm -rf /tmp/clusterip-webhook'
                @($script:logs | Where-Object { $_ -like '*deployed successfully*' }).Count | Should -Be 0
            }
        }

        It 'names the run that holds the lock when the result is Busy and does not retry' {
            InModuleScope $moduleName {
                $script:authResults['provision'] = New-TestAuthResult -Command 'provision' -Status 'Busy' -Reason 'RunInProgress' -ExitCode $null -BusyRunId 'run-holder' -BusyPid 31337

                { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw '*another run holds the lock on the control-plane node (run run-holder, PID 31337). It is not retried*'
                Should -Invoke Invoke-ClusterIPWebhookAuth -Times 1 -Exactly
            }
        }

        It 'preserves RunId, RemotePid, RunDirectory and the log tail of an Unknown outcome and forbids a rerun' {
            InModuleScope $moduleName {
                $script:authResults['ensure-apiserver'] = New-TestAuthResult -Command 'ensure-apiserver' -Status 'Unknown' -Reason 'InvalidRemoteState' -RunId 'run-7f3a' -RemotePid 9876 -RemoteProcessState 'Running' -LogComplete $false -Log @('[ClusterIPWebhookAuth] step one', '[ClusterIPWebhookAuth] updated manifest; waiting')

                $failure = { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw -PassThru
                $lines = $failure.Exception.Message -split "`n"
                $lines[0] | Should -BeLike "*The outcome of clusterip-webhook-auth.sh ensure-apiserver is unknown (status 'Unknown'). Do NOT rerun the installation or the command*Installation aborted; no automatic rollback is performed."
                $lines | Should -Contain '  Status: Unknown (InvalidRemoteState)'
                $lines | Should -Contain '  RunId: run-7f3a'
                $lines | Should -Contain '  RemotePid: 9876'
                $lines | Should -Contain '  RunDirectory: /var/lib/k2s/webhook-auth/runs/run-7f3a'
                $lines | Should -Contain '  RemoteProcessState: Running'
                $lines | Should -Contain '  Exit code: <none>'
                $lines | Should -Contain '    [ClusterIPWebhookAuth] updated manifest; waiting'
                Should -Invoke Invoke-ClusterIPWebhookAuth -Times 2 -Exactly
                $script:events | Should -Not -Contain 'auth:publish'
            }
        }

        It 'reports exit code 5 (recovered) and exit code 6 (recovery unconfirmed) distinctly' {
            InModuleScope $moduleName {
                $script:authResults['ensure-apiserver'] = New-TestAuthResult -Command 'ensure-apiserver' -Status 'Recovered'
                $recovered = ({ Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw -PassThru).Exception.Message
                $script:authResults['ensure-apiserver'] = New-TestAuthResult -Command 'ensure-apiserver' -Status 'RecoveryUnconfirmed'
                $unconfirmed = ({ Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw -PassThru).Exception.Message

                $recovered | Should -BeLike '*failed (exit code 5)*The original kube-apiserver manifest was restored and the recovery of kube-apiserver was confirmed. Webhook client authentication is NOT active.*'
                $recovered | Should -Not -BeLike '*Manual recovery*'
                $recovered | Should -BeLike '*ERROR: kube-apiserver did not become ready with the admission configuration; restoring the previous manifest*'
                $unconfirmed | Should -BeLike '*failed (exit code 6) and the recovery of kube-apiserver could NOT be confirmed. Manual recovery is required*'
                $unconfirmed | Should -BeLike "*'sudo cp -p /etc/kubernetes/k2s-webhook-auth-backup/kube-apiserver.yaml /etc/kubernetes/manifests/kube-apiserver.yaml'*"
                $unconfirmed | Should -Not -BeLike '*recovery of kube-apiserver was confirmed*'
                ($recovered -split "`n")[0] | Should -Not -Be (($unconfirmed -split "`n")[0])
                $script:events | Should -Not -Contain 'auth:publish'
            }
        }

        It 'treats an exception of the helper as an unknown outcome' {
            InModuleScope $moduleName {
                $script:authResults['ensure-apiserver'] = { throw 'SSH connection reset' }

                { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw '*clusterip-webhook-auth.sh ensure-apiserver could not be run to completion: SSH connection reset Its outcome is unknown. Do NOT rerun the installation*Installation aborted; no automatic rollback is performed.'
                $script:events | Should -Not -Contain 'auth:publish'
            }
        }

        It 'aborts before provisioning when the script cannot be staged' {
            InModuleScope $moduleName {
                $script:stageError = 'SHA-256 of the staged script does not match'

                { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw '*Cannot stage clusterip-webhook-auth.sh on the control-plane node: SHA-256 of the staged script does not match Installation aborted; no automatic rollback is performed.'
                Should -Invoke Invoke-ClusterIPWebhookAuth -Times 0 -Exactly
            }
        }

        It 'treats Succeeded without proof of success as unknown (<Name>)' -ForEach @(
            @{ Name = 'marker missing'; Succeeded = $true; MarkerFound = $false }
            @{ Name = 'Succeeded false'; Succeeded = $false; MarkerFound = $true }
            @{ Name = 'Succeeded as text'; Succeeded = 'True'; MarkerFound = $true }
            @{ Name = 'MarkerFound null'; Succeeded = $true; MarkerFound = $null }
        ) {
            InModuleScope $moduleName -Parameters @{ Succeeded = $Succeeded; MarkerFound = $MarkerFound } {
                param($Succeeded, $MarkerFound)
                $script:authResults['publish'] = New-TestAuthResult -Command 'publish' -Succeeded $Succeeded -MarkerFound $MarkerFound

                { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw "*The outcome of clusterip-webhook-auth.sh publish is unknown (status 'Unknown'). Do NOT rerun*"
                $script:events | Should -Not -Contain 'ssh:kubectl apply -f /tmp/clusterip-webhook/deployment.yaml'
            }
        }

        It 'rejects the result of another command' {
            InModuleScope $moduleName {
                $script:authResults['provision'] = New-TestAuthResult -Command 'publish'

                { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw "*Expected the result of clusterip-webhook-auth.sh provision, but got the result of 'publish'. Installation aborted*"
            }
        }

        It 'rejects <Name> as an unknown outcome' -ForEach @(
            @{ Name = 'no result'; Multiple = $false }
            @{ Name = 'two results'; Multiple = $true }
        ) {
            InModuleScope $moduleName -Parameters @{ Multiple = $Multiple } {
                param($Multiple)
                if ($Multiple) {
                    $results = @((New-TestAuthResult -Command 'provision'), (New-TestAuthResult -Command 'provision'))
                    $script:authResults['provision'] = { $results }.GetNewClosure()
                }
                else {
                    $script:authResults['provision'] = { }
                }

                { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw '*clusterip-webhook-auth.sh provision returned no single result; its outcome is unknown. Do NOT rerun*'
                $script:events | Should -Not -Contain 'auth:ensure-apiserver'
            }
        }

        It 'rejects an unrecognized status as unknown' {
            InModuleScope $moduleName {
                $script:authResults['provision'] = New-TestAuthResult -Command 'provision' -Status 'SomethingNew'

                { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw "*is unknown (status 'SomethingNew'). Do NOT rerun*"
            }
        }

        It 'logs warnings and a success that needed the internal repetition of the helper' {
            InModuleScope $moduleName {
                $first = New-TestAuthResult -Command 'provision' -Status 'Failed' -RunId 'run-first'
                $script:authResults['provision'] = New-TestAuthResult -Command 'provision' -Attempt 2 -PreviousAttempt $first -Warnings @('client certificate expires in 20 days')

                Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote'
                $script:logs | Should -Contain '[ClusterIP-Webhook] clusterip-webhook-auth.sh provision reported: client certificate expires in 20 days'
                $script:logs | Should -Contain '[ClusterIP-Webhook] clusterip-webhook-auth.sh provision succeeded only when repeated; the first attempt (run run-first) ended with Failed (CommandFailed), exit code 1'
                $script:consoleLogs | Should -Not -Contain '[ClusterIP-Webhook] clusterip-webhook-auth.sh provision reported: client certificate expires in 20 days'
                $script:consoleLogs | Should -Not -Contain '[ClusterIP-Webhook] clusterip-webhook-auth.sh provision succeeded only when repeated; the first attempt (run run-first) ended with Failed (CommandFailed), exit code 1'
                Should -Invoke Invoke-ClusterIPWebhookAuth -Times 1 -Exactly -ParameterFilter { $Command -ceq 'provision' }
            }
        }
    }
    Context 'verification and its single repetition' {
        It 'accepts one repetition of an inconclusive verification whose run has exited' {
            InModuleScope $moduleName {
                $script:authResults['verify'] = New-TestAuthResult -Command 'verify' -Attempt 2 -RunId 'run-second' -PreviousAttempt (New-TestInconclusiveVerifyResult)

                Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote'
                $script:logs | Should -Contain '[ClusterIP-Webhook] The first verification (run run-verify-1) was inconclusive and has exited; it was repeated once (run run-second)'
                $script:consoleLogs | Should -Not -Contain '[ClusterIP-Webhook] The first verification (run run-verify-1) was inconclusive and has exited; it was repeated once (run run-second)'
                Should -Invoke Invoke-ClusterIPWebhookAuth -Times 1 -Exactly -ParameterFilter { $Command -ceq 'verify' }
                $script:logs[$script:logs.Count - 1] | Should -BeLike '*deployed successfully*'
            }
        }

        It 'aborts when the repeated verification is inconclusive again' {
            InModuleScope $moduleName {
                $script:authResults['verify'] = New-TestInconclusiveVerifyResult -Attempt 2 -PreviousAttempt (New-TestInconclusiveVerifyResult)

                { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw '*The webhook verification was inconclusive twice; it is not repeated again. Installation aborted; no automatic rollback is performed.*'
                Should -Invoke Invoke-ClusterIPWebhookAuth -Times 1 -Exactly -ParameterFilter { $Command -ceq 'verify' }
                @($script:logs | Where-Object { $_ -like '*deployed successfully*' }).Count | Should -Be 0
            }
        }

        It 'aborts when an inconclusive verification is followed by unauthenticated-accepted' {
            InModuleScope $moduleName {
                $script:authResults['verify'] = New-TestAuthResult -Command 'verify' -Status 'Failed' -Attempt 2 -PreviousAttempt (New-TestInconclusiveVerifyResult)

                $failure = { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw -PassThru
                $failure.Exception.Message | Should -BeLike '*clusterip-webhook-auth.sh verify failed. Installation aborted*'
                $failure.Exception.Message | Should -BeLike '*ERROR: verification failed (unauthenticated-accepted)*'
            }
        }

        It 'aborts when a verification ending with a single inconclusive result was not repeated' {
            InModuleScope $moduleName {
                $script:authResults['verify'] = New-TestInconclusiveVerifyResult

                { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw '*The webhook verification was inconclusive and was not repeated. Installation aborted*'
            }
        }

        It 'never accepts a repetition after <Name>, even if the repetition succeeded' -ForEach $notInconclusiveVerifyCases {
            InModuleScope $moduleName -Parameters @{ Fixture = $Fixture; Category = $Category } {
                param($Fixture, $Category)
                $log = if ($null -ne $Fixture) { @($script:testScriptLogs[$Fixture]) } else { New-TestVerifyLog -Category $Category -Detail 'test detail' }
                $first = New-TestAuthResult -Command 'verify' -Status 'Failed' -Log $log -RunId 'run-first'
                $script:authResults['verify'] = New-TestAuthResult -Command 'verify' -Attempt 2 -PreviousAttempt $first

                $failure = { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw -PassThru
                $message = $failure.Exception.Message
                $message | Should -BeLike '*only an explicitly inconclusive verification whose run has exited may be repeated; other verification failures are never retried. Installation aborted*'
                $message | Should -BeLike '*First attempt:*RunId: run-first*Repeated attempt:*RunId: run-verify-2*'
                $message | Should -BeLike "*verification failed ($(if ($null -ne $Fixture) { 'unauthenticated-accepted' } else { $Category }))*"
                Should -Invoke Invoke-ClusterIPWebhookAuth -Times 1 -Exactly -ParameterFilter { $Command -ceq 'verify' }
                @($script:logs | Where-Object { $_ -like '*deployed successfully*' }).Count | Should -Be 0
            }
        }

        It 'aborts on a single <Name> failure without repeating it' -ForEach $notInconclusiveVerifyCases {
            InModuleScope $moduleName -Parameters @{ Fixture = $Fixture; Category = $Category } {
                param($Fixture, $Category)
                $log = if ($null -ne $Fixture) { @($script:testScriptLogs[$Fixture]) } else { New-TestVerifyLog -Category $Category -Detail 'test detail' }
                $script:authResults['verify'] = New-TestAuthResult -Command 'verify' -Status 'Failed' -Log $log

                { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw '*clusterip-webhook-auth.sh verify failed. Installation aborted*'
                Should -Invoke Invoke-ClusterIPWebhookAuth -Times 1 -Exactly -ParameterFilter { $Command -ceq 'verify' }
            }
        }

        It 'does not accept a repetition when the first attempt <Name>' -ForEach @(
            @{ Name = 'may still be running'; Property = 'RemoteProcessState'; Value = 'Running' }
            @{ Name = 'has no process state'; Property = 'RemoteProcessState'; Value = $null }
            @{ Name = 'has an incomplete log'; Property = 'LogComplete'; Value = $false }
            @{ Name = 'has a non-boolean LogComplete'; Property = 'LogComplete'; Value = 'True' }
            @{ Name = 'has no exit code'; Property = 'ExitCode'; Value = $null }
            @{ Name = 'was interrupted'; Property = 'ExitCode'; Value = 130 }
            @{ Name = 'has exit code 4'; Property = 'ExitCode'; Value = 4 }
            @{ Name = 'is Unknown'; Property = 'Status'; Value = 'Unknown' }
            @{ Name = 'is Busy'; Property = 'Status'; Value = 'Busy' }
            @{ Name = 'was locked'; Property = 'Reason'; Value = 'Locked' }
            @{ Name = 'belongs to another command'; Property = 'Command'; Value = 'publish' }
            @{ Name = 'is not the first attempt'; Property = 'Attempt'; Value = 2 }
            @{ Name = 'has a previous attempt itself'; Property = 'PreviousAttempt'; Value = 'nested' }
        ) {
            InModuleScope $moduleName -Parameters @{ Property = $Property; Value = $Value } {
                param($Property, $Value)
                $first = New-TestInconclusiveVerifyResult
                if ("$Value" -ceq 'nested') {
                    $Value = New-TestInconclusiveVerifyResult
                }
                $first.$Property = $Value
                $script:authResults['verify'] = New-TestAuthResult -Command 'verify' -Attempt 2 -PreviousAttempt $first

                { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw '*only an explicitly inconclusive verification whose run has exited may be repeated*'
                @($script:logs | Where-Object { $_ -like '*deployed successfully*' }).Count | Should -Be 0
            }
        }

        It 'does not accept a third attempt' {
            InModuleScope $moduleName {
                $script:authResults['verify'] = New-TestAuthResult -Command 'verify' -Attempt 3 -PreviousAttempt (New-TestInconclusiveVerifyResult)

                { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw '*only an explicitly inconclusive verification whose run has exited may be repeated*'
            }
        }

        It 'does not treat <Name> as inconclusive' -ForEach @(
            @{ Name = 'lock contention'; Log = @('[ClusterIPWebhookAuth] ERROR: another clusterip-webhook-auth.sh run holds the lock', 'K2S-WEBHOOK-AUTH-VERIFY:inconclusive') }
            @{ Name = 'the default result without a verification error'; Log = @('[ClusterIPWebhookAuth] ERROR: kubectl failed', 'K2S-WEBHOOK-AUTH-VERIFY:inconclusive') }
            @{ Name = 'an inconclusive error that is not the last verification error'; Log = @('[ClusterIPWebhookAuth] ERROR: verification failed (inconclusive): x', '[ClusterIPWebhookAuth] ERROR: verification failed (webhook-unavailable): y', 'K2S-WEBHOOK-AUTH-VERIFY:inconclusive') }
            @{ Name = 'an inconclusive error with another result'; Log = @('[ClusterIPWebhookAuth] ERROR: verification failed (inconclusive): x', 'K2S-WEBHOOK-AUTH-VERIFY:webhook-unavailable') }
            @{ Name = 'a result line that is not the last line'; Log = @('[ClusterIPWebhookAuth] ERROR: verification failed (inconclusive): x', 'K2S-WEBHOOK-AUTH-VERIFY:inconclusive', 'trailing output') }
            @{ Name = 'another case'; Log = @('[ClusterIPWebhookAuth] ERROR: verification failed (Inconclusive): x', 'K2S-WEBHOOK-AUTH-VERIFY:Inconclusive') }
            @{ Name = 'an empty log'; Log = @() }
        ) {
            InModuleScope $moduleName -Parameters @{ Log = $Log } {
                param($Log)
                $first = New-TestAuthResult -Command 'verify' -Status 'Failed' -Log $Log
                Test-ClusterIPWebhookVerifyInconclusive -Result $first | Should -BeFalse
                $script:authResults['verify'] = New-TestAuthResult -Command 'verify' -Attempt 2 -PreviousAttempt $first

                { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw '*only an explicitly inconclusive verification whose run has exited may be repeated*'
            }
        }

        It 'treats an inconclusive verification as inconclusive only if every condition holds' {
            InModuleScope $moduleName {
                Test-ClusterIPWebhookVerifyInconclusive -Result (New-TestInconclusiveVerifyResult) | Should -BeTrue
                Test-ClusterIPWebhookVerifyInconclusive -Result (New-TestAuthResult -Command 'verify' -Status 'Failed' -Log @((New-TestVerifyLog) + @('', ''))) | Should -BeTrue
                Test-ClusterIPWebhookVerifyInconclusive -Result $null | Should -BeFalse
                Test-ClusterIPWebhookVerifyInconclusive -Result @((New-TestInconclusiveVerifyResult), (New-TestInconclusiveVerifyResult)) | Should -BeFalse
                Test-ClusterIPWebhookVerifyInconclusive -Result (New-TestAuthResult -Command 'verify') | Should -BeFalse
                Test-ClusterIPWebhookVerifyInconclusive -Result (New-TestAuthResult -Command 'verify' -Status 'Failed') | Should -BeFalse
            }
        }

        It 'aborts on <Status> of verify without repeating it' -ForEach @(
            @{ Status = 'Busy'; Pattern = '*another run holds the lock*It is not retried*' }
            @{ Status = 'Unknown'; Pattern = "*The outcome of clusterip-webhook-auth.sh verify is unknown (status 'Unknown'). Do NOT rerun*" }
            @{ Status = 'StagingFailed'; Pattern = '*could not be staged for verify*' }
            @{ Status = 'NotStarted'; Pattern = '*verify did not start on the control-plane node*' }
        ) {
            InModuleScope $moduleName -Parameters @{ Status = $Status; Pattern = $Pattern } {
                param($Status, $Pattern)
                $script:authResults['verify'] = New-TestAuthResult -Command 'verify' -Status $Status -Log (New-TestVerifyLog)

                { Deploy-ClusterIPWebhook -IpAddress '172.19.1.100' -UserName 'remote' } | Should -Throw $Pattern
                Should -Invoke Invoke-ClusterIPWebhookAuth -Times 1 -Exactly -ParameterFilter { $Command -ceq 'verify' }
                @($script:logs | Where-Object { $_ -like '*deployed successfully*' }).Count | Should -Be 0
            }
        }
    }
}

Describe 'Strict SSH of the webhook client authentication helper' -Tag 'unit', 'ci', 'webhook-auth' {
    BeforeEach { Enable-UnitTestRealAccessGuard }
    AfterEach { Assert-UnitTestRealAccessGuard }

    It 'verifies the control-plane host key strictly against the known_hosts files of the account and never weakens the check' {
        InModuleScope $moduleName -Parameters @{ HelperPath = $helperModulePath } {
            param($HelperPath)
            # The guard mocks Copy-ClusterIPWebhookAuthScript in this scope; resolve the helper module itself.
            $helper = Get-Module -Name 'clusterip-webhook-auth.module' -All | Select-Object -First 1
            $options = @(& $helper { param($Connection) Get-WebhookAuthSshOptionList -Connection $Connection } ([pscustomobject]@{ User = 'remote@172.19.1.100'; Key = 'key' }))
            $options | Should -Contain 'StrictHostKeyChecking=yes'
            $options | Should -Contain 'BatchMode=yes'
            ($options -join ' ') | Should -BeLike '-F none *'
            @($options | Where-Object { $_ -imatch 'KnownHostsFile|KnownHostsCommand|StrictHostKeyChecking=(?!yes\z)|UpdateHostKeys' }).Count | Should -Be 0
            [IO.File]::ReadAllText($HelperPath) | Should -Not -Match '(?i)StrictHostKeyChecking\s*=\s*(no|off|accept-new)|UserKnownHostsFile\s*=\s*/dev/null'
        }
    }
}

Describe 'openssl in the control-plane base image' -Tag 'unit', 'ci', 'webhook-auth' {
    AfterEach { Assert-UnitTestRealAccessGuard }

    BeforeEach {
        Enable-UnitTestRealAccessGuard
        InModuleScope $moduleName {
            $script:provisioningCalls = [System.Collections.Generic.List[object]]::new()
            $script:failingCommand = $null
            Mock Write-Log {}
            Mock Get-BuildahDebPackagesPath { 'C:\k\buildah' }
            Mock Get-BuildahDebPackagesFromInternet {}
            Mock Install-BuildahDebPackages {}
            Mock Copy-ToRemoteComputerViaUserAndPwd {}
            Mock Set-CrioOfflineImageRetention {}
            Mock Install-CliToolsOnKubeMaster {}
            Mock Invoke-CmdOnControlPlaneViaUserAndPwd {
                $script:provisioningCalls.Add([pscustomobject]@{ Command = $CmdToExecute; Retries = $Retries; RepairCmd = $RepairCmd; IgnoreErrors = [bool]$IgnoreErrors })
                [pscustomobject]@{ Success = ($CmdToExecute -cne $script:failingCommand); Output = @() }
            }
        }
    }

    It 'installs openssl explicitly and checks it before CRI-O is checked' {
        InModuleScope $moduleName {
            Install-Tools -UserName 'remote' -UserPwd 'test-password' -IpAddress '172.19.1.100'

            $commands = @($script:provisioningCalls | ForEach-Object { $_.Command })
            $install = @($script:provisioningCalls | Where-Object { $_.Command -ceq 'sudo DEBIAN_FRONTEND=noninteractive apt-get install -qq --yes openssl 2>&1' })
            $install.Count | Should -Be 1
            $install[0].Retries | Should -Be 2
            $install[0].RepairCmd | Should -BeExactly 'sudo dpkg --configure -a; sudo apt --fix-broken install'
            $install[0].IgnoreErrors | Should -BeFalse
            $installIndex = [Array]::IndexOf($commands, $install[0].Command)
            $commands[$installIndex + 1] | Should -BeExactly 'command -v openssl && openssl version 2>&1'
            $installIndex | Should -BeLessThan ([Array]::IndexOf($commands, 'sudo crictl --runtime-endpoint unix:///var/run/crio/crio.sock info'))
            @($script:provisioningCalls | Where-Object { $_.Command -clike '*openssl*' -and $_.IgnoreErrors }).Count | Should -Be 0
        }
    }

    It 'fails the image build when <Name> fails' -ForEach @(
        @{ Name = 'the openssl installation'; Command = 'sudo DEBIAN_FRONTEND=noninteractive apt-get install -qq --yes openssl 2>&1' }
        @{ Name = 'the openssl check'; Command = 'command -v openssl && openssl version 2>&1' }
    ) {
        InModuleScope $moduleName -Parameters @{ FailingCommand = $Command } {
            param($FailingCommand)
            $script:failingCommand = $FailingCommand

            { Install-Tools -UserName 'remote' -UserPwd 'test-password' -IpAddress '172.19.1.100' } | Should -Throw "[[]Provision] Remote provisioning command failed on 'remote@172.19.1.100'. See command output above."
            $script:provisioningCalls[$script:provisioningCalls.Count - 1].Command | Should -BeExactly $FailingCommand
            Should -Invoke Install-CliToolsOnKubeMaster -Times 0 -Exactly
        }
    }
}

Describe 'Lifecycle integration of the webhook client authentication' -Tag 'unit', 'ci', 'webhook-auth' {
    BeforeEach { Enable-UnitTestRealAccessGuard }
    AfterEach { Assert-UnitTestRealAccessGuard }

    BeforeAll {
        $tokens = $null
        $parseErrors = $null
        $moduleAst = [System.Management.Automation.Language.Parser]::ParseFile($modulePath, [ref]$tokens, [ref]$parseErrors)
        $functions = @{}
        foreach ($function in $moduleAst.FindAll({ param($node) $node -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $true)) {
            $functions[$function.Name] = $function
        }
        $webhookFunctions = @('Deploy-ClusterIPWebhook', 'Invoke-ClusterIPWebhookRemoteCommand', 'Test-ClusterIPWebhookConfigurationListed',
            'Invoke-ClusterIPWebhookAuthCommand', 'Format-ClusterIPWebhookAuthValue', 'Get-ClusterIPWebhookAuthResultDetail',
            'Assert-ClusterIPWebhookAuthResult', 'Test-ClusterIPWebhookVerifyInconclusive', 'Assert-ClusterIPWebhookVerifyResult')
    }

    It 'parses common-setup.module.psm1 without errors' {
        $parseErrors | Should -BeNullOrEmpty
    }

    It 'calls Deploy-ClusterIPWebhook only from Set-UpMasterNode, without a password' {
        $calls = @($moduleAst.FindAll({ param($node) $node -is [System.Management.Automation.Language.CommandAst] -and $node.GetCommandName() -eq 'Deploy-ClusterIPWebhook' }, $true))
        $calls.Count | Should -Be 1
        $parent = $calls[0].Parent
        while ($null -ne $parent -and $parent -isnot [System.Management.Automation.Language.FunctionDefinitionAst]) {
            $parent = $parent.Parent
        }
        $parent.Name | Should -BeExactly 'Set-UpMasterNode'
        @($calls[0].CommandElements | Where-Object { $_ -is [System.Management.Automation.Language.CommandParameterAst] } | ForEach-Object { $_.ParameterName }) | Should -Be @('IpAddress', 'UserName', 'UserPwd')

        $controlPlaneModule = [IO.File]::ReadAllText((Join-Path $repositoryRoot 'lib\modules\windows\node\k2s.node.module\linuxnode\setup\control-plane-node.module.psm1'))
        $controlPlaneModule | Should -Match '(?s)\$masterNodeParams = @\{(?:(?!\}).)*\}\s*Set-UpMasterNode @masterNodeParams'
        $controlPlaneModule | Should -Not -Match '(?s)\$masterNodeParams = @\{(?:(?!\}).)*UserPwd'
    }

    It 'keeps the parameters of Deploy-ClusterIPWebhook' {
        @($functions['Deploy-ClusterIPWebhook'].Body.ParamBlock.Parameters | ForEach-Object { $_.Name.VariablePath.UserPath }) | Should -Be @('IpAddress', 'UserName', 'UserPwd')
    }

    It 'defines <_> once' -ForEach @('Deploy-ClusterIPWebhook', 'Invoke-ClusterIPWebhookRemoteCommand', 'Assert-ClusterIPWebhookAuthResult', 'Assert-ClusterIPWebhookVerifyResult') {
        $name = $_
        @($moduleAst.FindAll({ param($node) $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -eq $name }.GetNewClosure(), $true)).Count | Should -Be 1
    }

    It 'runs the webhook deployment only with the SSH key and does not weaken host-key checking' {
        foreach ($name in $webhookFunctions) {
            $functions.ContainsKey($name) | Should -BeTrue -Because "$name is defined"
            $function = $functions[$name]
            $commandNames = @($function.FindAll({ param($node) $node -is [System.Management.Automation.Language.CommandAst] }, $true) | ForEach-Object { $_.GetCommandName() } | Where-Object { $null -ne $_ })
            @($commandNames | Where-Object { $_ -match '\A(ssh|scp)(\.exe)?\z|ViaUserAndPwd\z' }) | Should -BeNullOrEmpty -Because "$name must not use another remote channel"
            @($function.FindAll({ param($node) $node -is [System.Management.Automation.Language.VariableExpressionAst] -and $node.VariablePath.UserPath -eq 'executeRemoteCommand' }, $true)) | Should -BeNullOrEmpty
            $strings = @($function.FindAll({ param($node) $node -is [System.Management.Automation.Language.StringConstantExpressionAst] -or $node -is [System.Management.Automation.Language.ExpandableStringExpressionAst] }, $true) | ForEach-Object { $_.Value })
            @($strings | Where-Object { $_ -match 'StrictHostKeyChecking|UserKnownHostsFile' }) | Should -BeNullOrEmpty -Because "$name must not change the SSH host-key checking"
            @($strings | Where-Object { $_ -match 'kubectl\s+(patch|replace|delete|create|edit)\b' }) | Should -BeNullOrEmpty -Because "$name must not change the webhook configuration (caBundle) except by applying webhook-config.yaml"
        }
        @($moduleAst.FindAll({ param($node) $node -is [System.Management.Automation.Language.CommandAst] -and $node.GetCommandName() -eq 'Invoke-CmdOnVmViaSSHKey' }, $true) |
            Where-Object {
                $parent = $_.Parent
                while ($null -ne $parent -and $parent -isnot [System.Management.Automation.Language.FunctionDefinitionAst]) { $parent = $parent.Parent }
                $null -ne $parent -and $webhookFunctions -contains $parent.Name
            }).Count | Should -Be 1 -Because 'every remote command of the webhook deployment goes through the strict wrapper'
    }

    It 'applies webhook-config.yaml only when the configuration is missing and keeps the init-cert caBundle injection' {
        $deploy = $functions['Deploy-ClusterIPWebhook'].Extent.Text
        ([regex]::Matches($deploy, 'webhook-config\.yaml"')).Count | Should -Be 1
        $deploy | Should -Match '(?s)if \(Test-ClusterIPWebhookConfigurationListed -Output \$configurationQuery\.Output\) \{[^}]*skipping to preserve caBundle[^}]*\}\s*else \{[^}]*kubectl apply -f \$remoteDir/webhook-config\.yaml'

        $deployment = [IO.File]::ReadAllText((Join-Path $manifestDir 'deployment.yaml'))
        $deployment | Should -Match '- --init-cert'
        $deployment | Should -Match '- --webhook-name=k2s-webhook'
        $deployment | Should -Match '- --client-ca-file=/client-ca/ca\.crt'
        $deployment | Should -Match 'name: clusterip-webhook-client-ca'
        $configuration = [IO.File]::ReadAllText((Join-Path $manifestDir 'webhook-config.yaml'))
        $configuration | Should -Match '(?m)^  name: k2s-webhook\s*$'
        ([regex]::Matches($configuration, 'caBundle: ""')).Count | Should -Be 2
    }

    It 'runs the provisioning script only through the auth module and the exported common-setup helpers' {
        $pattern = '\b(Invoke-ClusterIPWebhookAuth|Copy-ClusterIPWebhookAuthScript|Deploy-ClusterIPWebhook)\b'
        $referencing = @(Get-ChildItem -Path (Join-Path $repositoryRoot 'lib'), (Join-Path $repositoryRoot 'addons'), (Join-Path $repositoryRoot 'smallsetup') -Recurse -File -Include '*.ps1', '*.psm1' -ErrorAction SilentlyContinue |
            Where-Object { $_.Name -notlike '*.tests.ps1' -and [IO.File]::ReadAllText($_.FullName) -match $pattern } |
            ForEach-Object { $_.Name } | Sort-Object -Unique)
        $referencing | Should -Be @('clusterip-webhook-auth.module.psm1', 'common-setup.module.psm1')

        $helperPattern = '\b(Invoke-ClusterIPWebhookAuthCommand|Assert-ClusterIPWebhookAuthResult|Assert-ClusterIPWebhookVerifyResult)\b'
        $helperUsers = @(Get-ChildItem -Path (Join-Path $repositoryRoot 'lib'), (Join-Path $repositoryRoot 'addons'), (Join-Path $repositoryRoot 'smallsetup') -Recurse -File -Include '*.ps1', '*.psm1' -ErrorAction SilentlyContinue |
            Where-Object { $_.Name -notlike '*.tests.ps1' -and [IO.File]::ReadAllText($_.FullName) -match $helperPattern } |
            ForEach-Object { $_.Name } | Sort-Object -Unique)
        $helperUsers | Should -Be @('common-setup.module.psm1', 'renew.ps1', 'update.module.psm1')

        $restore = [IO.File]::ReadAllText((Join-Path $repositoryRoot 'lib\scripts\windows\host\system\restore\Start-SystemRestore.ps1'))
        $restore | Should -Not -Match "$pattern|$helperPattern|clusterip-webhook-auth" -Because 'restore keeps the credentials of the existing cluster and never provisions a new client CA'
    }

    It 'keeps the client CA ConfigMap and the MutatingWebhookConfiguration out of backup and restore' {
        $config = Get-Content -Raw -Path (Join-Path $repositoryRoot 'cfg\config.json') | ConvertFrom-Json
        $backup = @($config.PSObject.Properties.Value | Where-Object { $null -ne $_ -and $null -ne $_.PSObject.Properties['backup'] } | ForEach-Object { $_.backup })
        $backup.Count | Should -Be 1
        @("$($backup[0].excludedclusterresources)" -split ',') | Should -Contain 'mutatingwebhookconfigurations'
        @("$($backup[0].excludednamespaces)" -split ',') | Should -Contain 'k2s-webhook'

        $upgrade = [IO.File]::ReadAllText((Join-Path $repositoryRoot 'lib\modules\windows\cluster\k2s.cluster.module\upgrade\upgrade.module.psm1'))
        $upgrade | Should -Match "\`$excludednamespaces = [^\r\n]*'k2s-webhook'" -Because 'the ConfigMap clusterip-webhook-client-ca of the running cluster must never be replaced by a backup'

        $linuxBackup = [IO.File]::ReadAllText((Join-Path $repositoryRoot 'internal\provider\system_backup_linux.go'))
        $linuxBackup | Should -Match '(?s)ExcludedNamespaces: \[\]string\{[^}]*"k2s-webhook"'
        $linuxBackup | Should -Match '(?s)ExcludedClusterResources: \[\]string\{[^}]*"mutatingwebhookconfigurations"'
    }

    It 'renews the client certificate during certificate renewal with the existing CA' {
        $renewPath = Join-Path $repositoryRoot 'lib\scripts\windows\host\system\certificate\renew.ps1'
        $renewTokens = $null
        $renewErrors = $null
        $renewAst = [System.Management.Automation.Language.Parser]::ParseFile($renewPath, [ref]$renewTokens, [ref]$renewErrors)
        $renewErrors | Should -BeNullOrEmpty
        $renewal = $renewAst.Find({ param($node) $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -eq 'Invoke-WebhookClientCertificateRenewal' }, $true)
        $renewal | Should -Not -BeNullOrEmpty
        $text = $renewal.Extent.Text
        $text | Should -Match "Invoke-ClusterIPWebhookAuthCommand -Command 'renew' -Force:\`$Force -Operation 'Certificate renewal'"
        $text | Should -Match "Assert-ClusterIPWebhookAuthResult -Result \`$result -Command 'renew' -Operation 'Certificate renewal'"
        $text | Should -Not -Match "Command '(provision|ensure-apiserver|publish)'" -Because 'renewal never creates a client CA'
        # The order of the renewals and the reporting of their failures are tested in renew.unit.tests.ps1.
    }

    It 'exports only the helpers used by update and renewal and resolves the helper from clusterip-webhook-auth.module' {
        $exported = @((Get-Module -Name $moduleName).ExportedFunctions.Keys)
        $shared = @('Invoke-ClusterIPWebhookAuthCommand', 'Assert-ClusterIPWebhookAuthResult', 'Assert-ClusterIPWebhookVerifyResult')
        foreach ($name in $webhookFunctions) {
            if ($shared -contains $name) {
                $exported | Should -Contain $name
            }
            else {
                $exported | Should -Not -Contain $name
            }
        }
        $exported | Should -Contain 'Set-UpMasterNode'
        InModuleScope $moduleName {
            foreach ($name in @('Copy-ClusterIPWebhookAuthScript', 'Invoke-ClusterIPWebhookAuth')) {
                $command = Get-Command -Name $name -CommandType Function -ErrorAction Stop
                $command.Module.Name | Should -BeExactly 'clusterip-webhook-auth.module'
            }
        }
        @([IO.File]::ReadAllLines($modulePath) | Where-Object { $_ -match 'clusterip-webhook-auth\.module\.psm1' }).Count | Should -Be 1
    }
}

Describe 'Shared webhook client authentication helpers for update and certificate renewal' -Tag 'unit', 'ci', 'webhook-auth' {
    AfterEach { Assert-UnitTestRealAccessGuard }

    BeforeEach {
        Enable-UnitTestRealAccessGuard
        InModuleScope $moduleName {
            $script:authCalls = [System.Collections.Generic.List[hashtable]]::new()
            $script:authResult = $null
            Mock Write-Log { }
            Mock Invoke-ClusterIPWebhookAuth {
                $script:authCalls.Add(@{
                        Command          = $Command
                        Force            = [bool]$Force
                        InstallationPath = $InstallationPath
                        HasForce         = [bool]$Force
                    })
                if ($script:authResult -is [scriptblock]) {
                    return & $script:authResult
                }
                if ($null -ne $script:authResult) {
                    return $script:authResult
                }
                return New-TestAuthResult -Command $Command
            }
        }
    }

    It 'passes only the command by default' {
        InModuleScope $moduleName {
            $null = Invoke-ClusterIPWebhookAuthCommand -Command 'publish'

            $script:authCalls.Count | Should -Be 1
            $script:authCalls[0].Command | Should -BeExactly 'publish'
            $script:authCalls[0].HasForce | Should -BeFalse
            # An omitted path is not forwarded as '', which would replace the default (Get-KubePath) of Invoke-ClusterIPWebhookAuth.
            Should -Invoke Invoke-ClusterIPWebhookAuth -Times 1 -Exactly -ParameterFilter { -not $PesterBoundParameters.ContainsKey('InstallationPath') -and -not $PesterBoundParameters.ContainsKey('Force') }
        }
    }

    It 'passes the installation path of the update target' {
        InModuleScope $moduleName {
            $null = Invoke-ClusterIPWebhookAuthCommand -Command 'provision' -InstallationPath 'D:\k2s-new' -Operation 'Update'

            $script:authCalls[0].InstallationPath | Should -BeExactly 'D:\k2s-new'
            $script:authCalls[0].HasForce | Should -BeFalse
        }
    }

    It 'passes -Force for a forced renewal only' {
        InModuleScope $moduleName {
            $null = Invoke-ClusterIPWebhookAuthCommand -Command 'renew' -Force -Operation 'Certificate renewal'
            $null = Invoke-ClusterIPWebhookAuthCommand -Command 'renew' -Force:$false -Operation 'Certificate renewal'

            $script:authCalls[0].Force | Should -BeTrue
            $script:authCalls[1].HasForce | Should -BeFalse
        }
    }

    It 'rejects an unknown operation and an unknown command' {
        InModuleScope $moduleName {
            { Invoke-ClusterIPWebhookAuthCommand -Command 'renew' -Operation 'Upgrade' } | Should -Throw
            { Invoke-ClusterIPWebhookAuthCommand -Command 'rotate-ca' } | Should -Throw
            { Assert-ClusterIPWebhookAuthResult -Result (New-TestAuthResult -Command 'renew') -Command 'renew' -Operation 'update' } | Should -Throw
            $script:authCalls.Count | Should -Be 0
        }
    }

    It 'names the <Operation> in the error of an exception of the helper' -ForEach @(
        @{ Operation = 'Update'; Lower = 'update' }
        @{ Operation = 'Certificate renewal'; Lower = 'certificate renewal' }
    ) {
        InModuleScope $moduleName -Parameters @{ Operation = $Operation; Lower = $Lower } {
            param($Operation, $Lower)
            $script:authResult = { throw 'SSH connection reset' }

            { Invoke-ClusterIPWebhookAuthCommand -Command 'verify' -Operation $Operation } | Should -Throw "*Do NOT rerun the $Lower before the control-plane node has been inspected*$Operation aborted; no automatic rollback is performed."
        }
    }

    It 'names the <Operation> when a result is rejected' -ForEach @(
        @{ Operation = 'Update'; Lower = 'update' }
        @{ Operation = 'Certificate renewal'; Lower = 'certificate renewal' }
    ) {
        InModuleScope $moduleName -Parameters @{ Operation = $Operation; Lower = $Lower } {
            param($Operation, $Lower)
            $failed = New-TestAuthResult -Command 'publish' -Status 'Failed'
            { Assert-ClusterIPWebhookAuthResult -Result $failed -Command 'publish' -Operation $Operation } | Should -Throw "*clusterip-webhook-auth.sh publish failed. $Operation aborted; no automatic rollback is performed.*"

            $missing = New-TestAuthResult -Command 'provision' -Status 'PrerequisiteMissing'
            { Assert-ClusterIPWebhookAuthResult -Result $missing -Command 'provision' -Operation $Operation } | Should -Throw "*run the $Lower again. $Operation aborted*"

            $unknown = New-TestAuthResult -Command 'provision' -Status 'Unknown'
            { Assert-ClusterIPWebhookAuthResult -Result $unknown -Command 'provision' -Operation $Operation } | Should -Throw "*Do NOT rerun the $Lower or the command*"
        }
    }

    It 'accepts a confirmed renewal' {
        InModuleScope $moduleName {
            { Assert-ClusterIPWebhookAuthResult -Result (New-TestAuthResult -Command 'renew') -Command 'renew' -Operation 'Certificate renewal' } | Should -Not -Throw
        }
    }

    It 'reports a restored previous client certificate (exit code 5) of renew' {
        InModuleScope $moduleName {
            $result = New-TestAuthResult -Command 'renew' -Status 'Recovered'

            $message = ({ Assert-ClusterIPWebhookAuthResult -Result $result -Command 'renew' -Operation 'Certificate renewal' } | Should -Throw -PassThru).Exception.Message

            $message | Should -BeLike '*renew failed (exit code 5)*The previous client certificate was restored and verified*Certificate renewal aborted*'
            $message | Should -Not -BeLike '*kube-apiserver manifest*'
        }
    }

    It 'requires manual recovery when the restore of renew is unconfirmed (exit code 6)' {
        InModuleScope $moduleName {
            $result = New-TestAuthResult -Command 'renew' -Status 'RecoveryUnconfirmed'

            $message = ({ Assert-ClusterIPWebhookAuthResult -Result $result -Command 'renew' -Operation 'Certificate renewal' } | Should -Throw -PassThru).Exception.Message

            $message | Should -BeLike '*renew failed (exit code 6)*could NOT be confirmed. Manual recovery is required*/etc/kubernetes/k2s-webhook-auth-backup/client.crt*'
            $message | Should -Not -BeLike '*kube-apiserver.yaml*'
        }
    }

    It 'names the operation when the verification fails during an update' {
        InModuleScope $moduleName {
            $result = New-TestAuthResult -Command 'verify' -Status 'Failed' -Log @('[ClusterIPWebhookAuth] ERROR: verification failed (ca-mismatch): ConfigMap differs', 'K2S-WEBHOOK-AUTH-VERIFY:ca-mismatch')

            { Assert-ClusterIPWebhookVerifyResult -Result $result -Operation 'Update' } | Should -Throw '*clusterip-webhook-auth.sh verify failed. Update aborted; no automatic rollback is performed.*'
        }
    }

    It 'reports that the run may still be active for <Label>' -ForEach @(
        @{ Label = 'a run past the local deadline'; Status = 'Unknown'; State = 'Running'; Expected = $true }
        @{ Label = 'a run whose observation failed'; Status = 'Unknown'; State = 'Undetermined'; Expected = $true }
        @{ Label = 'an unrecognized remote process state'; Status = 'Unknown'; State = 'Other'; Expected = $true }
        @{ Label = 'a missing remote process state'; Status = 'Unknown'; State = $null; Expected = $true }
        @{ Label = 'a run blocked by another active run'; Status = 'Busy'; State = 'NotStarted'; Expected = $true }
        @{ Label = 'a confirmed failure'; Status = 'Failed'; State = 'Exited'; Expected = $false }
        @{ Label = 'a confirmed success'; Status = 'Succeeded'; State = 'Exited'; Expected = $false }
        @{ Label = 'a run that was not started'; Status = 'StagingFailed'; State = 'NotStarted'; Expected = $false }
        @{ Label = 'a run that vanished'; Status = 'Unknown'; State = 'Vanished'; Expected = $false }
    ) {
        InModuleScope $moduleName -Parameters @{ Status = $Status; State = $State; Expected = $Expected } {
            param($Status, $State, $Expected)
            $result = New-TestAuthResult -Command 'ensure-apiserver' -Status $Status -RemoteProcessState $State

            Test-ClusterIPWebhookAuthRunActive -Result $result | Should -Be $Expected
        }
    }

    It 'reports that the run may still be active if there is no result' {
        InModuleScope $moduleName {
            Test-ClusterIPWebhookAuthRunActive -Result $null | Should -BeTrue
        }
    }
}
