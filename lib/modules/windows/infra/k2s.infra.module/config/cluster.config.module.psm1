# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0


$pathModule = "$PSScriptRoot\..\path\path.module.psm1"
$configModule = "$PSScriptRoot\config.module.psm1"
$fileModule = "$PSScriptRoot\file.module.psm1"
Import-Module $pathModule, $configModule, $fileModule

$k2sConfigDir = Get-K2sConfigDir
$clusterDescriptorFile = "$k2sConfigDir\cluster.json"

$script:K2sLabelManaged = 'k2s.io/managed'
$script:K2sLabelNodeType = 'k2s.io/node-type'
$script:K2sAnnotationSshUser = 'k2s.io/ssh-user'
$script:K2sAnnotationVmName = 'k2s.io/vm-name'
$script:K2sAnnotationProxy = 'k2s.io/proxy'

function Get-ClusterDescriptorFilePath {
    return $clusterDescriptorFile
}

function Invoke-K2sClusterConfigKubectl {
    param (
        [string[]] $Params
    )
    $kubeToolsPath = Get-KubeToolsPath
    $kubectlExe = Join-Path $kubeToolsPath 'kubectl.exe'
    if (-not (Test-Path -LiteralPath $kubectlExe -PathType Leaf)) {
        return $null
    }
    try {
        $output = & $kubectlExe @Params 2>$null
        if ($LASTEXITCODE -ne 0) {
            return $null
        }
        return ($output -join "`n")
    }
    catch {
        return $null
    }
}

function ConvertFrom-K8sNodeToNodeConfig {
    param (
        [Parameter(Mandatory = $true)]
        $K8sNode
    )
    $name = [string]$K8sNode.metadata.name
    $labels = $K8sNode.metadata.labels
    $annotations = $K8sNode.metadata.annotations

    $ipAddress = ''
    if ($K8sNode.status -and $K8sNode.status.addresses) {
        $internalAddr = @($K8sNode.status.addresses | Where-Object { $_.type -eq 'InternalIP' } | Select-Object -First 1)
        if ($internalAddr.Count -gt 0) {
            $ipAddress = [string]$internalAddr[0].address
        }
    }

    $podCIDR = if ($K8sNode.spec -and $K8sNode.spec.podCIDR) { [string]$K8sNode.spec.podCIDR } else { '' }
    $os = if ($labels -and $labels.'kubernetes.io/os') { [string]$labels.'kubernetes.io/os' } else { 'linux' }
    $role = if ($labels -and $null -ne $labels.PSObject.Properties['node-role.kubernetes.io/control-plane']) { 'control-plane' } else { 'worker' }

    $nodeType = ''
    if ($labels -and $labels.PSObject.Properties[$script:K2sLabelNodeType]) {
        $nodeType = [string]$labels.$($script:K2sLabelNodeType)
    }
    elseif ($annotations -and $annotations.PSObject.Properties[$script:K2sLabelNodeType]) {
        $nodeType = [string]$annotations.$($script:K2sLabelNodeType)
    }
    if ([string]::IsNullOrWhiteSpace($nodeType)) {
        $nodeType = 'HOST'
    }

    $username = if ($annotations -and $annotations.PSObject.Properties[$script:K2sAnnotationSshUser]) { [string]$annotations.$($script:K2sAnnotationSshUser) } else { '' }
    $vmName = if ($annotations -and $annotations.PSObject.Properties[$script:K2sAnnotationVmName]) { [string]$annotations.$($script:K2sAnnotationVmName) } else { '' }
    $proxy = if ($annotations -and $annotations.PSObject.Properties[$script:K2sAnnotationProxy]) { [string]$annotations.$($script:K2sAnnotationProxy) } else { '' }

    $obj = [PSCustomObject]@{
        Name      = $name
        IpAddress = $ipAddress
        Username  = $username
        NodeType  = $nodeType
        Role      = $role
        OS        = $os
        Proxy     = $proxy
        PodCIDR   = $podCIDR
    }
    if (-not [string]::IsNullOrWhiteSpace($vmName)) {
        $obj | Add-Member -NotePropertyName 'VmName' -NotePropertyValue $vmName
    }
    return $obj
}

