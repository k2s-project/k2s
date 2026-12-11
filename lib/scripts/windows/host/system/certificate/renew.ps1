# SPDX-FileCopyrightText: © 2025 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

#Requires -RunAsAdministrator

<#
.SYNOPSIS
Renews the kubernetes certificates
.DESCRIPTION
Renews the kubernetes certificates. The renewal is performed only if a certificate has expired.
However, the renewal can be enforced explicitly by the user. Missing certificates are reported and nothing is renewed.
The control plane must be running.
.PARAMETER Force
If set to $true, then the certificate renewal is performed irrespective of expiration.
.EXAMPLE
PS> .\renew.ps1 -Force
#>

param (
    [parameter(Mandatory = $false, HelpMessage = 'If set to $true, then the certificate renewal is performed irrespective of expiration.')]
    [switch] $Force,

    [Parameter(Mandatory = $false, HelpMessage = 'If set to $true, then the logs are written into the console with more verbosity.')]
    [switch] $ShowLogs,

    [parameter(Mandatory = $false, HelpMessage = 'If set to true, will encode and send the result as structured data to the CLI.')]
    [switch] $EncodeStructuredOutput,

    [parameter(Mandatory = $false, HelpMessage = 'Message type of the encoded structure; applies only if EncodeStructuredOutput was set to true.')]
    [string] $MessageType
)

$infraModule =   "$PSScriptRoot\..\..\..\..\..\modules\windows\infra\k2s.infra.module\k2s.infra.module.psm1"
$nodeModule =    "$PSScriptRoot\..\..\..\..\..\modules\windows\node\k2s.node.module\k2s.node.module.psm1"
$clusterModule = "$PSScriptRoot\..\..\..\..\..\modules\windows\cluster\k2s.cluster.module\k2s.cluster.module.psm1"

Import-Module $infraModule, $nodeModule, $clusterModule

Initialize-Logging -ShowLogs:$ShowLogs

$global:isWsl = Get-ConfigWslFlag
$global:controlPlaneVMHostName = Get-ConfigControlPlaneNodeHostname
$global:controlPlaneVMHostNameLower = $global:controlPlaneVMHostName.ToLower()

function Assert-CertificateExpiry() {
    Write-Log "Checking certificate expiration on the control plane..."
    $command = "sudo kubeadm certificates check-expiration -o json"
    $output = (Invoke-CmdOnControlPlaneViaSSHKey $command).Output

    $certificatesInfo = $output | ConvertFrom-Json
     Write-Log "Certificate Expiration Info"
    $certificatesInfo.certificates | ForEach-Object {
        Write-Log "Name: $($_.name), Expiration Date: $($_.expirationDate), Residual Time: $($_.residualTime), Missing: $($_.missing)"
    }

    # 'kubeadm certs renew' skips missing certificates, and restarting the control plane without them would leave it down.
    $missingCertificates = @($certificatesInfo.certificates | Where-Object { $_.missing -eq $true })
    if ($missingCertificates.Count -gt 0) {
        throw "The following certificates are missing: $(($missingCertificates | ForEach-Object { $_.name }) -join ', '); 'kubeadm certs renew' cannot create missing certificates, so no certificate was renewed."
    }

    $expiredCertificates = $certificatesInfo.certificates | Where-Object { $_.residualTime -le 0 }

    if ($expiredCertificates) {
        Write-Log "[Warning] The following certificates have expired:" -Console
        $expiredCertificates | ForEach-Object {
            Write-Log "Certificate Name: $($_.name), Expiration Date: $($_.expirationDate)" -Console
        }
        return $false
    }
    Write-Log "All certificates are valid and not expired." -Console
    return $true
}

function Assert-KubeApiServerHealth {
    param (
        [int] $MaxWaitSeconds = 300,
        [int] $RetryIntervalSeconds = 10
    )

    Write-Log "Checking if kube-apiserver is ready and available..."

    $elapsedTime = 0
    while ($elapsedTime -lt $MaxWaitSeconds) {
        $command = "curl -k -s -o /dev/null -w '%{http_code}' https://localhost:6443/readyz"

        $responseCode = (Invoke-CmdOnControlPlaneViaSSHKey $command).Output

        if ($responseCode -eq "200") {
            Write-Log "kube-apiserver is ready and available." -Console
            return $true
        }

        Write-Log "kube-apiserver is not ready yet. Retrying in $RetryIntervalSeconds seconds..."
        Start-Sleep -Seconds $RetryIntervalSeconds
        $elapsedTime += $RetryIntervalSeconds
    }

    Write-Log "[ERROR] kube-apiserver did not become ready within $MaxWaitSeconds seconds." -Console
    return $false
}

