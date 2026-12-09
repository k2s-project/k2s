# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

# Result reporting of renew.ps1 (k2s system certificate renew): the outcome is reported to the CLI exactly once, no
# output of a renewal step can turn a failed renewal into a reported success, and the control plane is not stopped while
# a clusterip-webhook-auth.sh run may still be active. renew.ps1 itself is never run: its functions are loaded from the
# AST, the real Send-ToCli and New-Error build the CLI messages, and every step that would reach the control-plane node
# (SSH, kubectl, Hyper-V, WSL) is a stub replaced by a mock.

BeforeAll {
    $libRoot = "$PSScriptRoot\..\..\..\..\.."

    function Get-FunctionDefinition {
        param(
            [Parameter(Mandatory = $true)][string]$Path,
            [Parameter(Mandatory = $true)][string[]]$Name
        )
        $tokens = $null
        $parseErrors = $null
        $ast = [System.Management.Automation.Language.Parser]::ParseFile((Resolve-Path $Path).Path, [ref]$tokens, [ref]$parseErrors)
        if ($parseErrors.Count -gt 0) {
            throw ($parseErrors | Out-String)
        }
        $definitions = @($ast.FindAll({
                    param($node)
                    $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -in $Name
                }, $true))
        $missing = @($Name | Where-Object { $_ -notin $definitions.Name })
        if ($missing.Count -gt 0) {
            throw "Functions not found in ${Path}: $($missing -join ', ')"
        }
        return @($definitions | ForEach-Object { $_.Extent.Text })
    }

    $definitions = @(
        Get-FunctionDefinition -Path "$PSScriptRoot\renew.ps1" -Name @(
            'Send-ErrorToCli',
            'Stop-ControlPlaneIfStartedByThisScript',
            'Invoke-CertificateRenewalInControlPlane',
            'Invoke-WebhookClientCertificateRenewal',
            'Test-ClusterIPWebhookDeployed',
            'Invoke-CertificateRenewal')
        Get-FunctionDefinition -Path "$libRoot\modules\windows\node\k2s.node.module\linuxnode\distros\common-setup.module.psm1" -Name @(
            'Format-ClusterIPWebhookAuthValue',
            'Get-ClusterIPWebhookAuthResultDetail',
            'Assert-ClusterIPWebhookAuthResult',
            'Test-ClusterIPWebhookAuthRunActive')
        Get-FunctionDefinition -Path "$libRoot\modules\windows\node\k2s.node.module\linuxnode\distros\clusterip-webhook-auth.module.psm1" -Name @(
            'New-WebhookAuthResult',
            'Set-WebhookAuthStatus',
            'Get-WebhookAuthLastLogLine',
            'Set-WebhookAuthExitOutcome')
        Get-FunctionDefinition -Path "$libRoot\modules\windows\infra\k2s.infra.module\cli-messages\cli-messages.module.psm1" -Name @('Send-ToCli')
    )
    foreach ($definition in $definitions) {
        Invoke-Expression $definition
    }
    Import-Module "$libRoot\modules\windows\infra\k2s.infra.module\errors\errors.module.psm1" -Force

    # Used by Set-WebhookAuthExitOutcome (clusterip-webhook-auth.module.psm1).
    $script:LockMessage = 'another clusterip-webhook-auth.sh run holds the lock'

    function Write-Log { param([string[]]$Messages, [switch]$Console, [switch]$Error) }
    function Start-ControlPlaneIfNotRunning { }
    # Shadow wsl.exe and the Hyper-V cmdlet: the real commands must never run.
    function wsl { param([Parameter(ValueFromRemainingArguments = $true)]$Arguments) }
    function Stop-VM { param([string]$Name) }
    function Remove-KubeSwitch { }
    function Assert-CertificateExpiry { }
    function Assert-KubeApiServerHealth { param([int]$MaxWaitSeconds, [int]$RetryIntervalSeconds) }
    function Invoke-CertificateRenewalForKubeletInControlPlane { }
    function Invoke-CertificateRenewalForControlPlanePods { }
    function Invoke-KubeConfigRefreshOnHost { }
    function Invoke-WebhookCertificateRenewal { }
    function Invoke-ClusterIPWebhookAuthCommand { param([string]$Command, [switch]$Force, [string]$InstallationPath, [string]$Operation) }
    function Invoke-CmdOnControlPlaneViaSSHKey { param([string]$CmdToExecute, [int]$Timeout, [switch]$IgnoreErrors, [switch]$NoLog) }

    $script:WebhookQuery = 'kubectl get deployment clusterip-webhook -n k2s-webhook --ignore-not-found -o name'
    $script:SuccessLog = @(
        "[ClusterIPWebhookAuth] renewed kube-apiserver client certificate '/etc/kubernetes/k2s-webhook-auth/client.crt'",
        '[ClusterIPWebhookAuth] webhook authentication works with the renewed client certificate',
        'K2S-WEBHOOK-AUTH-OK:renew')

    # Result of a finished renew run as Invoke-ClusterIPWebhookAuth reports it, mapped from the exit status of the script.
    function New-RenewResult {
        param(
            [Parameter(Mandatory = $true)][int]$ExitCode,
            [string[]]$Log = @('[ClusterIPWebhookAuth] ERROR: webhook authentication failed with the renewed client certificate'),
            [string]$Command = 'renew'
        )
        $result = New-WebhookAuthResult -Arguments @($Command) -Attempt 1
        $result.RunId = '20260101T000000Z-0123abcd'
        $result.RunDirectory = '/var/lib/k2s/webhook-auth/runs/20260101T000000Z-0123abcd'
        $result.RemotePid = 4242
        $result.RemoteProcessState = 'Exited'
        $result.Log = $Log
        $result.LogTail = $Log
        $result.LogComplete = $true
        $result.ExitCode = $ExitCode
        Set-WebhookAuthExitOutcome -Result $result
        return $result
    }

    function ConvertFrom-CliMessage {
        param([Parameter(Mandatory = $true)][string]$Message)
        $bytes = [System.Convert]::FromBase64String(($Message -split '#')[3])
        $memoryStream = New-Object System.IO.MemoryStream
        $memoryStream.Write($bytes, 0, $bytes.Length)
        [void]$memoryStream.Seek(0, 0)
        $reader = New-Object System.IO.StreamReader(
            (New-Object System.IO.Compression.GZipStream($memoryStream, [System.IO.Compression.CompressionMode]::Decompress)))
        try {
            return ($reader.ReadToEnd() | ConvertFrom-Json)
        }
        finally {
            $reader.Dispose()
        }
    }

    # Runs the renewal like the script body does and separates the CLI messages from the other output.
    function Invoke-RenewalUnderTest {
        $output = @(Invoke-CertificateRenewal)
        $messages = @($output | Where-Object { "$_" -like '#pm#*' })
        return [pscustomobject]@{
            Output   = $output
            Messages = $messages
            Results  = @($messages | ForEach-Object { ConvertFrom-CliMessage -Message $_ })
        }
    }
}

