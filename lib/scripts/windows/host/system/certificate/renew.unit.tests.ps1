# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

# Result reporting of renew.ps1 (k2s system certificate renew): the outcome is reported to the CLI exactly once, no
# output of a renewal step can turn a failed renewal into a reported success, and a stopped K2s is reported instead of
# started. renew.ps1 itself is never run: its functions are loaded from the AST, the real Send-ToCli and New-Error build
# the CLI messages, and every step that would reach the control-plane node (SSH, kubectl, Hyper-V, WSL) is a stub
# replaced by a mock.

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
            'Assert-CertificateExpiry',
            'Test-ControlPlaneAvailability',
            'Invoke-CertificateRenewalInControlPlane',
            'Restart-ControlPlaneNode',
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
    function Get-SetupInfo { }
    function Get-IsVmRunning { param([string]$Name) }
    function Get-IsWslRunning { param([string]$Name) }
    if (-not (Get-Command Get-Service -ErrorAction SilentlyContinue)) {
        function Get-Service { [CmdletBinding()] param([string]$Name) }
    }
    function Assert-KubeApiServerHealth { param([int]$MaxWaitSeconds, [int]$RetryIntervalSeconds) }
    function Invoke-CertificateRenewalForKubeletInControlPlane { }
    function Invoke-CertificateRenewalForControlPlanePods { }
    function Invoke-KubeConfigRefreshOnHost { }
    function Invoke-WebhookCertificateRenewal { }
    function Invoke-ClusterIPWebhookAuthCommand { param([string]$Command, [switch]$Force, [string]$InstallationPath, [string]$Operation) }
    function Invoke-CmdOnControlPlaneViaSSHKey { param([string]$CmdToExecute, [int]$Timeout, [switch]$IgnoreErrors, [switch]$NoLog) }
    function Stop-VM { [CmdletBinding()] param([string]$Name, [switch]$Force) }
    function Start-VM { [CmdletBinding()] param([string]$Name) }
    function wsl { }
    function Start-WSL { }
    function Wait-ForSSHConnectionToLinuxVMViaSshKey { }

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
        $global:isWsl = $false
        $global:controlPlaneVMHostName = 'kubemaster'

        Mock Write-Log { }
        Mock Get-SetupInfo { [pscustomobject]@{ Name = 'k2s'; Error = $null } }
        Mock Get-IsVmRunning { $true }
        Mock Get-IsWslRunning { $true }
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
            $script:steps | Should -Be @('serving', 'client')
            Should -Invoke Invoke-ClusterIPWebhookAuthCommand -Times 1 -Exactly -ParameterFilter {
                $Command -ceq 'renew' -and $Operation -ceq 'Certificate renewal' -and -not [bool]$PesterBoundParameters['Force']
            }
            Should -Invoke Invoke-CmdOnControlPlaneViaSSHKey -Times 1 -Exactly -ParameterFilter { $CmdToExecute -ceq $script:WebhookQuery -and $IgnoreErrors }
            Should -Invoke Invoke-CertificateRenewalForControlPlanePods -Times 0 -Exactly
            Should -Invoke Invoke-KubeConfigRefreshOnHost -Times 1 -Exactly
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

    Context 'K2s not running' {
        It 'reports the system error once as a warning and renews nothing when the control-plane VM is stopped' {
            Mock Get-IsVmRunning { $false }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            $run.Results[0].Error.Code | Should -BeExactly 'system-not-running'
            $run.Results[0].Error.Severity | Should -Be 3
            Should -Invoke Get-IsVmRunning -Times 1 -Exactly -ParameterFilter { $Name -ceq 'kubemaster' }
            Should -Invoke Assert-CertificateExpiry -Times 0 -Exactly
            Should -Invoke Invoke-CmdOnControlPlaneViaSSHKey -Times 0 -Exactly
            Should -Invoke Invoke-ClusterIPWebhookAuthCommand -Times 0 -Exactly
        }

        It 'checks the WSL control plane on a WSL setup' {
            $global:isWsl = $true
            Mock Get-IsWslRunning { $false }

            $run = Invoke-RenewalUnderTest

            $run.Results[0].Error.Code | Should -BeExactly 'system-not-running'
            Should -Invoke Get-IsWslRunning -Times 1 -Exactly -ParameterFilter { $Name -ceq 'kubemaster' }
            Should -Invoke Get-IsVmRunning -Times 0 -Exactly
        }

        It 'reports a missing installation and renews nothing' {
            Mock Get-SetupInfo { [pscustomobject]@{ Name = $null; Error = 'system-not-installed' } }

            $run = Invoke-RenewalUnderTest

            $run.Messages.Count | Should -Be 1
            $run.Results[0].Error.Code | Should -BeExactly 'system-not-installed'
            Should -Invoke Get-IsVmRunning -Times 0 -Exactly
            Should -Invoke Assert-CertificateExpiry -Times 0 -Exactly
        }
    }

    Context 'Windows worker services stopped' {
        It 'renews the certificates since only the control plane is checked' {
            $Force = $true
            Mock Get-Service { [pscustomobject]@{ Name = $Name; Status = 'Stopped' } }

            $run = Invoke-RenewalUnderTest

            $run.Results[0].Error | Should -BeNullOrEmpty
            Should -Invoke Invoke-CertificateRenewalForControlPlanePods -Times 1 -Exactly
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
    It 'Invoke-WebhookClientCertificateRenewal returns no output when the renewal succeeds' {
        $captured = @(Invoke-WebhookClientCertificateRenewal)

        $captured.Count | Should -Be 0
    }

    It 'Invoke-WebhookClientCertificateRenewal throws and writes no CLI message when renew ends with exit code 6' {
        $script:renewResult = New-RenewResult -ExitCode 6
        Mock Invoke-ClusterIPWebhookAuthCommand { $script:renewResult }
        $emitted = [System.Collections.Generic.List[object]]::new()
        $thrown = $null

        try {
            Invoke-WebhookClientCertificateRenewal | ForEach-Object { $emitted.Add($_) }
        }
        catch {
            $thrown = $_
        }

        $thrown | Should -Not -BeNullOrEmpty
        $thrown.Exception.Message | Should -BeLike 'ClusterIP webhook client certificate renewal failed: *Manual recovery is required*'
        $emitted.Count | Should -Be 0
    }

    It 'Invoke-WebhookClientCertificateRenewal throws when the outcome of the run stays unknown' {
        Mock Invoke-ClusterIPWebhookAuthCommand { throw 'ssh.exe did not end within 120 seconds' }

        { Invoke-WebhookClientCertificateRenewal } | Should -Throw 'ClusterIP webhook client certificate renewal failed: ssh.exe did not end within 120 seconds'
    }

    It 'Assert-CertificateExpiry throws when a certificate is missing' {
        Mock Invoke-CmdOnControlPlaneViaSSHKey { [pscustomobject]@{ Success = $true; Output = '{"certificates":[{"name":"apiserver","residualTime":0,"missing":true},{"name":"admin.conf","residualTime":100,"missing":false}]}' } }

        { Assert-CertificateExpiry } | Should -Throw "The following certificates are missing: apiserver; 'kubeadm certs renew' cannot create missing certificates, so no certificate was renewed."
    }

    It 'Assert-CertificateExpiry reports expired certificates' {
        Mock Invoke-CmdOnControlPlaneViaSSHKey { [pscustomobject]@{ Success = $true; Output = '{"certificates":[{"name":"apiserver","residualTime":0,"missing":false}]}' } }

        Assert-CertificateExpiry | Should -BeFalse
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

    It 'Restart-ControlPlaneNode throws and starts nothing when the control-plane VM cannot be stopped' {
        $global:isWsl = $false
        Mock Stop-VM { Write-Error 'The operation failed.' }
        Mock Start-VM { }
        Mock Wait-ForSSHConnectionToLinuxVMViaSshKey { }

        { Restart-ControlPlaneNode } | Should -Throw 'The operation failed.'
        Should -Invoke Start-VM -Times 0 -Exactly
        Should -Invoke Wait-ForSSHConnectionToLinuxVMViaSshKey -Times 0 -Exactly
    }

    It 'Restart-ControlPlaneNode throws and starts nothing when WSL cannot be shut down' {
        $global:isWsl = $true
        Mock wsl { $global:LASTEXITCODE = 1 }
        Mock Start-WSL { }
        Mock Wait-ForSSHConnectionToLinuxVMViaSshKey { }

        { Restart-ControlPlaneNode } | Should -Throw 'Failed to shut down WSL (exit code 1)*'
        Should -Invoke Start-WSL -Times 0 -Exactly
        Should -Invoke Wait-ForSSHConnectionToLinuxVMViaSshKey -Times 0 -Exactly
    }

    It 'Restart-ControlPlaneNode waits for the restarted control-plane VM' {
        $global:isWsl = $false
        Mock Stop-VM { }
        Mock Start-VM { }
        Mock Wait-ForSSHConnectionToLinuxVMViaSshKey { }

        Restart-ControlPlaneNode

        Should -Invoke Stop-VM -Times 1 -Exactly -ParameterFilter { $Name -ceq $global:controlPlaneVMHostName }
        Should -Invoke Start-VM -Times 1 -Exactly
        Should -Invoke Wait-ForSSHConnectionToLinuxVMViaSshKey -Times 1 -Exactly
    }
}