function Send-ErrorToCli {
    Param(
        [string]$ErrorMessage
    )
    if ($EncodeStructuredOutput -eq $true) {
        $err = New-Error -Code 'certificate-renew-failure' -Message $ErrorMessage
        Send-ToCli -MessageType $MessageType -Message @{Error = $err }
        return
    }

    Write-Log $ErrorMessage -Error
}

function Restart-ControlPlaneNode {
    Write-Log "Restarting Control Plane Node" -Console
    # A control plane that is not restarted keeps the previous certificates, so a failed restart must not be ignored.
    if ($global:isWsl) {
        wsl --shutdown
        if ($LASTEXITCODE -ne 0) {
            throw "Failed to shut down WSL (exit code $LASTEXITCODE); the control plane still uses the previous certificates"
        }
        Start-WSL
    } else {
        Stop-VM -Name $global:controlPlaneVMHostName -Force -WarningAction SilentlyContinue -ErrorAction Stop
        Start-VM -Name $global:controlPlaneVMHostName -ErrorAction Stop
    }
    Wait-ForSSHConnectionToLinuxVMViaSshKey
}

function Restart-ControlPlaneServicesSoftly {
    (Invoke-CmdOnControlPlaneViaSSHKey 'sudo touch /etc/kubernetes/manifests/etcd.yaml').Output | Write-Log
    (Invoke-CmdOnControlPlaneViaSSHKey 'sudo touch /etc/kubernetes/manifests/kube-apiserver.yaml').Output | Write-Log
    (Invoke-CmdOnControlPlaneViaSSHKey 'sudo touch /etc/kubernetes/manifests/kube-controller-manager.yaml').Output | Write-Log
    (Invoke-CmdOnControlPlaneViaSSHKey 'sudo touch /etc/kubernetes/manifests/kubec-scheduler.yaml').Output | Write-Log
    Write-Log 'Control plane pods restarted...' -Console
}

function Invoke-CertificateRenewalForControlPlanePods {
    (Invoke-CmdOnControlPlaneViaSSHKey 'sudo kubeadm certs renew all').Output | Write-Log
    Write-Log 'Certificates of control plane pods renewed...' -Console
    Restart-ControlPlaneNode
}

function Invoke-CertificateRenewalForKubeletInControlPlane {
    $backupDir = "/etc/kubernetes/backup"
    $createBackupDirCmd = "sudo mkdir -p $backupDir"

    (Invoke-CmdOnControlPlaneViaSSHKey $createBackupDirCmd).Output | Write-Log

    $deleteExistingKubeletConfBackupCmd = "if [ -f $backupDir/kubelet.conf.bak ]; then sudo rm -f $backupDir/kubelet.conf.bak; fi"
    (Invoke-CmdOnControlPlaneViaSSHKey $deleteExistingKubeletConfBackupCmd).Output | Write-Log

    $backupKubeletConfCmd = "sudo cp /etc/kubernetes/kubelet.conf $backupDir/kubelet.conf.bak"
    (Invoke-CmdOnControlPlaneViaSSHKey $backupKubeletConfCmd).Output | Write-Log

    $deleteKubeletConfCmd = "sudo rm -f /etc/kubernetes/kubelet.conf"
    (Invoke-CmdOnControlPlaneViaSSHKey $deleteKubeletConfCmd).Output | Write-Log

    $deleteExistingKubeletClientBackupCmd = "if ls $backupDir/kubelet-client* 1> /dev/null 2>&1; then sudo rm -f $backupDir/kubelet-client*; fi"
    (Invoke-CmdOnControlPlaneViaSSHKey $deleteExistingKubeletClientBackupCmd).Output | Write-Log

    $backupKubeletClientCmd = "sudo cp /var/lib/kubelet/pki/kubelet-client* $backupDir/"
    (Invoke-CmdOnControlPlaneViaSSHKey $backupKubeletClientCmd).Output | Write-Log

    $deleteKubeletClientCmd = "sudo rm -f /var/lib/kubelet/pki/kubelet-client*"
    (Invoke-CmdOnControlPlaneViaSSHKey $deleteKubeletClientCmd).Output | Write-Log

    $generateKubeletConfCmd = "sudo kubeadm kubeconfig user --org system:nodes --client-name system:node:$global:controlPlaneVMHostNameLower > /tmp/kubelet.conf"
    (Invoke-CmdOnControlPlaneViaSSHKey $generateKubeletConfCmd).Output | Write-Log

    $copyKubeletConfCmd = "sudo cp /tmp/kubelet.conf /etc/kubernetes/kubelet.conf"
    (Invoke-CmdOnControlPlaneViaSSHKey $copyKubeletConfCmd).Output | Write-Log

    $setPermissionsCmd = "sudo chmod 600 /etc/kubernetes/kubelet.conf"
    (Invoke-CmdOnControlPlaneViaSSHKey $setPermissionsCmd).Output | Write-Log

    Write-Log "Kubelet certificates renewed and kubelet configuration updated successfully." -Console
}

