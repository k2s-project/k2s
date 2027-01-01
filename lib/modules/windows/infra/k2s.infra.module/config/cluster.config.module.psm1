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
$script:K2sAnnotationStopped = 'k2s.io/stopped'

function Get-ClusterDescriptorFilePath {
    return $clusterDescriptorFile
}

function Test-ValidSshUsername {
    param ([string] $Username)
    if ([string]::IsNullOrWhiteSpace($Username)) { return $false }
    return ($Username -cmatch '^[a-zA-Z0-9._][a-zA-Z0-9._-]*$')
}

function Remove-ProxyCredentials {
    param ([string] $ProxyUrl)
    if ([string]::IsNullOrWhiteSpace($ProxyUrl)) { return '' }
    $trimmed = $ProxyUrl.Trim()
    if ($trimmed -notmatch '://') {
        if ($trimmed -match '^.*@(.+)$') {
            return $Matches[1]
        }
        return $trimmed
    }
    try {
        $uri = [System.Uri]$trimmed
        if ($uri.IsAbsoluteUri -and -not [string]::IsNullOrEmpty($uri.UserInfo)) {
            $builder = [System.UriBuilder]$uri
            $builder.UserName = ''
            $builder.Password = ''
            return $builder.Uri.AbsoluteUri.TrimEnd('/')
        }
        return $trimmed
    }
    catch {
        if ($trimmed -match '^.*@(.+)$') {
            return $Matches[1]
        }
        return $trimmed
    }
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
        # bounded so an unresponsive API server permits the cluster.json fallback instead of hanging
        $output = & $kubectlExe '--request-timeout=15s' @Params 2>$null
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
    if ([string]::IsNullOrWhiteSpace($nodeType)) {
        $nodeType = 'HOST'
    }

    $rawUser = if ($annotations -and $annotations.PSObject.Properties[$script:K2sAnnotationSshUser]) { ([string]$annotations.$($script:K2sAnnotationSshUser)).Trim() } else { '' }
    $username = if (Test-ValidSshUsername -Username $rawUser) { $rawUser } else { '' }
    if (-not [string]::IsNullOrWhiteSpace($rawUser) -and [string]::IsNullOrWhiteSpace($username)) {
        Write-Log "[ClusterConfig] Ignoring invalid k2s.io/ssh-user annotation on node '$name'."
    }
    $rawProxy = if ($annotations -and $annotations.PSObject.Properties[$script:K2sAnnotationProxy]) { [string]$annotations.$($script:K2sAnnotationProxy) } else { '' }
    $proxy = Remove-ProxyCredentials -ProxyUrl $rawProxy

    # VmName is intentionally not taken from the node-writable k2s.io/vm-name annotation: a node could
    # claim another Hyper-V VM (e.g. KubeMaster) and redirect host-side VM operations. The VM binding
    # is only ever recorded by the host in cluster.json (Add-NodeConfig) and merged in from there.
    return [PSCustomObject]@{
        Name      = $name
        Uid       = if ($K8sNode.metadata -and $K8sNode.metadata.uid) { [string]$K8sNode.metadata.uid } else { '' }
        IpAddress = $ipAddress
        Username  = $username
        NodeType  = $nodeType
        Role      = $role
        OS        = $os
        Proxy     = $proxy
        PodCIDR   = $podCIDR
    }
}

function Get-NodeConfigUid {
    param ($Node)
    if ($null -ne $Node -and $Node.PSObject.Properties['Uid']) { return [string]$Node.Uid }
    return ''
}

function Test-IsSameNodeConfig {
    param ($Cached, $Current)
    $cachedUid = Get-NodeConfigUid -Node $Cached
    $currentUid = Get-NodeConfigUid -Node $Current
    return ([string]::IsNullOrWhiteSpace($cachedUid) -or [string]::IsNullOrWhiteSpace($currentUid) -or $cachedUid -eq $currentUid)
}

function Copy-HostRecordedVmName {
    param ($Cached, $Current)
    if ($null -eq $Cached -or -not $Cached.PSObject.Properties['VmName'] -or [string]::IsNullOrWhiteSpace([string]$Cached.VmName)) { return }
    if (-not (Test-IsSameNodeConfig -Cached $Cached -Current $Current)) { return }
    $Current | Add-Member -NotePropertyName 'VmName' -NotePropertyValue ([string]$Cached.VmName) -Force
}

