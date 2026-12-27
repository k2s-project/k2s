# SPDX-FileCopyrightText: © 2024 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

#Requires -RunAsAdministrator

$logModule = "$PSScriptRoot/../../lib/modules/windows/infra/k2s.infra.module/log/log.module.psm1"
$k8sApiModule = "$PSScriptRoot/../../lib/modules/windows/cluster/k2s.cluster.module/k8s-api/k8s-api.module.psm1"

Import-Module $logModule, $k8sApiModule

<#
.DESCRIPTION
Returns the path to the shared Windows Exporter manifests directory.
#>
function Get-WindowsExporterManifestDir {
    return "$PSScriptRoot\..\common\manifests\windows-exporter"
}

<#
.DESCRIPTION
Deletes monitoring custom resources while the operator is still running.
If the operator does not remove them in time, this function removes their finalizers to ensure deletion.
#>
function Remove-MonitoringCustomResources {
    param (
        [Parameter(Mandatory = $false)]
        [int] $TimeoutSeconds = 120
    )

    $kinds = 'alertmanagerconfigs', 'podmonitors', 'probes', 'prometheusrules', 'scrapeconfigs', 'servicemonitors', 'prometheus', 'alertmanager'
    $selector = 'app.kubernetes.io/instance=kube-prometheus-stack'
    $statusCleanupFinalizer = 'monitoring.coreos.com/status-cleanup'

    $result = Invoke-Kubectl -Params 'delete', ($kinds -join ','), '-l', $selector, '-n', 'monitoring', '--ignore-not-found', '--wait=true', "--timeout=$($TimeoutSeconds)s"
    $remaining = Invoke-Kubectl -Params 'get', ($kinds -join ','), '-l', $selector, '-n', 'monitoring', '-o', 'name', '--ignore-not-found'
    if (-not $remaining.Success) {
        throw "[Monitoring] Failed to verify custom resource deletion: $($remaining.Output)"
    }

    $remainingNames = @($remaining.Output) | Where-Object { -not [string]::IsNullOrWhiteSpace($_) }
    if ($result.Success -and $remainingNames.Count -eq 0) {
        return
    }

    Write-Log "[Monitoring] Custom resources were not removed by the operator in time, removing finalizers: $($result.Output)" -Console

    foreach ($name in $remainingNames) {
        $resource = Invoke-Kubectl -Params 'get', $name, '-n', 'monitoring', '-o', 'json'
        if (-not $resource.Success) {
            throw "[Monitoring] Failed to inspect finalizers for '$name': $($resource.Output)"
        }

        try {
            $resourceObject = ($resource.Output -join [Environment]::NewLine) | ConvertFrom-Json -ErrorAction Stop
        }
        catch {
            throw "[Monitoring] Failed to parse finalizers for '$name': $($_.Exception.Message)"
        }

        $finalizers = @($resourceObject.metadata.finalizers)
        if ($finalizers -notcontains $statusCleanupFinalizer) {
            continue
        }

        $preservedFinalizers = @($finalizers | Where-Object { $_ -ne $statusCleanupFinalizer })
        $finalizerValue = $null
        if ($preservedFinalizers.Count -gt 0) {
            $finalizerValue = [object[]]$preservedFinalizers
        }
        $patchBody = @{metadata = @{finalizers = $finalizerValue }} | ConvertTo-Json -Compress
        $patch = Invoke-Kubectl -Params 'patch', $name, '-n', 'monitoring', '--type=merge', '-p', $patchBody
        if (-not $patch.Success) {
            throw "[Monitoring] Failed to remove the status cleanup finalizer from '$name': $($patch.Output)"
        }
        $patch.Output | Write-Log
    }

    [void](Invoke-Kubectl -Params 'wait', '--for=delete', ($kinds -join ','), '-l', $selector, '-n', 'monitoring', '--timeout=30s')

    $remaining = Invoke-Kubectl -Params 'get', ($kinds -join ','), '-l', $selector, '-n', 'monitoring', '-o', 'name', '--ignore-not-found'
    if (-not $remaining.Success) {
        throw "[Monitoring] Failed to verify custom resource deletion after finalizer cleanup: $($remaining.Output)"
    }

    $remainingNames = @($remaining.Output) | Where-Object { -not [string]::IsNullOrWhiteSpace($_) }
    if ($remainingNames.Count -gt 0) {
        throw "[Monitoring] Custom resources remain after finalizer cleanup: $($remainingNames -join ', ')"
    }
}

<#
.DESCRIPTION
Writes the usage notes for dashboard for the user.
#>
function Write-UsageForUser {
    @'
                                        USAGE NOTES
 To open Grafana dashboard, please use one of the options:

 Option 1: Access via ingress
 Please install either ingress nginx addon or ingress traefik addon from k2s,
 or you can install them on your own.
 Enable ingress controller via k2s cli
 eg. k2s addons enable ingress nginx
 Once the ingress controller is running in the cluster, run the command to enable monitoring
 k2s addons enable monitoring
 The Grafana dashboard will be accessible on the following URL:
 https://k2s.cluster.local/monitoring

 Option 2: Port-forwarding
 Use port-forwarding to the Grafana dashboard using the command below:
 kubectl -n monitoring port-forward svc/kube-prometheus-stack-grafana 3000:80

 In this case, the Grafana dashboard will be accessible on the following URL:
 http://localhost:3000/monitoring
'@ -split "`r`n" | ForEach-Object { Write-Log $_ -Console }
}