function Invoke-CertificateRenewalInControlPlane {
    Invoke-CertificateRenewalForKubeletInControlPlane
    Invoke-CertificateRenewalForControlPlanePods
    $healthStatus = Assert-KubeApiServerHealth
    if (-not (($healthStatus -is [bool]) -and $healthStatus)) {
        throw 'kube-apiserver is not healthy after certificate renewal in time'
    }
}

function Invoke-KubeConfigRefreshOnHost {
    Write-Log "Refreshing kubeconfig on host..." -Console
    Copy-KubeConfigFromControlPlaneNode
    Add-K8sContext
}

function Invoke-WebhookCertificateRenewal {
    Write-Log "Renewing clusterip-webhook certificate..." -Console

    # Trigger a rollout restart so the init container generates a fresh certificate
    $restartCmd = 'kubectl rollout restart deployment/clusterip-webhook -n k2s-webhook'
    $restartResult = Invoke-CmdOnControlPlaneViaSSHKey -CmdToExecute $restartCmd -Timeout 30 -IgnoreErrors:$true
    Write-Log "Webhook rollout restart: $($restartResult.Output)"
    if (-not $restartResult.Success) {
        Write-Log "[Warning] Failed to restart webhook deployment" -Console
        return $false
    }

    # Wait for the rollout to complete
    Write-Log "Waiting for webhook deployment to become ready..."
    $statusCmd = 'kubectl rollout status deployment/clusterip-webhook -n k2s-webhook --timeout=120s'
    $statusResult = Invoke-CmdOnControlPlaneViaSSHKey -CmdToExecute $statusCmd -Timeout 150 -IgnoreErrors:$true
    Write-Log "Webhook rollout status: $($statusResult.Output)"
    if (-not $statusResult.Success) {
        Write-Log "[Warning] Webhook deployment did not become ready after restart" -Console
        return $false
    }

    # Validate that caBundle has been set by the init container
    $caBundleCmd = "kubectl get mutatingwebhookconfiguration k2s-webhook -o jsonpath='{.webhooks[0].clientConfig.caBundle}'"
    $caBundleResult = Invoke-CmdOnControlPlaneViaSSHKey -CmdToExecute $caBundleCmd -Timeout 30 -IgnoreErrors:$true
    if (-not $caBundleResult.Success) {
        Write-Log "[Warning] Failed to query webhook caBundle" -Console
        return $false
    }
    $caBundle = ($caBundleResult.Output | Out-String).Trim()
    if ([string]::IsNullOrWhiteSpace($caBundle)) {
        Write-Log "[Warning] Webhook caBundle is empty after renewal - webhook may not be operational" -Console
        return $false
    }

    Write-Log "ClusterIP webhook certificate renewed successfully" -Console
    return $true
}

# Renews the client certificate with which kube-apiserver authenticates to the ClusterIP webhook (mutual TLS) when it
# expires within 30 days, or always with -Force, using the existing client CA (a new CA is never created). The
# certificate is verified afterwards; on failure the previous certificate is restored and verified by the script.
function Invoke-WebhookClientCertificateRenewal {
    Write-Log '[ClusterIP-Webhook] Renewing the kube-apiserver client certificate of the ClusterIP webhook if required...'
    try {
        $result = Invoke-ClusterIPWebhookAuthCommand -Command 'renew' -Force:$Force -Operation 'Certificate renewal'
        Assert-ClusterIPWebhookAuthResult -Result $result -Command 'renew' -Operation 'Certificate renewal'
    }
    catch {
        throw "ClusterIP webhook client certificate renewal failed: $($_.Exception.Message)"
    }
}