function Set-K8sNodeMetadata {
    param (
        [string] $Name,
        [string] $NodeType = '',
        [string] $Username = '',
        [string] $VmName = '',
        [string] $Proxy = ''
    )
    if ([string]::IsNullOrWhiteSpace($Name)) { return }
    $k8sName = $Name.ToLower()

    $labelArgs = @('label', 'node', $k8sName, "$($script:K2sLabelManaged)=true", '--overwrite')
    if (-not [string]::IsNullOrWhiteSpace($NodeType)) {
        $labelArgs += "$($script:K2sLabelNodeType)=$NodeType"
    }
    [void](Invoke-K2sClusterConfigKubectl -Params $labelArgs)

    $annotateArgs = @('annotate', 'node', $k8sName, '--overwrite')
    $hasAnnotations = $false
    if (-not [string]::IsNullOrWhiteSpace($Username)) {
        $annotateArgs += "$($script:K2sAnnotationSshUser)=$Username"
        $hasAnnotations = $true
    }
    if (-not [string]::IsNullOrWhiteSpace($VmName)) {
        $annotateArgs += "$($script:K2sAnnotationVmName)=$VmName"
        $hasAnnotations = $true
    }
    if (-not [string]::IsNullOrWhiteSpace($Proxy)) {
        $annotateArgs += "$($script:K2sAnnotationProxy)=$Proxy"
        $hasAnnotations = $true
    }
    if ($hasAnnotations) {
        [void](Invoke-K2sClusterConfigKubectl -Params $annotateArgs)
    }
}

function Sync-NodeConfigCache {
    param (
        [array] $Nodes
    )
    if ($null -eq $Nodes -or $Nodes.Count -eq 0) { return }
    try {
        $clusterFilePath = Get-ClusterDescriptorFilePath
        $byName = @{}
        $existing = Get-JsonContent -FilePath $clusterFilePath
        if ($existing -and $existing.nodes) {
            foreach ($entry in @($existing.nodes)) {
                if ($entry.Name) {
                    $byName[([string]$entry.Name).ToLower()] = $entry
                }
            }
        }
        foreach ($node in @($Nodes)) {
            if ($node.Name) {
                $byName[([string]$node.Name).ToLower()] = $node
            }
        }
        $payload = @{ nodes = @($byName.Values) }
        Save-JsonContent -JsonObject $payload -FilePath $clusterFilePath
    }
    catch {
        Write-Log "[ClusterConfig] Failed to refresh cluster.json cache: $($_.Exception.Message)"
    }
}

function Get-AllNodeConfigs {
    $raw = Invoke-K2sClusterConfigKubectl -Params @('get', 'nodes', '-l', "$($script:K2sLabelManaged)=true", '-o', 'json')
    if (-not [string]::IsNullOrWhiteSpace($raw)) {
        try {
            $parsed = $raw | ConvertFrom-Json
            $mapped = @()
            if ($parsed -and $parsed.items) {
                foreach ($item in @($parsed.items)) {
                    $mapped += ConvertFrom-K8sNodeToNodeConfig -K8sNode $item
                }
            }
            if ($mapped.Count -gt 0) {
                Sync-NodeConfigCache -Nodes $mapped
                return $mapped
            }
        }
        catch {
            Write-Log "[ClusterConfig] Failed to parse Kubernetes nodes JSON; falling back to cluster.json cache: $($_.Exception.Message)"
        }
    }

    $clusterFilePath = Get-ClusterDescriptorFilePath
    $json = Get-JsonContent -FilePath $clusterFilePath
    if (-Not $json -or -Not $json.nodes) { return @() }
    return @($json.nodes)
}