Describe 'renew.ps1 result reporting' -Tag 'unit', 'ci', 'certificate' {
    BeforeEach {
        $EncodeStructuredOutput = $true
        $MessageType = 'CmdResult'
        $Force = $false
        $script:steps = [System.Collections.Generic.List[string]]::new()

        Mock Write-Log { }
        Mock Start-ControlPlaneIfNotRunning { }
        Mock Stop-ControlPlaneIfStartedByThisScript { $script:steps.Add('stop') }
        Mock Assert-CertificateExpiry { $true }
        Mock Assert-KubeApiServerHealth { $true }
        Mock Invoke-CertificateRenewalForKubeletInControlPlane { }
        Mock Invoke-CertificateRenewalForControlPlanePods { }
        Mock Invoke-KubeConfigRefreshOnHost { }
        Mock Invoke-WebhookCertificateRenewal { $script:steps.Add('serving'); $true }
        Mock Invoke-CmdOnControlPlaneViaSSHKey { [pscustomobject]@{ Success = $true; Output = 'deployment.apps/clusterip-webhook'; ExitCode = 0 } }
        Mock Invoke-ClusterIPWebhookAuthCommand { $script:steps.Add('client'); New-RenewResult -ExitCode 0 -Log $script:SuccessLog }
    }

    Context 'successful renewal' {
        It 'reports success exactly once and renews the client certificate after the serving certificate' {
            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            $run.Messages[0] | Should -BeLike '#pm#CmdResult#*'
            $run.Results[0].PSObject.Properties.Name | Should -Contain 'Error'
            $run.Results[0].Error | Should -BeNullOrEmpty
            $script:steps | Should -Be @('serving', 'client', 'stop')
            Should -Invoke Invoke-ClusterIPWebhookAuthCommand -Times 1 -Exactly -ParameterFilter {
                $Command -ceq 'renew' -and $Operation -ceq 'Certificate renewal' -and -not [bool]$PesterBoundParameters['Force']
            }
            Should -Invoke Invoke-CmdOnControlPlaneViaSSHKey -Times 1 -Exactly -ParameterFilter { $CmdToExecute -ceq $script:WebhookQuery -and $IgnoreErrors }
            Should -Invoke Invoke-CertificateRenewalForControlPlanePods -Times 0 -Exactly
            Should -Invoke Invoke-KubeConfigRefreshOnHost -Times 0 -Exactly
        }

        It 'renews the control-plane certificates first and passes -Force to the client certificate renewal when forced' {
            $Force = $true

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            $run.Results[0].Error | Should -BeNullOrEmpty
            Should -Invoke Invoke-CertificateRenewalForKubeletInControlPlane -Times 1 -Exactly
            Should -Invoke Invoke-CertificateRenewalForControlPlanePods -Times 1 -Exactly
            Should -Invoke Invoke-KubeConfigRefreshOnHost -Times 1 -Exactly
            Should -Invoke Invoke-ClusterIPWebhookAuthCommand -Times 1 -Exactly -ParameterFilter { [bool]$PesterBoundParameters['Force'] }
        }

        It 'renews the expired control-plane certificates without -Force' {
            Mock Assert-CertificateExpiry { $false }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            $run.Results[0].Error | Should -BeNullOrEmpty
            Should -Invoke Invoke-CertificateRenewalForControlPlanePods -Times 1 -Exactly
            Should -Invoke Invoke-KubeConfigRefreshOnHost -Times 1 -Exactly
        }

        It 'reports success and renews no webhook certificate when the ClusterIP webhook is not deployed' {
            Mock Invoke-CmdOnControlPlaneViaSSHKey { [pscustomobject]@{ Success = $true; Output = ''; ExitCode = 0 } }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            $run.Results[0].Error | Should -BeNullOrEmpty
            Should -Invoke Invoke-WebhookCertificateRenewal -Times 0 -Exactly
            Should -Invoke Invoke-ClusterIPWebhookAuthCommand -Times 0 -Exactly
            Should -Invoke Write-Log -Times 1 -Exactly -ParameterFilter { "$Messages" -ceq 'ClusterIP webhook deployment not found - skipping webhook certificate renewal' }
        }

        It 'recognizes the deployment in output with line endings and blank lines' {
            Mock Invoke-CmdOnControlPlaneViaSSHKey { [pscustomobject]@{ Success = $true; Output = @('', "deployment.apps/clusterip-webhook`r`n"); ExitCode = 0 } }

            $run = Invoke-RenewalUnderTest

            $run.Results[0].Error | Should -BeNullOrEmpty
            Should -Invoke Invoke-ClusterIPWebhookAuthCommand -Times 1 -Exactly
        }

        It 'keeps the serving certificate warning a warning and still renews the client certificate' {
            Mock Invoke-WebhookCertificateRenewal { $false }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            $run.Results[0].Error | Should -BeNullOrEmpty
            Should -Invoke Invoke-ClusterIPWebhookAuthCommand -Times 1 -Exactly
            Should -Invoke Write-Log -Times 1 -Exactly -ParameterFilter { "$Messages" -like '*Webhook certificate renewal had issues*' }
        }

        It 'does not take the output of a renewal step for its result' {
            $Force = $true
            Mock Start-ControlPlaneIfNotRunning { $false; 'starting' }
            Mock Invoke-CertificateRenewalForControlPlanePods { $false }
            Mock Invoke-KubeConfigRefreshOnHost { $false; 'refreshed' }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            $run.Results[0].Error | Should -BeNullOrEmpty
            Should -Invoke Invoke-ClusterIPWebhookAuthCommand -Times 1 -Exactly
        }
    }

    Context 'failed client certificate renewal' {
        It 'reports the failure once and never success when renew ends with exit code <ExitCode> (<Status>)' -TestCases @(
            @{ ExitCode = 1; Status = 'Failed'; Pattern = '*clusterip-webhook-auth.sh renew failed.*' }
            @{ ExitCode = 3; Status = 'Refused'; Pattern = '*renew was refused*' }
            @{ ExitCode = 5; Status = 'Recovered'; Pattern = '*(exit code 5)*The previous client certificate was restored and verified*' }
            @{ ExitCode = 6; Status = 'RecoveryUnconfirmed'; Pattern = '*(exit code 6)*Manual recovery is required*' }
            @{ ExitCode = 143; Status = 'Unknown'; Pattern = "*is unknown (status 'Unknown')*Do NOT rerun*" }
        ) {
            $script:renewResult = New-RenewResult -ExitCode $ExitCode
            $script:renewResult.Status | Should -Be $Status
            Mock Invoke-ClusterIPWebhookAuthCommand { $script:renewResult }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            $run.Results[0].Error | Should -Not -BeNullOrEmpty
            $run.Results[0].Error.Code | Should -BeExactly 'certificate-renew-failure'
            $run.Results[0].Error.Severity | Should -Be 4
            $run.Results[0].Error.Message | Should -BeLike 'ClusterIP webhook client certificate renewal failed: *'
            $run.Results[0].Error.Message | Should -BeLike $Pattern
            $run.Results[0].Error.Message | Should -BeLike '*Certificate renewal aborted; no automatic rollback is performed.*'
            $run.Results[0].Error.Message | Should -BeLike "*Exit code: $ExitCode*"
            Should -Invoke Stop-ControlPlaneIfStartedByThisScript -Times 1 -Exactly
        }

        It 'reports a failure when renew exits with 0 but without the success marker' {
            $script:renewResult = New-RenewResult -ExitCode 0 -Log @('[ClusterIPWebhookAuth] renewing')
            Mock Invoke-ClusterIPWebhookAuthCommand { $script:renewResult }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            $run.Results[0].Error.Message | Should -BeLike "*is unknown (status 'Unknown')*"
        }

        It 'reports a failure when the renewal script could not be run to completion (SSH failure or timeout)' {
            Mock Invoke-ClusterIPWebhookAuthCommand {
                throw '[ClusterIP-Webhook] clusterip-webhook-auth.sh renew could not be run to completion: ssh.exe did not end within 120 seconds Its outcome is unknown. Certificate renewal aborted; no automatic rollback is performed.'
            }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            $run.Results[0].Error.Code | Should -BeExactly 'certificate-renew-failure'
            $run.Results[0].Error.Message | Should -BeLike 'ClusterIP webhook client certificate renewal failed: *could not be run to completion*ssh.exe did not end within 120 seconds*Its outcome is unknown*'
            Should -Invoke Stop-ControlPlaneIfStartedByThisScript -Times 1 -Exactly
        }

        It 'reports a failure for <Case>' -TestCases @(
            @{ Case = 'a missing result'; Pattern = '*returned no single result*' }
            @{ Case = 'two results'; Pattern = '*returned no single result*' }
            @{ Case = 'the result of another command'; Pattern = "*Expected the result of clusterip-webhook-auth.sh renew, but got the result of 'verify'*" }
            @{ Case = 'a success without marker'; Pattern = "*is unknown (status 'Unknown')*" }
        ) {
            $script:renewResult = switch ($Case) {
                'a missing result' { $null }
                'two results' { @((New-RenewResult -ExitCode 0 -Log $script:SuccessLog), (New-RenewResult -ExitCode 0 -Log $script:SuccessLog)) }
                'the result of another command' { New-RenewResult -ExitCode 0 -Log @('K2S-WEBHOOK-AUTH-OK:verify') -Command 'verify' }
                'a success without marker' {
                    $tampered = New-RenewResult -ExitCode 0 -Log $script:SuccessLog
                    $tampered.MarkerFound = $false
                    $tampered
                }
            }
            Mock Invoke-ClusterIPWebhookAuthCommand { $script:renewResult }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            $run.Results[0].Error.Code | Should -BeExactly 'certificate-renew-failure'
            $run.Results[0].Error.Message | Should -BeLike $Pattern
        }
    }

    Context 'kube-apiserver not healthy after the control-plane certificate renewal' {
        It 'reports the failure once and runs no later step when the health check returns <Case>' -TestCases @(
            @{ Case = 'false'; Health = $false }
            @{ Case = 'a captured error message and false'; Health = @('#pm#CmdResult#H4sIAAAAAAAEAA==', $false) }
            @{ Case = 'no value'; Health = $null }
        ) {
            $Force = $true
            $script:health = $Health
            Mock Assert-KubeApiServerHealth { $script:health }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            $run.Results[0].Error.Code | Should -BeExactly 'certificate-renew-failure'
            $run.Results[0].Error.Message | Should -BeExactly 'kube-apiserver is not healthy after certificate renewal in time'
            Should -Invoke Invoke-KubeConfigRefreshOnHost -Times 0 -Exactly
            Should -Invoke Invoke-CmdOnControlPlaneViaSSHKey -Times 0 -Exactly
            Should -Invoke Invoke-WebhookCertificateRenewal -Times 0 -Exactly
            Should -Invoke Invoke-ClusterIPWebhookAuthCommand -Times 0 -Exactly
            Should -Invoke Stop-ControlPlaneIfStartedByThisScript -Times 1 -Exactly
        }
    }

    Context 'ClusterIP webhook deployment query' {
        It 'reports a failure and renews no webhook certificate when <Case>' -TestCases @(
            @{ Case = 'the query fails'; Success = $false; ExitCode = 1; Output = 'The connection to the server 172.19.1.100:6443 was refused - did you specify the right host or port?'; Pattern = 'Could not determine whether the ClusterIP webhook is deployed: the query failed with exit code 1 (The connection to the server*was refused*port?). *' }
            @{ Case = 'the query fails without output'; Success = $false; ExitCode = 255; Output = $null; Pattern = 'Could not determine whether the ClusterIP webhook is deployed: the query failed with exit code 255. *' }
            @{ Case = 'the query reports success with an error text'; Success = $true; ExitCode = 0; Output = 'error: You must be logged in to the server (Unauthorized)'; Pattern = 'Could not determine whether the ClusterIP webhook is deployed: the query returned unexpected output (error: You must be logged in to the server (Unauthorized)). *' }
        ) {
            $script:query = [pscustomobject]@{ Success = $Success; Output = $Output; ExitCode = $ExitCode }
            Mock Invoke-CmdOnControlPlaneViaSSHKey { $script:query }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            $run.Results[0].Error.Code | Should -BeExactly 'certificate-renew-failure'
            $run.Results[0].Error.Message | Should -BeLike $Pattern
            $run.Results[0].Error.Message | Should -BeLike '*The ClusterIP webhook certificates were not renewed.'
            Should -Invoke Invoke-WebhookCertificateRenewal -Times 0 -Exactly
            Should -Invoke Invoke-ClusterIPWebhookAuthCommand -Times 0 -Exactly
        }

        It 'reports a failure without querying when kube-apiserver is not ready' {
            Mock Assert-KubeApiServerHealth { $false }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            $run.Results[0].Error.Message | Should -BeLike 'kube-apiserver is not ready, so it cannot be determined whether the ClusterIP webhook is deployed.*'
            Should -Invoke Invoke-CmdOnControlPlaneViaSSHKey -Times 0 -Exactly
            Should -Invoke Invoke-ClusterIPWebhookAuthCommand -Times 0 -Exactly
        }
    }

    Context 'other failures' {
        It 'reports a failure once and still cleans up when the control plane cannot be started' {
            Mock Start-ControlPlaneIfNotRunning { throw 'control plane VM did not start' }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            $run.Results[0].Error.Message | Should -BeExactly 'control plane VM did not start'
            Should -Invoke Assert-CertificateExpiry -Times 0 -Exactly
            Should -Invoke Stop-ControlPlaneIfStartedByThisScript -Times 1 -Exactly
        }
    }

    Context 'without structured output' {
        BeforeEach {
            $EncodeStructuredOutput = $false
        }

        It 'logs the failure as an error and sends no CLI message' {
            $script:renewResult = New-RenewResult -ExitCode 6
            Mock Invoke-ClusterIPWebhookAuthCommand { $script:renewResult }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 0
            Should -Invoke Write-Log -Times 1 -Exactly -ParameterFilter {
                $_Error -and "$Messages" -like 'ClusterIP webhook client certificate renewal failed: *Manual recovery is required*'
            }
        }

        It 'sends no CLI message and logs no error on success' {
            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 0
            Should -Invoke Write-Log -Times 0 -Exactly -ParameterFilter { $_Error }
        }
    }
}

