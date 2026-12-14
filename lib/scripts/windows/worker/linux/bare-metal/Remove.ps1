# SPDX-FileCopyrightText: © 2024 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

#Requires -RunAsAdministrator

Param(
    [string] $NodeName = $(throw 'Argument missing: NodeName'),
    [string] $UserName = '',
    [string] $IpAddress = '',
    [switch] $ShowLogs = $false,
    [string] $AdditionalHooksDir = '',
    [switch] $SkipHeaderDisplay = $false
)

$preparationStopwatch = [system.diagnostics.stopwatch]::StartNew()

$infraModule =   "$PSScriptRoot\..\..\..\..\..\modules\windows\infra\k2s.infra.module\k2s.infra.module.psm1"
$nodeModule =    "$PSScriptRoot\..\..\..\..\..\modules\windows\node\k2s.node.module\k2s.node.module.psm1"
$clusterModule = "$PSScriptRoot\..\..\..\..\..\modules\windows\cluster\k2s.cluster.module\k2s.cluster.module.psm1"
Import-Module $infraModule, $nodeModule, $clusterModule

Initialize-Logging -ShowLogs:$ShowLogs

$ErrorActionPreference = 'Stop'

# make sure we are at the right place for install
$installationPath = Get-KubePath
Set-Location $installationPath

$k8sFormattedNodeName = $NodeName.ToLower()
$ownership = Test-IsManagedOrLegacyNode -NodeName $k8sFormattedNodeName
if ($ownership -eq 'Unmanaged') {
    throw "Refusing to remove node '$k8sFormattedNodeName': it is not a K2s-managed additional worker node."
}

$node = Get-NodeConfig -NodeName $NodeName

if ($null -ne $node) {
    if ($UserName -eq '') {
        $UserName = $node.UserName
    }

    if ($IpAddress -eq '') {
        $IpAddress = $node.IpAddress
    }
}

if ($ownership -eq 'NotFound' -and [string]::IsNullOrWhiteSpace($UserName) -and [string]::IsNullOrWhiteSpace($IpAddress)) {
    throw "Node '$k8sFormattedNodeName' was not found in the Kubernetes API or cluster.json. Pass --ip-addr and --username to clean up an orphaned node."
}

$isNodeReachable = $false
if (-not [string]::IsNullOrWhiteSpace($UserName) -and -not [string]::IsNullOrWhiteSpace($IpAddress)) {
    $connectionCheck = (Invoke-CmdOnVmViaSSHKey -CmdToExecute 'which ls' -UserName $UserName -IpAddress $IpAddress)
    $isNodeReachable = $connectionCheck.Success
    if (!$isNodeReachable) {
        Write-Log "[WARN] Cannot connect to the computer with IP address '$IpAddress'. The node/VM may already be deleted. Proceeding with cluster-side cleanup only." -Console
    }
} else {
    Write-Log "[WARN] SSH Username or IpAddress not available for '$NodeName' (e.g., self-joined node). Proceeding with cluster-side and host-route cleanup only." -Console
}

if ($isNodeReachable) {
    $actualHostname = (Invoke-CmdOnVmViaSSHKey -CmdToExecute 'echo $(hostname)' -UserName $UserName -IpAddress $IpAddress).Output
    if ($k8sFormattedNodeName -ne $actualHostname.ToLower()) {
        throw "The passed NodeName '$NodeName' is not the name of the node with IP '$IpAddress' ($actualHostname)"
    }

    Write-Log 'Stop the worker node'
    try {
        & "$PSScriptRoot\Stop.ps1" -AdditionalHooksDir $AdditionalHooksDir -ShowLogs:$ShowLogs -SkipHeaderDisplay:$SkipHeaderDisplay -NodeName $NodeName
    } catch {
        Write-Log "[WARN] Stop step during remove for '$NodeName' reported: $($_.Exception.Message). Continuing with node cleanup." -Console
    }
} else {
    try {
        Stop-LinuxWorkerNode -NodeName $k8sFormattedNodeName -AdditionalHooksDir $AdditionalHooksDir -SkipHeaderDisplay:$SkipHeaderDisplay
    } catch {
        Write-Log "[WARN] Host route/VFP cleanup during remove for '$NodeName' reported: $($_.Exception.Message)"
    }
}

$workerNodeParams = @{
    NodeName = $NodeName
    UserName = $UserName
    IpAddress = $IpAddress
    AdditionalHooksDir = $AdditionalHooksDir
    SkipRemoteCleanup = (-not $isNodeReachable)
}
Remove-LinuxWorkerNode @workerNodeParams

Write-Log "Current state of kubernetes nodes:`n"
Start-Sleep 2
$kubeToolsPath = Get-KubeToolsPath
&"$kubeToolsPath\kubectl.exe" get nodes -o wide 2>&1 | ForEach-Object { "$_" } | Write-Log

Write-Log '---------------------------------------------------------------'
Write-Log "Linux computer with IP '$IpAddress' and hostname '$NodeName' removed from the cluster.   Total duration: $('{0:hh\:mm\:ss}' -f $preparationStopwatch.Elapsed )"
Write-Log '---------------------------------------------------------------'