# Whether the ClusterIP webhook is deployed. A failed query or unexpected output throws instead of being taken for an
# absent webhook: the webhook certificates would otherwise be skipped silently while the renewal reports success.
function Test-ClusterIPWebhookDeployed {
    $ready = Assert-KubeApiServerHealth
    if (-not (($ready -is [bool]) -and $ready)) {
        throw 'kube-apiserver is not ready, so it cannot be determined whether the ClusterIP webhook is deployed. The ClusterIP webhook certificates were not renewed.'
    }

    $query = Invoke-CmdOnControlPlaneViaSSHKey -CmdToExecute 'kubectl get deployment clusterip-webhook -n k2s-webhook --ignore-not-found -o name' -IgnoreErrors
    $lines = @(@($query.Output) | ForEach-Object { "$_" -split "`r?`n" } | ForEach-Object { $_.Trim() } | Where-Object { $_ -ne '' })
    if (-not $query.Success) {
        $detail = if ($lines.Count -gt 0) { " ($($lines -join ' '))" } else { '' }
        throw "Could not determine whether the ClusterIP webhook is deployed: the query failed with exit code $($query.ExitCode)$detail. The ClusterIP webhook certificates were not renewed."
    }
    if ($lines -ccontains 'deployment.apps/clusterip-webhook') {
        return $true
    }
    if ($lines.Count -eq 0) {
        return $false
    }
    throw "Could not determine whether the ClusterIP webhook is deployed: the query returned unexpected output ($($lines -join ' ')). The ClusterIP webhook certificates were not renewed."
}

# Only the control plane is required: expired certificates can stop the Windows worker services, which the renewal repairs.
function Test-ControlPlaneAvailability {
    $setupInfo = Get-SetupInfo
    if ($setupInfo.Error) {
        return New-Error -Severity Warning -Code $setupInfo.Error -Message 'You have not installed K2s setup yet, please install K2s first.'
    }

    if ($global:isWsl -eq $true) {
        $running = Get-IsWslRunning -Name $global:controlPlaneVMHostName
    }
    else {
        $running = Get-IsVmRunning -Name $global:controlPlaneVMHostName
    }
    if ($running -ne $true) {
        return New-Error -Severity Warning -Code (Get-ErrCodeSystemNotRunning) -Message 'K2s is not running. To interact with the system, please start K2s first.'
    }
    return $null
}

# Renews the certificates and reports the result to the CLI exactly once. The renewal steps report failures only by
# throwing, so that no output of a step can be mistaken for the result of the renewal. K2s is not started: a failed
# 'k2s start' because of expired certificates still leaves it running for this check.
function Invoke-CertificateRenewal {
    $systemError = Test-ControlPlaneAvailability
    if ($systemError) {
        if ($EncodeStructuredOutput -eq $true) {
            Send-ToCli -MessageType $MessageType -Message @{Error = $systemError }
            return
        }
        Write-Log $systemError.Message -Error
        return
    }

    try {
        $certificatesValid = Assert-CertificateExpiry

        if (($certificatesValid -eq $false) -or ($Force -eq $true)) {
            if ($Force -eq $true) {
                Write-Log "Triggering forced certificate renewal." -Console
            }
            Invoke-CertificateRenewalInControlPlane
        }

        # Refreshed on every run, since a retry after a failed refresh finds valid certificates.
        Invoke-KubeConfigRefreshOnHost

        # Renew webhook certificate (restart deployment so init container generates fresh cert)
        if (Test-ClusterIPWebhookDeployed) {
            $webhookResult = Invoke-WebhookCertificateRenewal
            if ($webhookResult -eq $false) {
                Write-Log "[Warning] Webhook certificate renewal had issues - see logs above" -Console
            }
            Invoke-WebhookClientCertificateRenewal
        } else {
            Write-Log "ClusterIP webhook deployment not found - skipping webhook certificate renewal" -Console
        }

        if ($EncodeStructuredOutput -eq $true) {
            Send-ToCli -MessageType $MessageType -Message @{Error = $null}
        }
    }
    catch {
        Send-ErrorToCli -ErrorMessage $_.Exception.Message
    }
}

Invoke-CertificateRenewal