Describe 'renew.ps1 renewal steps' -Tag 'unit', 'ci', 'certificate' {
    BeforeEach {
        $EncodeStructuredOutput = $true
        $MessageType = 'CmdResult'
        $Force = $false

        Mock Write-Log { }
        Mock Assert-KubeApiServerHealth { $true }
        Mock Invoke-CertificateRenewalForKubeletInControlPlane { }
        Mock Invoke-CertificateRenewalForControlPlanePods { }
        Mock Invoke-ClusterIPWebhookAuthCommand { New-RenewResult -ExitCode 0 -Log $script:SuccessLog }
    }

    # A step that reports a failure as output would leave its result to the caller's reading of the captured output;
    # the steps therefore return nothing and report failures only by throwing, and never write a CLI message themselves.
    It 'Invoke-WebhookClientCertificateRenewal returns no output and no active run when the renewal succeeds' {
        $activeRunState = 'not set'

        $captured = @(Invoke-WebhookClientCertificateRenewal -ActiveRunState ([ref]$activeRunState))

        $captured.Count | Should -Be 0
        $activeRunState | Should -BeNullOrEmpty
    }

    It 'Invoke-WebhookClientCertificateRenewal throws and writes no CLI message when renew ends with exit code 6' {
        $script:renewResult = New-RenewResult -ExitCode 6
        Mock Invoke-ClusterIPWebhookAuthCommand { $script:renewResult }
        $emitted = [System.Collections.Generic.List[object]]::new()
        $thrown = $null
        $activeRunState = 'not set'

        try {
            Invoke-WebhookClientCertificateRenewal -ActiveRunState ([ref]$activeRunState) | ForEach-Object { $emitted.Add($_) }
        }
        catch {
            $thrown = $_
        }

        $thrown | Should -Not -BeNullOrEmpty
        $thrown.Exception.Message | Should -BeLike 'ClusterIP webhook client certificate renewal failed: *Manual recovery is required*'
        $emitted.Count | Should -Be 0
        $activeRunState | Should -BeNullOrEmpty -Because 'the run has exited'
    }

    It 'Invoke-WebhookClientCertificateRenewal keeps the run active when its outcome stays unknown' {
        Mock Invoke-ClusterIPWebhookAuthCommand { throw 'ssh.exe did not end within 120 seconds' }
        $activeRunState = $null

        { Invoke-WebhookClientCertificateRenewal -ActiveRunState ([ref]$activeRunState) } | Should -Throw 'ClusterIP webhook client certificate renewal failed: ssh.exe did not end within 120 seconds'

        $activeRunState | Should -BeExactly "status 'Unknown', remote process state 'Undetermined'"
    }

    It 'Invoke-CertificateRenewalInControlPlane returns no output when kube-apiserver becomes healthy' {
        $captured = @(Invoke-CertificateRenewalInControlPlane)

        $captured.Count | Should -Be 0
    }

    It 'Invoke-CertificateRenewalInControlPlane throws and writes no CLI message when kube-apiserver does not become healthy' {
        Mock Assert-KubeApiServerHealth { $false }
        $emitted = [System.Collections.Generic.List[object]]::new()
        $thrown = $null

        try {
            Invoke-CertificateRenewalInControlPlane | ForEach-Object { $emitted.Add($_) }
        }
        catch {
            $thrown = $_
        }

        $thrown.Exception.Message | Should -BeExactly 'kube-apiserver is not healthy after certificate renewal in time'
        $emitted.Count | Should -Be 0
    }
}