function Get-RemovedNodeUids {
    param ($ClusterJson)
    if ($null -ne $ClusterJson -and $ClusterJson.PSObject.Properties['removedUids'] -and $ClusterJson.removedUids) {
        return @($ClusterJson.removedUids | ForEach-Object { [string]$_ } | Where-Object { -not [string]::IsNullOrWhiteSpace($_) })
    }
    return @()
}

function Test-IsLiveUnmanagedReplacement {
    <#
    Returns $true when a live Node with the cached entry's name exists, is not labeled k2s.io/managed,
    and is not the legacy worker the entry describes (entry already bound to a UID, or the live node is a
    control-plane or Windows node). Returns $false when the node is absent or the API is unreachable.
    #>
    param ($CachedNode)
    $liveRaw = Invoke-K2sClusterConfigKubectl -Params @('get', 'node', ([string]$CachedNode.Name).ToLower(), '-o', 'json')
    if ([string]::IsNullOrWhiteSpace($liveRaw)) { return $false }
    try {
        $liveObj = $liveRaw | ConvertFrom-Json
        $liveLabels = if ($liveObj.metadata) { $liveObj.metadata.labels } else { $null }
        if ($liveLabels -and $liveLabels.$($script:K2sLabelManaged) -eq 'true') { return $false }
        $isControlPlane = ($liveLabels -and $null -ne $liveLabels.PSObject.Properties['node-role.kubernetes.io/control-plane'])
        $isWindows = ($liveLabels -and ([string]$liveLabels.'kubernetes.io/os') -ieq 'windows')
        $hasRecordedUid = -not [string]::IsNullOrWhiteSpace((Get-NodeConfigUid -Node $CachedNode))
        return ($isControlPlane -or $isWindows -or $hasRecordedUid)
    }
    catch {
        return $true
    }
}

function Set-K8sNodeMetadata {
    param (
        [string] $Name,
        [string] $NodeType = '',
        [string] $Username = '',
        [string] $VmName = '',
        [string] $Proxy = ''
    )
    if ([string]::IsNullOrWhiteSpace($Name)) { return $false }
    $k8sName = $Name.ToLower()

    $labels = @{ $script:K2sLabelManaged = 'true' }
    if (-not [string]::IsNullOrWhiteSpace($NodeType)) {
        $labels[$script:K2sLabelNodeType] = $NodeType
    }

    $annotations = @{}
    if (Test-ValidSshUsername -Username $Username) {
        $annotations[$script:K2sAnnotationSshUser] = $Username
    }
    if (-not [string]::IsNullOrWhiteSpace($VmName)) {
        $annotations[$script:K2sAnnotationVmName] = $VmName
    }
    $sanitizedProxy = Remove-ProxyCredentials -ProxyUrl $Proxy
    if (-not [string]::IsNullOrWhiteSpace($sanitizedProxy)) {
        $annotations[$script:K2sAnnotationProxy] = $sanitizedProxy
    }

    $patchObj = @{ metadata = @{ labels = $labels } }
    if ($annotations.Count -gt 0) {
        $patchObj.metadata['annotations'] = $annotations
    }

    $kubeToolsPath = Get-KubeToolsPath
    $kubectlExe = Join-Path $kubeToolsPath 'kubectl.exe'
    if (-not (Test-Path -LiteralPath $kubectlExe -PathType Leaf)) {
        return $false
    }
    $tmpFile = $null
    try {
        $tmpFile = [System.IO.Path]::GetTempFileName()
        $patchJson = $patchObj | ConvertTo-Json -Depth 5 -Compress
        [System.IO.File]::WriteAllText($tmpFile, $patchJson, [System.Text.UTF8Encoding]::new($false))
        & "$kubectlExe" patch node $k8sName --type=merge --patch-file "$tmpFile" 2>$null | Out-Null
        return ($LASTEXITCODE -eq 0)
    }
    catch {
        return $false
    }
    finally {
        if ($tmpFile -and (Test-Path -LiteralPath $tmpFile)) {
            Remove-Item -LiteralPath $tmpFile -Force -ErrorAction SilentlyContinue
        }
    }
}