function Sync-LegacyClusterConfigToApi {
    $clusterFilePath = Get-ClusterDescriptorFilePath
    $json = Get-JsonContent -FilePath $clusterFilePath
    if (-Not $json -or -Not $json.nodes) { return }

    foreach ($entry in @($json.nodes)) {
        if (-not $entry.Name) { continue }
        $k8sName = ([string]$entry.Name).ToLower()
        $existingRaw = Invoke-K2sClusterConfigKubectl -Params @('get', 'node', $k8sName, '-o', 'json')
        if ([string]::IsNullOrWhiteSpace($existingRaw)) {
            Write-Log "[ClusterConfig] Migration: node '$k8sName' from cluster.json not found in Kubernetes API; skipping."
            continue
        }
        try {
            $existingObj = $existingRaw | ConvertFrom-Json
            if ($existingObj.metadata -and $existingObj.metadata.labels -and $existingObj.metadata.labels.$($script:K2sLabelManaged) -eq 'true') {
                continue
            }
        }
        catch {
            # Proceed with applying metadata if JSON parsing fails.
        }
        $vmName = if ($entry.PSObject.Properties['VmName']) { [string]$entry.VmName } else { '' }
        Set-K8sNodeMetadata -Name $k8sName -NodeType ([string]$entry.NodeType) -Username ([string]$entry.Username) -VmName $vmName -Proxy ([string]$entry.Proxy)
        Write-Log "[ClusterConfig] Migrated legacy cluster.json metadata for node '$k8sName' to Kubernetes Node labels/annotations."
    }
}

function Publish-K2sClusterInfoConfigMap {
    param (
        [string] $HostIp = '',
        [string] $KubeSwitchIP = '',
        [string] $ApiServerEndpoint = '',
        [string] $ControlPlaneCIDR = '',
        [string] $ClusterPodCIDR = '',
        [string] $ServicesCIDR = '',
        [string] $FlannelBackend = 'host-gw',
        [string] $MirrorRegistriesJson = '[]'
    )
    $dataArgs = @()
    if (-not [string]::IsNullOrWhiteSpace($HostIp)) { $dataArgs += "--from-literal=hostIP=$HostIp" }
    if (-not [string]::IsNullOrWhiteSpace($KubeSwitchIP)) { $dataArgs += "--from-literal=kubeSwitchIP=$KubeSwitchIP" }
    if (-not [string]::IsNullOrWhiteSpace($ApiServerEndpoint)) { $dataArgs += "--from-literal=apiServerEndpoint=$ApiServerEndpoint" }
    if (-not [string]::IsNullOrWhiteSpace($ControlPlaneCIDR)) { $dataArgs += "--from-literal=controlPlaneCIDR=$ControlPlaneCIDR" }
    if (-not [string]::IsNullOrWhiteSpace($ClusterPodCIDR)) { $dataArgs += "--from-literal=clusterPodCIDR=$ClusterPodCIDR" }
    if (-not [string]::IsNullOrWhiteSpace($ServicesCIDR)) { $dataArgs += "--from-literal=servicesCIDR=$ServicesCIDR" }
    if (-not [string]::IsNullOrWhiteSpace($FlannelBackend)) { $dataArgs += "--from-literal=flannelBackend=$FlannelBackend" }
    if (-not [string]::IsNullOrWhiteSpace($MirrorRegistriesJson)) { $dataArgs += "--from-literal=mirrorRegistries=$MirrorRegistriesJson" }
    if ($dataArgs.Count -eq 0) { return }

    $yaml = Invoke-K2sClusterConfigKubectl -Params (@('create', 'configmap', 'k2s-cluster-info', '-n', 'kube-public') + $dataArgs + @('--dry-run=client', '-o', 'yaml'))
    if ([string]::IsNullOrWhiteSpace($yaml)) { return }

    $kubeToolsPath = Get-KubeToolsPath
    $kubectlExe = Join-Path $kubeToolsPath 'kubectl.exe'
    $yaml | & $kubectlExe apply -f - 2>$null | Out-Null

    $rbacYaml = @"
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: k2s:bootstrap-cluster-info
  namespace: kube-public
rules:
- apiGroups: [""]
  resources: ["configmaps"]
  resourceNames: ["k2s-cluster-info"]
  verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: k2s:bootstrap-cluster-info
  namespace: kube-public
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: k2s:bootstrap-cluster-info
subjects:
- kind: User
  name: system:anonymous
  apiGroup: rbac.authorization.k8s.io
- kind: Group
  name: system:unauthenticated
  apiGroup: rbac.authorization.k8s.io
- kind: Group
  name: system:bootstrappers:kubeadm:default-node-token
  apiGroup: rbac.authorization.k8s.io
"@
    $rbacYaml | & $kubectlExe apply -f - 2>$null | Out-Null
    Write-Log "[ClusterConfig] Published kube-public/k2s-cluster-info ConfigMap for self-joining nodes."
}