# The control plane and the vEthernet switch that the renewal started or created are stopped and removed at the end, but
# not while the clusterip-webhook-auth.sh run of the client certificate renewal may still be active on the control-plane
# node: that would interrupt the run while it may still be replacing, verifying or restoring the kube-apiserver client
# certificate. Stop-ControlPlaneIfStartedByThisScript is not mocked here; wsl, Stop-VM and Remove-KubeSwitch are.
Describe 'renew.ps1 control-plane cleanup' -Tag 'unit', 'ci', 'certificate' {
    BeforeAll {
        $script:controlPlaneGlobals = @('isWsl', 'isControlPlaneStartedByMe', 'isControlPlaneSwitchCreatedByMe', 'controlPlaneVMHostName', 'controlPlaneSwitchName')
        $script:savedGlobals = @(Get-Variable -Name $script:controlPlaneGlobals -Scope Global -ErrorAction SilentlyContinue)

        # Result of a renew run without an exit status, as Invoke-ClusterIPWebhookAuth reports it.
        function New-RenewResultWithoutExitStatus {
            param(
                [Parameter(Mandatory = $true)][string]$Status,
                [Parameter(Mandatory = $true)][string]$Reason,
                [Parameter(Mandatory = $true)][string]$RemoteProcessState
            )
            $result = New-WebhookAuthResult -Arguments @('renew') -Attempt 1
            $result.RunId = '20260101T000000Z-0123abcd'
            $result.RunDirectory = '/var/lib/k2s/webhook-auth/runs/20260101T000000Z-0123abcd'
            $result.RemoteProcessState = $RemoteProcessState
            Set-WebhookAuthStatus -Result $result -Status $Status -Reason $Reason -Message "renew: $Reason"
            return $result
        }

        # The [ClusterIP-Webhook][Warn] lines written to the console.
        function Get-ConsoleWarning {
            return @($script:logged | Where-Object { $_.Console -and $_.Message.StartsWith('[ClusterIP-Webhook][Warn] ') } | ForEach-Object { $_.Message })
        }
    }

    AfterAll {
        Remove-Variable -Name $script:controlPlaneGlobals -Scope Global -ErrorAction SilentlyContinue
        foreach ($variable in $script:savedGlobals) {
            Set-Variable -Name $variable.Name -Value $variable.Value -Scope Global
        }
    }

    BeforeEach {
        $EncodeStructuredOutput = $true
        $MessageType = 'CmdResult'
        $Force = $false
        $global:isWsl = $false
        $global:isControlPlaneStartedByMe = $false
        $global:isControlPlaneSwitchCreatedByMe = $false
        $global:controlPlaneVMHostName = 'KubeMaster'
        $global:controlPlaneSwitchName = 'KubeSwitch'
        # By default this command starts the control-plane VM and creates its switch (see Start-ControlPlaneIfNotRunning).
        $script:startedByMe = $true
        $script:switchCreatedByMe = $true
        $script:logged = [System.Collections.Generic.List[object]]::new()

        Mock Write-Log { $script:logged.Add([pscustomobject]@{ Message = "$Messages"; Console = [bool]$Console }) }
        Mock Start-ControlPlaneIfNotRunning {
            $global:isControlPlaneStartedByMe = $script:startedByMe
            $global:isControlPlaneSwitchCreatedByMe = $script:switchCreatedByMe
        }
        Mock Assert-CertificateExpiry { $true }
        Mock Assert-KubeApiServerHealth { $true }
        Mock Invoke-WebhookCertificateRenewal { $true }
        Mock Invoke-CmdOnControlPlaneViaSSHKey { [pscustomobject]@{ Success = $true; Output = 'deployment.apps/clusterip-webhook'; ExitCode = 0 } }
        Mock Invoke-ClusterIPWebhookAuthCommand { New-RenewResult -ExitCode 0 -Log $script:SuccessLog }
        Mock wsl { }
        Mock Stop-VM { }
        Mock Remove-KubeSwitch { }
    }

    Context 'the clusterip-webhook-auth.sh run may still be active' {
        It 'keeps the control plane and the switch that this command started when <Case>' -TestCases @(
            @{ Case = 'the run is still running at the deadline'; Status = 'Unknown'; Reason = 'Timeout'; RemoteProcessState = 'Running' }
            @{ Case = 'the state of the run is undetermined'; Status = 'Unknown'; Reason = 'NoAnswer'; RemoteProcessState = 'Undetermined' }
            @{ Case = 'observing the run failed locally'; Status = 'Unknown'; Reason = 'LocalError'; RemoteProcessState = 'Undetermined' }
            @{ Case = 'another run is in progress'; Status = 'Busy'; Reason = 'RunInProgress'; RemoteProcessState = 'NotStarted' }
            @{ Case = 'another run holds the lock'; Status = 'Busy'; Reason = 'Locked'; RemoteProcessState = 'Exited' }
        ) {
            $script:renewResult = if ($Reason -ceq 'Locked') {
                New-RenewResult -ExitCode 1 -Log @("[ClusterIPWebhookAuth] ERROR: $script:LockMessage")
            }
            else {
                New-RenewResultWithoutExitStatus -Status $Status -Reason $Reason -RemoteProcessState $RemoteProcessState
            }
            $script:renewResult.Status | Should -BeExactly $Status
            Mock Invoke-ClusterIPWebhookAuthCommand { $script:renewResult }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            $run.Results[0].Error.Code | Should -BeExactly 'certificate-renew-failure'
            Should -Invoke Stop-VM -Times 0 -Exactly
            Should -Invoke wsl -Times 0 -Exactly
            Should -Invoke Remove-KubeSwitch -Times 0 -Exactly
            $warnings = Get-ConsoleWarning
            $warnings.Count | Should -Be 4
            $warnings[0] | Should -BeLike "*may still be active on the control-plane node (status '$Status', remote process state '$RemoteProcessState')*The control plane must keep running until the run has reached a final state."
            $warnings[1] | Should -BeLike "*control plane 'KubeMaster' that this command started is therefore not stopped."
            $warnings[2] | Should -BeLike "*switch 'KubeSwitch' that this command created is therefore not removed."
            $warnings[3] | Should -BeLike '*Manual recovery may be required*/var/lib/k2s/webhook-auth/runs*'
        }

        It 'keeps the control plane and the switch that this command started when <Case>' -TestCases @(
            @{ Case = 'the command fails and the outcome is unknown' }
            @{ Case = 'the command returns no result' }
            @{ Case = 'the command returns two results' }
        ) {
            switch ($Case) {
                'the command fails and the outcome is unknown' {
                    Mock Invoke-ClusterIPWebhookAuthCommand { throw '[ClusterIP-Webhook] clusterip-webhook-auth.sh renew could not be run to completion: ssh.exe did not end within 120 seconds' }
                }
                'the command returns no result' {
                    Mock Invoke-ClusterIPWebhookAuthCommand { }
                }
                'the command returns two results' {
                    Mock Invoke-ClusterIPWebhookAuthCommand { New-RenewResult -ExitCode 0 -Log $script:SuccessLog; New-RenewResult -ExitCode 0 -Log $script:SuccessLog }
                }
            }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            $run.Results[0].Error.Code | Should -BeExactly 'certificate-renew-failure'
            Should -Invoke Stop-VM -Times 0 -Exactly
            Should -Invoke wsl -Times 0 -Exactly
            Should -Invoke Remove-KubeSwitch -Times 0 -Exactly
            $warnings = Get-ConsoleWarning
            $warnings.Count | Should -Be 4
            $warnings[0] | Should -BeLike "*(status 'Unknown', remote process state 'Undetermined')*"
        }

        It 'does not shut down the WSL instance that this command started' {
            $global:isWsl = $true
            $script:switchCreatedByMe = $false
            $script:renewResult = New-RenewResultWithoutExitStatus -Status 'Unknown' -Reason 'Timeout' -RemoteProcessState 'Running'
            Mock Invoke-ClusterIPWebhookAuthCommand { $script:renewResult }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            Should -Invoke wsl -Times 0 -Exactly
            Should -Invoke Stop-VM -Times 0 -Exactly
            Should -Invoke Remove-KubeSwitch -Times 0 -Exactly
            $warnings = Get-ConsoleWarning
            $warnings.Count | Should -Be 3
            $warnings[1] | Should -BeLike "*control plane 'KubeMaster' that this command started is therefore not stopped."
        }

        It 'leaves a control plane that was already running untouched' {
            $script:startedByMe = $false
            $script:switchCreatedByMe = $false
            $script:renewResult = New-RenewResultWithoutExitStatus -Status 'Unknown' -Reason 'Timeout' -RemoteProcessState 'Running'
            Mock Invoke-ClusterIPWebhookAuthCommand { $script:renewResult }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            Should -Invoke Stop-VM -Times 0 -Exactly
            Should -Invoke wsl -Times 0 -Exactly
            Should -Invoke Remove-KubeSwitch -Times 0 -Exactly
            $warnings = Get-ConsoleWarning
            $warnings.Count | Should -Be 2
            $warnings[0] | Should -BeLike '*may still be active*'
            $warnings[1] | Should -BeLike '*Manual recovery may be required*'
        }
    }

    Context 'the clusterip-webhook-auth.sh run has ended or was not started' {
        It 'stops the control plane and removes the switch that this command started after a successful renewal' {
            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            $run.Results[0].Error | Should -BeNullOrEmpty
            Should -Invoke Invoke-ClusterIPWebhookAuthCommand -Times 1 -Exactly
            Should -Invoke Stop-VM -Times 1 -Exactly -ParameterFilter { $Name -ceq 'KubeMaster' }
            Should -Invoke Remove-KubeSwitch -Times 1 -Exactly
            Should -Invoke wsl -Times 0 -Exactly
            @(Get-ConsoleWarning).Count | Should -Be 0
        }

        It 'stops the control plane and removes the switch that this command started after <Case>' -TestCases @(
            @{ Case = 'a failed renewal (exit code 1)'; ExitCode = 1 }
            @{ Case = 'a restored client certificate (exit code 5)'; ExitCode = 5 }
            @{ Case = 'an unconfirmed restore (exit code 6)'; ExitCode = 6 }
            @{ Case = 'a run ended by a signal (exit code 143)'; ExitCode = 143 }
            @{ Case = 'a vanished run'; ExitCode = $null; Status = 'Unknown'; Reason = 'ProcessVanished'; RemoteProcessState = 'Vanished' }
            @{ Case = 'a run that could not be staged'; ExitCode = $null; Status = 'StagingFailed'; Reason = 'Staging'; RemoteProcessState = 'NotStarted' }
        ) {
            $script:renewResult = if ($null -ne $ExitCode) {
                New-RenewResult -ExitCode $ExitCode
            }
            else {
                New-RenewResultWithoutExitStatus -Status $Status -Reason $Reason -RemoteProcessState $RemoteProcessState
            }
            Mock Invoke-ClusterIPWebhookAuthCommand { $script:renewResult }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            $run.Results[0].Error.Code | Should -BeExactly 'certificate-renew-failure'
            Should -Invoke Stop-VM -Times 1 -Exactly -ParameterFilter { $Name -ceq 'KubeMaster' }
            Should -Invoke Remove-KubeSwitch -Times 1 -Exactly
            @(Get-ConsoleWarning).Count | Should -Be 0
        }

        It 'shuts down the WSL instance that this command started after a confirmed failure' {
            $global:isWsl = $true
            $script:switchCreatedByMe = $false
            $script:renewResult = New-RenewResult -ExitCode 1
            Mock Invoke-ClusterIPWebhookAuthCommand { $script:renewResult }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            Should -Invoke wsl -Times 1 -Exactly -ParameterFilter { @($Arguments) -ceq '--shutdown' }
            Should -Invoke Remove-KubeSwitch -Times 0 -Exactly
        }

        It 'stops the control plane and removes the switch that this command started when a step before the webhook fails' {
            Mock Assert-CertificateExpiry { throw 'certificate check failed' }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            $run.Results[0].Error.Message | Should -BeExactly 'certificate check failed'
            Should -Invoke Invoke-ClusterIPWebhookAuthCommand -Times 0 -Exactly
            Should -Invoke Stop-VM -Times 1 -Exactly
            Should -Invoke Remove-KubeSwitch -Times 1 -Exactly
        }

        It 'leaves a control plane that was already running untouched after <Case>' -TestCases @(
            @{ Case = 'a successful renewal'; ExitCode = 0 }
            @{ Case = 'a failed renewal'; ExitCode = 1 }
        ) {
            $script:startedByMe = $false
            $script:switchCreatedByMe = $false
            $script:renewResult = if ($ExitCode -eq 0) { New-RenewResult -ExitCode 0 -Log $script:SuccessLog } else { New-RenewResult -ExitCode $ExitCode }
            Mock Invoke-ClusterIPWebhookAuthCommand { $script:renewResult }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            Should -Invoke Stop-VM -Times 0 -Exactly
            Should -Invoke wsl -Times 0 -Exactly
            Should -Invoke Remove-KubeSwitch -Times 0 -Exactly
            @(Get-ConsoleWarning).Count | Should -Be 0
        }
    }
}