function Set-K8sNodeStoppedAnnotation {
    param (
        [Parameter(Mandatory = $true)]
        [string] $Name,
        [switch] $Stopped
    )
    if ([string]::IsNullOrWhiteSpace($Name)) { return $false }
    $k8sName = $Name.ToLower()
    $result = if ($Stopped) {
        Invoke-K2sClusterConfigKubectl -Params @('annotate', 'node', $k8sName, "$($script:K2sAnnotationStopped)=true", '--overwrite')
    } else {
        Invoke-K2sClusterConfigKubectl -Params @('annotate', 'node', $k8sName, "$($script:K2sAnnotationStopped)-")
    }
    if ($null -eq $result) {
        $state = if ($Stopped) { 'set' } else { 'clear' }
        Write-Log "[ClusterConfig] [WARN] Could not $state the '$($script:K2sAnnotationStopped)' annotation on node '$k8sName'; the node reconciler may restore or remove its host routes until the annotation is persisted." -Console
        return $false
    }
    return $true
}

function Get-NodeOwnershipState {
    param (
        [Parameter(Mandatory = $true)]
        [string] $NodeName
    )
    $k8sName = $NodeName.ToLower()
    $clusterFilePath = Get-ClusterDescriptorFilePath
    $cachedEntry = $null
    $json = Get-JsonContent -FilePath $clusterFilePath
    if ($json -and $json.nodes) {
        $cachedEntry = @($json.nodes | Where-Object { $_.Name -ieq $k8sName }) | Select-Object -First 1
    }

    $existingRaw = Invoke-K2sClusterConfigKubectl -Params @('get', 'node', $k8sName, '-o', 'json')
    if ([string]::IsNullOrWhiteSpace($existingRaw)) {
        if ($null -ne $cachedEntry) { return 'LegacyAbsent' }
        return 'NotFound'
    }

    try {
        $existingObj = $existingRaw | ConvertFrom-Json
        $labels = if ($existingObj.metadata) { $existingObj.metadata.labels } else { $null }
        if ($labels -and $labels.$($script:K2sLabelManaged) -eq 'true') {
            return 'Managed'
        }
        $isControlPlane = ($labels -and $null -ne $labels.PSObject.Properties['node-role.kubernetes.io/control-plane'])
        $isWindows = ($labels -and ([string]$labels.'kubernetes.io/os') -ieq 'windows')
        if ($isControlPlane -or $isWindows) {
            return 'Unmanaged'
        }
    }
    catch {
        return 'Unmanaged'
    }

    $hasRecordedUid = ($null -ne $cachedEntry -and $cachedEntry.PSObject.Properties['Uid'] -and -not [string]::IsNullOrWhiteSpace([string]$cachedEntry.Uid))
    if ($null -ne $cachedEntry -and -not $hasRecordedUid) { return 'Legacy' }
    return 'Unmanaged'
}

function Get-NodeConfigProperty {
    param ($Node, [string] $Property)
    if ($null -ne $Node -and $Node.PSObject.Properties[$Property]) {
        return [string]$Node.$Property
    }
    return ''
}

function Test-NodeConfigEqual {
    param ($A, $B)
    if ($null -eq $A -or $null -eq $B) { return $false }
    foreach ($prop in @('Name', 'Uid', 'IpAddress', 'Username', 'NodeType', 'Role', 'OS', 'Proxy', 'PodCIDR', 'VmName')) {
        if ((Get-NodeConfigProperty -Node $A -Property $prop) -cne (Get-NodeConfigProperty -Node $B -Property $prop)) {
            return $false
        }
    }
    return $true
}

function Copy-UnknownNodeProperties {
    param ($Cached, $Entry)
    if ($null -eq $Cached -or $null -eq $Entry) { return }
    $known = @('Name', 'Uid', 'IpAddress', 'Username', 'NodeType', 'Role', 'OS', 'Proxy', 'PodCIDR', 'VmName')
    foreach ($prop in @($Cached.PSObject.Properties)) {
        if ($known -contains $prop.Name -or $Entry.PSObject.Properties[$prop.Name]) { continue }
        $Entry | Add-Member -NotePropertyName $prop.Name -NotePropertyValue $prop.Value
    }
}

function New-ClusterDescriptorPayload {
    param ($Existing, [array] $Nodes, [array] $RemovedUids)
    $payload = [ordered]@{}
    if ($null -ne $Existing) {
        foreach ($prop in @($Existing.PSObject.Properties)) {
            if ($prop.Name -in @('nodes', 'removedUids')) { continue }
            $payload[$prop.Name] = $prop.Value
        }
    }
    $payload['nodes'] = @($Nodes)
    if ($RemovedUids.Count -gt 0) { $payload['removedUids'] = @($RemovedUids) }
    return $payload
}