<#
$nodeParams = @{
    Name = 'minatoav"
    IpAddress = '172.19.1.104'
    UserName = 'remote'
    NodeType = 'HOST'
    Role = 'worker'
    OS = 'linux'
}
Add-NodeConfig @nodeParams

Supported NodeTypes:
- HOST          -> Baremetal machine
- VM-EXISTING   -> Existing VM from the consumer of k2s
#>
function Add-NodeConfig {
    Param (
        [string] $Name,
        [string] $IpAddress,
        [string] $Username,
        [string] $NodeType,
        [string] $Role,
        [string] $OS,
        [string] $Proxy,
        [string] $PodCIDR,
        [string] $VmName  # Hyper-V VM name (for VM-EXISTING nodes)
    )
    $clusterFilePath = Get-ClusterDescriptorFilePath
    $json = Get-JsonContent -FilePath $clusterFilePath

    if (-Not $json) {
        $json = @{ nodes = @() }
    } elseif (-Not $json.nodes) {
        $json.nodes = @()
    } else {
        # Ensure nodes is always an array (single object becomes array of one)
        $json.nodes = @($json.nodes)
    }

    $existingNode = $json.nodes | Where-Object { $_.Name -eq $Name }
    if ($existingNode) {
        throw "A node configuration with the name '$Name' already exists."
    }

    $newNode = @{
        Name      = $Name
        IpAddress = $IpAddress
        Username  = $Username
        NodeType  = $NodeType
        Role      = $Role
        OS        = $OS
        Proxy     = $Proxy
        PodCIDR   = $PodCIDR
    }
    
    # Add VmName for VM-EXISTING nodes (needed to find VM during cluster start)
    if ($VmName) {
        $newNode.VmName = $VmName
    }
    
    $json.nodes += $newNode
    Save-JsonContent -JsonObject $json -FilePath $clusterFilePath
    Set-K8sNodeMetadata -Name $Name -NodeType $NodeType -Username $Username -VmName $VmName -Proxy $Proxy
    Write-Log "Node '$Name' configuration added successfully."
}

function Remove-NodeConfig {
    param (
        [string]$Name
    )
    if (-not [string]::IsNullOrWhiteSpace($Name)) {
        $k8sName = $Name.ToLower()
        [void](Invoke-K2sClusterConfigKubectl -Params @('label', 'node', $k8sName, "$($script:K2sLabelManaged)-", "$($script:K2sLabelNodeType)-"))
        [void](Invoke-K2sClusterConfigKubectl -Params @('annotate', 'node', $k8sName, "$($script:K2sAnnotationSshUser)-", "$($script:K2sAnnotationVmName)-", "$($script:K2sAnnotationProxy)-"))
    }

    $clusterFilePath = Get-ClusterDescriptorFilePath
    $json = Get-JsonContent -FilePath $clusterFilePath
    if (-Not $json) { return }
    if (-Not $json.nodes) { return }
    
    # Ensure nodes is always an array
    $json.nodes = @($json.nodes)

    $nodeToRemove = $json.nodes | Where-Object { $_.Name -eq $Name }
    if (-Not $nodeToRemove) {
        Write-Log "No node configuration found with the name '$Name'."
        return
    }

    $json.nodes = @($json.nodes | Where-Object { $_.Name -ne $Name })

    Save-JsonContent -JsonObject $json -FilePath $clusterFilePath
    Write-Log "Node '$Name' configuration removed successfully."
}