function Sync-NodeConfigCache {
    param (
        [array] $Nodes
    )
    if ($null -eq $Nodes -or $Nodes.Count -eq 0) { return }
    try {
        $clusterFilePath = Get-ClusterDescriptorFilePath
        Invoke-WithFileLock -FilePath $clusterFilePath -ScriptBlock {
            $byName = @{}
            $existing = Get-JsonContent -FilePath $clusterFilePath
            if ($existing -and $existing.nodes) {
                foreach ($entry in @($existing.nodes)) {
                    if ($entry.Name) {
                        $byName[([string]$entry.Name).ToLower()] = $entry
                    }
                }
            }
            $removedUids = @(Get-RemovedNodeUids -ClusterJson $existing)
            $changed = $false
            foreach ($node in @($Nodes)) {
                if (-not $node.Name) { continue }
                $uid = Get-NodeConfigUid -Node $node
                if (-not [string]::IsNullOrWhiteSpace($uid) -and $removedUids -contains $uid) { continue }
                $key = ([string]$node.Name).ToLower()
                $entry = $node | Select-Object -Property * -ExcludeProperty VmName
                $cached = $byName[$key]
                Copy-HostRecordedVmName -Cached $cached -Current $entry
                Copy-UnknownNodeProperties -Cached $cached -Entry $entry
                if (-not (Test-NodeConfigEqual -A $cached -B $entry)) {
                    $changed = $true
                }
                $byName[$key] = $entry
            }
            if (-not $changed) { return }
            $payload = New-ClusterDescriptorPayload -Existing $existing -Nodes @($byName.Values) -RemovedUids $removedUids
            Save-JsonContent -JsonObject $payload -FilePath $clusterFilePath
        }
    }
    catch {
        Write-Log "[ClusterConfig] Failed to refresh cluster.json cache: $($_.Exception.Message)"
    }
}

function Get-AllNodeConfigs {
    param (
        [switch] $SkipCacheSync
    )
    $raw = Invoke-K2sClusterConfigKubectl -Params @('get', 'nodes', '-l', "$($script:K2sLabelManaged)=true", '-o', 'json')
    if (-not [string]::IsNullOrWhiteSpace($raw)) {
        try {
            $parsed = $raw | ConvertFrom-Json
            $byName = @{}
            $apiMapped = @()
            if ($parsed -and $parsed.items) {
                foreach ($item in @($parsed.items)) {
                    $nodeObj = ConvertFrom-K8sNodeToNodeConfig -K8sNode $item
                    $byName[$nodeObj.Name.ToLower()] = $nodeObj
                    $apiMapped += $nodeObj
                }
            }
            if (-not $SkipCacheSync -and $apiMapped.Count -gt 0) {
                Sync-NodeConfigCache -Nodes $apiMapped
            }

            $clusterFilePath = Get-ClusterDescriptorFilePath
            $cachedJson = Get-JsonContent -FilePath $clusterFilePath
            if ($cachedJson -and $cachedJson.nodes) {
                foreach ($entry in @($cachedJson.nodes)) {
                    if (-not $entry.Name) { continue }
                    $entryKey = ([string]$entry.Name).ToLower()
                    if ($byName.ContainsKey($entryKey)) {
                        Copy-HostRecordedVmName -Cached $entry -Current $byName[$entryKey]
                    }
                }
                foreach ($legacy in @($cachedJson.nodes)) {
                    if (-not $legacy.Name) { continue }
                    $key = ([string]$legacy.Name).ToLower()
                    if ($byName.ContainsKey($key)) { continue }
                    if ($legacy.PSObject.Properties['Uid'] -and -not [string]::IsNullOrWhiteSpace([string]$legacy.Uid)) { continue }
                    $liveRaw = Invoke-K2sClusterConfigKubectl -Params @('get', 'node', $key, '-o', 'json')
                    if ([string]::IsNullOrWhiteSpace($liveRaw)) { continue }
                    try {
                        $liveObj = $liveRaw | ConvertFrom-Json
                        $liveLabels = if ($liveObj.metadata) { $liveObj.metadata.labels } else { $null }
                        if ($liveLabels -and ($null -ne $liveLabels.PSObject.Properties['node-role.kubernetes.io/control-plane'] -or ([string]$liveLabels.'kubernetes.io/os') -ieq 'windows')) {
                            continue
                        }
                        $byName[$key] = $legacy
                    }
                    catch {
                    }
                }
            }
            return @($byName.Values)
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
        $recordedUid = if ($entry.PSObject.Properties['Uid']) { [string]$entry.Uid } else { '' }
        $existingRaw = Invoke-K2sClusterConfigKubectl -Params @('get', 'node', $k8sName, '-o', 'json')
        if ([string]::IsNullOrWhiteSpace($existingRaw)) {
            Write-Log "[ClusterConfig] Migration: node '$k8sName' from cluster.json not found in Kubernetes API; skipping."
            continue
        }
        $vmName = if ($entry.PSObject.Properties['VmName']) { [string]$entry.VmName } else { '' }
        $alreadyMigrated = $false
        $ineligible = $false
        try {
            $existingObj = $existingRaw | ConvertFrom-Json
            $liveLabels = if ($existingObj.metadata) { $existingObj.metadata.labels } else { $null }
            $liveUid = if ($existingObj.metadata -and $existingObj.metadata.uid) { [string]$existingObj.metadata.uid } else { '' }
            $isControlPlane = ($liveLabels -and $null -ne $liveLabels.PSObject.Properties['node-role.kubernetes.io/control-plane'])
            $isWindows = ($liveLabels -and ([string]$liveLabels.'kubernetes.io/os') -ieq 'windows')
            $uidMismatch = (-not [string]::IsNullOrWhiteSpace($recordedUid) -and $recordedUid -ne $liveUid)
            if ($isControlPlane -or $isWindows -or $uidMismatch) {
                $ineligible = $true
            }
            $hasManaged = ($liveLabels -and $liveLabels.$($script:K2sLabelManaged) -eq 'true')
            $hasUser = ([string]::IsNullOrWhiteSpace([string]$entry.Username) -or ($existingObj.metadata.annotations -and $existingObj.metadata.annotations.$($script:K2sAnnotationSshUser)))
            $hasVm = ([string]::IsNullOrWhiteSpace($vmName) -or ($existingObj.metadata.annotations -and $existingObj.metadata.annotations.$($script:K2sAnnotationVmName)))
            $alreadyMigrated = ($hasManaged -and $hasUser -and $hasVm)
        }
        catch {
            $ineligible = $true
        }
        if ($ineligible -or $alreadyMigrated) { continue }
        if (Set-K8sNodeMetadata -Name $k8sName -NodeType ([string]$entry.NodeType) -Username ([string]$entry.Username) -VmName $vmName -Proxy ([string]$entry.Proxy)) {
            Write-Log "[ClusterConfig] Migrated legacy cluster.json metadata for node '$k8sName' to Kubernetes Node labels/annotations."
        }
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
    $data = @{}
    if (-not [string]::IsNullOrWhiteSpace($HostIp)) { $data['hostIP'] = $HostIp }
    if (-not [string]::IsNullOrWhiteSpace($KubeSwitchIP)) { $data['kubeSwitchIP'] = $KubeSwitchIP }
    if (-not [string]::IsNullOrWhiteSpace($ApiServerEndpoint)) { $data['apiServerEndpoint'] = $ApiServerEndpoint }
    if (-not [string]::IsNullOrWhiteSpace($ControlPlaneCIDR)) { $data['controlPlaneCIDR'] = $ControlPlaneCIDR }
    if (-not [string]::IsNullOrWhiteSpace($ClusterPodCIDR)) { $data['clusterPodCIDR'] = $ClusterPodCIDR }
    if (-not [string]::IsNullOrWhiteSpace($ServicesCIDR)) { $data['servicesCIDR'] = $ServicesCIDR }
    if (-not [string]::IsNullOrWhiteSpace($FlannelBackend)) { $data['flannelBackend'] = $FlannelBackend }
    if (-not [string]::IsNullOrWhiteSpace($MirrorRegistriesJson)) { $data['mirrorRegistries'] = $MirrorRegistriesJson }
    if ($data.Count -eq 0) { return }

    $kubeToolsPath = Get-KubeToolsPath
    $kubectlExe = Join-Path $kubeToolsPath 'kubectl.exe'
    if (-not (Test-Path -LiteralPath $kubectlExe -PathType Leaf)) { return }

    $cmObj = @{
        apiVersion = 'v1'
        kind       = 'ConfigMap'
        metadata   = @{
            name      = 'k2s-cluster-info'
            namespace = 'kube-public'
        }
        data       = $data
    }
    ($cmObj | ConvertTo-Json -Depth 5 -Compress) | & $kubectlExe apply -f - 2>$null | Out-Null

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
    Invoke-WithFileLock -FilePath $clusterFilePath -ScriptBlock {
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

        # Add VmName for VM-EXISTING nodes (needed to find VM during cluster start).
        # This host-recorded binding is the only trusted source of a node's VM name.
        if ($VmName) {
            $newNode.VmName = $VmName
        }

        $json.nodes += $newNode
        Save-JsonContent -JsonObject $json -FilePath $clusterFilePath
    }
    Write-Log "Node '$Name' configuration added successfully."
}

function Remove-NodeConfig {
    param (
        [string]$Name
    )
    $liveUid = ''
    if (-not [string]::IsNullOrWhiteSpace($Name)) {
        $k8sName = $Name.ToLower()
        $liveUidRaw = Invoke-K2sClusterConfigKubectl -Params @('get', 'node', $k8sName, '-o', 'jsonpath={.metadata.uid}')
        if (-not [string]::IsNullOrWhiteSpace($liveUidRaw)) { $liveUid = $liveUidRaw.Trim() }
        [void](Invoke-K2sClusterConfigKubectl -Params @('label', 'node', $k8sName, "$($script:K2sLabelManaged)-", "$($script:K2sLabelNodeType)-"))
        [void](Invoke-K2sClusterConfigKubectl -Params @('annotate', 'node', $k8sName, "$($script:K2sAnnotationSshUser)-", "$($script:K2sAnnotationVmName)-", "$($script:K2sAnnotationProxy)-"))
    }

    $clusterFilePath = Get-ClusterDescriptorFilePath
    $removed = Invoke-WithFileLock -FilePath $clusterFilePath -ScriptBlock {
        $json = Get-JsonContent -FilePath $clusterFilePath
        if (-Not $json -and [string]::IsNullOrWhiteSpace($liveUid)) { return $false }

        $nodes = if ($json.nodes) { @($json.nodes) } else { @() }
        $nodeToRemove = $nodes | Where-Object { $_.Name -eq $Name } | Select-Object -First 1

        # Tombstone the removed node's UIDs so a concurrent cache refresh (CLI or nodereconciler)
        # that listed the node before its labels were stripped cannot reinsert it.
        $removedUids = [System.Collections.Generic.List[string]]::new()
        foreach ($uid in @(Get-RemovedNodeUids -ClusterJson $json)) { $removedUids.Add($uid) }
        foreach ($uid in @($liveUid, (Get-NodeConfigUid -Node $nodeToRemove))) {
            if (-not [string]::IsNullOrWhiteSpace($uid) -and -not $removedUids.Contains($uid)) { $removedUids.Add($uid) }
        }
        while ($removedUids.Count -gt 50) { $removedUids.RemoveAt(0) }

        $payload = New-ClusterDescriptorPayload -Existing $json -Nodes @($nodes | Where-Object { $_.Name -ne $Name }) -RemovedUids @($removedUids)
        Save-JsonContent -JsonObject $payload -FilePath $clusterFilePath
        return ($null -ne $nodeToRemove)
    }

    if (-Not $removed) {
        Write-Log "No node configuration found with the name '$Name'."
        return
    }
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
            if (Test-IsLiveUnmanagedReplacement -CachedNode $cachedNode) {
                Write-Log "[ClusterConfig] Ignoring cached configuration for '$NodeName': the name now belongs to a live node not managed by K2s."
                return $null
            }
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
    if ($null -ne $existingNode) {
        $nodeType = if ($Updates.ContainsKey('NodeType')) { [string]$Updates['NodeType'] } else { [string]$existingNode.NodeType }
        $username = if ($Updates.ContainsKey('Username')) { [string]$Updates['Username'] } else { [string]$existingNode.Username }
        $vmName = if ($Updates.ContainsKey('VmName')) { [string]$Updates['VmName'] } elseif ($existingNode.PSObject.Properties['VmName']) { [string]$existingNode.VmName } else { '' }
        $proxy = if ($Updates.ContainsKey('Proxy')) { [string]$Updates['Proxy'] } else { [string]$existingNode.Proxy }
        [void](Set-K8sNodeMetadata -Name $targetName -NodeType $nodeType -Username $username -VmName $vmName -Proxy $proxy)
    }

    $isRename = ($targetName -ine $Name)
    $replacementUid = ''
    if ($isRename) {
        $replacementUid = ([string](Invoke-K2sClusterConfigKubectl -Params @('get', 'node', $targetName.ToLower(), '-o', 'jsonpath={.metadata.uid}'))).Trim()
        [void](Invoke-K2sClusterConfigKubectl -Params @('label', 'node', $Name.ToLower(), "$($script:K2sLabelManaged)-"))
    }

    $clusterFilePath = Get-ClusterDescriptorFilePath
    $updated = Invoke-WithFileLock -FilePath $clusterFilePath -ScriptBlock {
        $json = Get-JsonContent -FilePath $clusterFilePath
        if (-Not $json) { return $false }
        if (-Not $json.nodes) { return $false }

        $json.nodes = @($json.nodes)

        $nodeToUpdate = @($json.nodes | Where-Object { $_.Name -ieq $Name }) | Select-Object -First 1
        if (-Not $nodeToUpdate) {
            Write-Log "No node configuration found with the name '$Name'."
            return $false
        }

        if ($isRename) {
            $existingTarget = @($json.nodes | Where-Object { $_.Name -ieq $targetName }) | Select-Object -First 1
            if ([string]::IsNullOrWhiteSpace($replacementUid) -and $null -ne $existingTarget) {
                $replacementUid = Get-NodeConfigUid -Node $existingTarget
            }
            $json.nodes = @($json.nodes | Where-Object { $_.Name -ine $targetName -or [object]::ReferenceEquals($_, $nodeToUpdate) })
            if (-not [string]::IsNullOrWhiteSpace($replacementUid)) {
                $nodeToUpdate | Add-Member -NotePropertyName 'Uid' -NotePropertyValue $replacementUid -Force
            }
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
        return $true
    }
    if ($updated) {
        Write-Log "Node '$Name' configuration updated successfully."
    }
}

function Remove-CachedNodeConfigEntry {
    param (
        [Parameter(Mandatory = $true)]
        [string] $Name,
        # Captured live UID of the retired Node; tombstoned so a racing cache refresh cannot reinsert it
        [string] $Uid = ''
    )
    if ([string]::IsNullOrWhiteSpace($Name)) { return }
    $clusterFilePath = Get-ClusterDescriptorFilePath
    Invoke-WithFileLock -FilePath $clusterFilePath -ScriptBlock {
        $json = Get-JsonContent -FilePath $clusterFilePath
        if (-Not $json -and [string]::IsNullOrWhiteSpace($Uid)) { return }
        $nodes = if ($json -and $json.nodes) { @($json.nodes) } else { @() }
        $remaining = @($nodes | Where-Object { $_.Name -ine $Name })

        $removedUids = [System.Collections.Generic.List[string]]::new()
        foreach ($existingUid in @(Get-RemovedNodeUids -ClusterJson $json)) { $removedUids.Add($existingUid) }
        $entry = $nodes | Where-Object { $_.Name -ieq $Name } | Select-Object -First 1
        foreach ($retiredUid in @($Uid, (Get-NodeConfigUid -Node $entry))) {
            if (-not [string]::IsNullOrWhiteSpace($retiredUid) -and -not $removedUids.Contains($retiredUid)) { $removedUids.Add($retiredUid) }
        }
        if ($remaining.Count -eq $nodes.Count -and $removedUids.Count -eq @(Get-RemovedNodeUids -ClusterJson $json).Count) { return }
        while ($removedUids.Count -gt 50) { $removedUids.RemoveAt(0) }
        $payload = New-ClusterDescriptorPayload -Existing $json -Nodes $remaining -RemovedUids @($removedUids)
        Save-JsonContent -JsonObject $payload -FilePath $clusterFilePath
    }
}

Export-ModuleMember -Function Add-NodeConfig, Remove-NodeConfig,
Get-NodeConfig, Get-AllNodeConfigs, Update-NodeConfig,
Remove-CachedNodeConfigEntry,
Get-ClusterDescriptorFilePath, Set-K8sNodeMetadata,
Set-K8sNodeStoppedAnnotation, Get-NodeOwnershipState,
Sync-LegacyClusterConfigToApi, Publish-K2sClusterInfoConfigMap