function Get-NodeConfig {
    param (
        [string]$NodeName
    )
    $nodes = @(Get-AllNodeConfigs)
    $node = $nodes | Where-Object { $_.Name -ieq $NodeName } | Select-Object -First 1
    if ($null -ne $node) {
        return $node
    }

    # Fallback to cluster.json cache when the Node object was already deleted from the API
    # (e.g., manual 'kubectl delete node' before 'k2s node remove').
    $clusterFilePath = Get-ClusterDescriptorFilePath
    $json = Get-JsonContent -FilePath $clusterFilePath
    if ($json -and $json.nodes) {
        $cachedNode = @($json.nodes) | Where-Object { $_.Name -ieq $NodeName } | Select-Object -First 1
        if ($null -ne $cachedNode) {
            return $cachedNode
        }
    }

    Write-Log "[ClusterConfig] No node configuration found with the name '$NodeName'."
    return $null
}

<#
Update-NodeConfig -Name "gtry22c" -Updates @{
    Role = "master"
    IpAddress = "172.19.1.104"
    OS = "windows"
}
#>
function Update-NodeConfig {
    param (
        [string]$Name,
        [hashtable]$Updates
    )
    $targetName = if ($Updates.ContainsKey('Name') -and -not [string]::IsNullOrWhiteSpace($Updates['Name'])) { [string]$Updates['Name'] } else { $Name }
    $existingNode = Get-NodeConfig -NodeName $Name
    $nodeType = if ($Updates.ContainsKey('NodeType')) { [string]$Updates['NodeType'] } elseif ($existingNode) { [string]$existingNode.NodeType } else { '' }
    $username = if ($Updates.ContainsKey('Username')) { [string]$Updates['Username'] } elseif ($existingNode) { [string]$existingNode.Username } else { '' }
    $vmName = if ($Updates.ContainsKey('VmName')) { [string]$Updates['VmName'] } elseif ($existingNode -and $existingNode.PSObject.Properties['VmName']) { [string]$existingNode.VmName } else { '' }
    $proxy = if ($Updates.ContainsKey('Proxy')) { [string]$Updates['Proxy'] } elseif ($existingNode) { [string]$existingNode.Proxy } else { '' }
    Set-K8sNodeMetadata -Name $targetName -NodeType $nodeType -Username $username -VmName $vmName -Proxy $proxy

    $clusterFilePath = Get-ClusterDescriptorFilePath
    $json = Get-JsonContent -FilePath $clusterFilePath
    if (-Not $json) { return }
    if (-Not $json.nodes) { return }
    
    # Ensure nodes is always an array
    $json.nodes = @($json.nodes)

    $nodeToUpdate = $json.nodes | Where-Object { $_.Name -eq $Name }
    if (-Not $nodeToUpdate) {
        Write-Log "No node configuration found with the name '$Name'."
        return
    }

    foreach ($key in $Updates.Keys) {
        if ($nodeToUpdate.PSObject.Properties[$key]) {
            $nodeToUpdate.$key = $Updates[$key]
        }
        else {
            Write-Log "Property '$key' does not exist on the node. Skipping."
        }
    }

    Save-JsonContent -JsonObject $json -FilePath $clusterFilePath
    Write-Log "Node '$Name' configuration updated successfully."
}

Export-ModuleMember -Function Add-NodeConfig, Remove-NodeConfig,
Get-NodeConfig, Get-AllNodeConfigs, Update-NodeConfig,
Get-ClusterDescriptorFilePath, Set-K8sNodeMetadata,
Sync-LegacyClusterConfigToApi, Publish-K2sClusterInfoConfigMap
