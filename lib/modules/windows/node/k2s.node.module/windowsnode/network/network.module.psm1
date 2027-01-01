# SPDX-FileCopyrightText: © 2024 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

$configModule = "$PSScriptRoot\..\..\..\..\infra\k2s.infra.module\config\config.module.psm1"
$fileModule = "$PSScriptRoot\..\..\..\..\infra\k2s.infra.module\config\file.module.psm1"
$pathModule = "$PSScriptRoot\..\..\..\..\infra\k2s.infra.module\path\path.module.psm1"
$logModule = "$PSScriptRoot\..\..\..\..\infra\k2s.infra.module\log\log.module.psm1"
$hostNetworkModule = "$PSScriptRoot\..\..\..\..\infra\k2s.infra.module\network\windows-host-network.module.psm1"
$hnsModule = "$PSScriptRoot\hns.module.psm1"
Import-Module $logModule, $pathModule, $configModule, $hnsModule, $fileModule, $hostNetworkModule

$hnsService = 'hns'
$l2BridgeSwitchName = 'cbr0'
$setupConfigRoot = Get-RootConfigk2s
$clusterCIDRNextHop = $setupConfigRoot.psobject.properties['cbr0'].value
$clusterCIDRGateway = $setupConfigRoot.psobject.properties['cbr0Gateway'].value
$clusterCIDRHost = $setupConfigRoot.psobject.properties['podNetworkWorkerCIDR'].value
$clusterCIDRNatExceptions = $setupConfigRoot.psobject.properties['clusterCIDRNatExceptions'].value

$global:HNSRestarted = $false
$hostLocalIpamStateDir = 'C:\var\lib\cni\networks'

function Set-IndexForDefaultSwitch {
    # Change index for default switch (on some computers the index is lower as for the main interface Ethernet)
    $ipindexDefault = Get-NetIPInterface | Where-Object InterfaceAlias -Like '*Default*' | Where-Object AddressFamily -Eq IPv4 | Select-Object -expand 'ifIndex'
    if ( $ipindexDefault ) {
        Write-Log "Index for interface Default : ($ipindexDefault) -> metric 103"
        Set-NetIPInterface -InterfaceIndex $ipindexDefault -InterfaceMetric 103
    }
}

function Get-L2BridgeSwitchName {
    return $l2BridgeSwitchName
}

function Get-ConfiguredClusterCIDRHost {
    param (
        [string] $PodSubnetworkNumber = $(throw 'Argument missing: PodSubnetworkNumber')
    )
    # $podNetworkCIDR = $clusterCIDRHost.Replace('__SUBNETWORK_NUMBER__', $PodSubnetworkNumber)
    # return $podNetworkCIDR
    return $clusterCIDRHost
}

function Get-ConfiguredClusterCIDRNextHop {
    param (
        [string] $PodSubnetworkNumber = $(throw 'Argument missing: PodSubnetworkNumber')
    )
    # $nextHop = $clusterCIDRNextHop.Replace('__SUBNETWORK_NUMBER__', $PodSubnetworkNumber)
    # return $nextHop
    return $clusterCIDRNextHop
}

function Get-ConfiguredClusterCIDRGateway {
    param (
        [string] $PodSubnetworkNumber = $(throw 'Argument missing: PodSubnetworkNumber')
    )
    # $gateway = $clusterCIDRGateway.Replace('__SUBNETWORK_NUMBER__', $PodSubnetworkNumber)
    # return $gateway
    return $clusterCIDRGateway
}

function New-ExternalSwitch {
    param (
        [Parameter()]
        [string] $adapterName,
        [string] $PodSubnetworkNumber = '1'
    )

    # if the L2 bridge is already found we don't need to create it again
    $l2BridgeSwitchName = Get-L2BridgeSwitchName
    $found = Invoke-HNSCommand -Command { 
        param($l2BridgeSwitchName)
        Get-HNSNetwork | Where-Object Name -Like $l2BridgeSwitchName 
    } -ArgumentList $l2BridgeSwitchName
    if ($found) {
        Write-Log "L2 bridge network switch name: $l2BridgeSwitchName already exists"
        return
    }

    $nic = Get-NetIPAddress -InterfaceAlias $adapterName -ErrorAction SilentlyContinue
    if ($nic) {
        $ipaddress = $nic.IPv4Address
        $dhcp = $nic.PrefixOrigin
        Write-Log "Using card: '$adapterName' with $ipaddress and $dhcp"
    }
    else {
        Write-Log 'FAILURE: no NIC found which is appropriate !'
        throw 'Fatal: no network interface found which works for K2s Setup!'
    }

    # get DNS server from NIC
    $dnsServers = @(Get-DnsClientServerAddress -InterfaceIndex $nic.InterfaceIndex -AddressFamily IPv4)
    $adr = $()
    if ( $dnsServers) {
        if ($dnsServers.ServerAddresses) {
            $adr = $dnsServers.ServerAddresses
        }
    }
    Write-Log "DNS servers found: '$adr'"
    # build string for DNS server
    $dnsserver = $($adr -join ',')

    # start of external switch
    $gatewayIpAddress = Get-ConfiguredClusterCIDRGateway -PodSubnetworkNumber $PodSubnetworkNumber
    $podNetworkCIDR = Get-ConfiguredClusterCIDRHost -PodSubnetworkNumber $PodSubnetworkNumber
    Write-Log "Create l2 bridge network with subnet: $podNetworkCIDR, switch name: $l2BridgeSwitchName, DNS server: $dnsserver, gateway: $gatewayIpAddress, NAT exceptions: $clusterCIDRNatExceptions, adapter name: $adapterName"
    
    # Check if network already exists from previous failed setup and remove it
    $existingNetwork = Invoke-HNSCommand -Command {
        param($l2BridgeSwitchName)
        Get-HnsNetwork | Where-Object -FilterScript { $_.Name -EQ "$l2BridgeSwitchName" }
    } -ArgumentList $l2BridgeSwitchName
    
    if ($existingNetwork) {
        Write-Log "Found existing l2 bridge network '$l2BridgeSwitchName', removing it before recreation..."
        try {
            Invoke-HNSCommand -Command {
                param($existingNetwork)
                Remove-HnsNetwork -InputObject $existingNetwork -ErrorAction Stop
            } -ArgumentList $existingNetwork
            Write-Log "Successfully removed existing network"
            Start-Sleep -Seconds 3  # Give HNS time to clean up
        }
        catch {
            Write-Log "[WARNING] Failed to remove existing network: $_. Continuing with creation attempt..."
        }
    }
    
    $netResult = Invoke-HNSCommand -Command {
        param(
            $l2BridgeSwitchName,
            $podNetworkCIDR,
            $dnsserver,
            $gatewayIpAddress,
            $adapterName
        )
        New-HnsNetwork -Type 'L2Bridge' -Name "$l2BridgeSwitchName" -AdapterName "$adapterName" -AddressPrefix "$podNetworkCIDR" -Gateway "$gatewayIpAddress" -DNSServer "$dnsserver" 
    } -ArgumentList @($l2BridgeSwitchName, $podNetworkCIDR, $dnsserver, $gatewayIpAddress, $adapterName)
    Write-Log $netResult

    # create endpoint
    $cbr0 = Invoke-HNSCommand -Command {
        param(
            $l2BridgeSwitchName
        ) 
        Get-HnsNetwork | Where-Object -FilterScript { $_.Name -EQ "$l2BridgeSwitchName" } 
    } -ArgumentList $l2BridgeSwitchName
    if ( $null -Eq $cbr0 ) {
        throw 'No l2 bridge found. Please do a stopk8s ans start from scratch !'
    }

    $endpointname = $l2BridgeSwitchName + '_ep'
    $podNetworkNextHop = Get-ConfiguredClusterCIDRNextHop -PodSubnetworkNumber $PodSubnetworkNumber
    $hnsEndpoint = Invoke-HNSCommand -Command {
        param(
            $cbr0,
            $endpointname,
            $podNetworkNextHop,
            $clusterCIDRNatExceptions
        )
        New-HnsEndpoint -NetworkId $cbr0.ID -Name $endpointname -IPAddress $podNetworkNextHop -Verbose -EnableOutboundNat -OutboundNatExceptions $clusterCIDRNatExceptions 
    } -ArgumentList @($cbr0, $endpointname, $podNetworkNextHop, $clusterCIDRNatExceptions)

    if ($null -Eq $hnsEndpoint) {
        throw 'Not able to create a endpoint. Please do a stopk8s and restart again. Aborting.'
    }

    Invoke-HNSCommand -Command {
        param($hnsEndpointId)
        Invoke-AttachHnsHostEndpoint -EndpointID $hnsEndpointId -CompartmentID 1 
    } -ArgumentList @($hnsEndpoint.Id)

    $iname = "vEthernet ($endpointname)"
    netsh int ipv4 set int $iname for=en | Out-Null

    # disable DNS
    $cbr0AdapterIfIndex = Get-NetIPInterface | Where-Object InterfaceAlias -Like "vEthernet ($endpointname)*" | Where-Object AddressFamily -Eq IPv4 | Select-Object -expand 'ifIndex' -First 1
    if ( $cbr0AdapterIfIndex ) {
        Write-Log "Disable DNS for interface $endpointname : ($cbr0AdapterIfIndex)"
        Set-DnsClient -InterfaceIndex $cbr0AdapterIfIndex -ResetConnectionSpecificSuffix -RegisterThisConnectionsAddress $false
    }

    # hide the endpoint interface from firewall network profile evaluation (no-op if not supported)
    $hiddenResult = Set-K2sInterfaceHidden -InterfaceAlias $iname
    if (-not $hiddenResult.Applied) {
        Write-Log "[NlmHidden] '$iname' not hidden ($($hiddenResult.Error)), the Private network profile is applied once the cluster is started"
    }
}

function Remove-ExternalSwitch () {
    Write-Log "Remove l2 bridge network switch name: $l2BridgeSwitchName"
    
    # Use Invoke-HNSCommand for retry logic on initial removal
    Invoke-HNSCommand -Command { 
        param($l2BridgeSwitchName)
        Get-HnsNetwork | Where-Object Name -EQ $l2BridgeSwitchName | Remove-HnsNetwork -ErrorAction SilentlyContinue
    } -ArgumentList $l2BridgeSwitchName

    $controlPlaneSwitchName = Get-ControlPlaneNodeDefaultSwitchName

    $hns = Invoke-HNSCommand -Command { Get-HNSNetwork }
    # there's always at least the Default Switch network available, so we check for >= 2
    if ($($hns | Measure-Object).Count -ge 2) {
        Write-Log 'Delete bridge, clear HNSNetwork (short disconnect expected)'
        Invoke-HNSCommand -Command { 
            param($hns, $controlPlaneSwitchName)
            $hns | Where-Object Name -EQ 'cbr0' | Remove-HNSNetwork -ErrorAction SilentlyContinue 
            $hns | Where-Object Name -EQ $controlPlaneSwitchName | Remove-HNSNetwork -ErrorAction SilentlyContinue
        } -ArgumentList @($hns, $controlPlaneSwitchName)
    }
    
    # Give HNS time to fully process the removal
    Start-Sleep -Seconds 2

    # check l2BridgeSwitchName still exists and if so remove it, do it with 5 tries
    Write-Log 'Check l2BridgeSwitchName still exists and if so remove it, do it with 5 tries'
    $iteration = 5
    while ($iteration -gt 0) {
        $iteration--
        $l2BridgeSwitchName = Get-L2BridgeSwitchName
        $found = Invoke-HNSCommand -Command { 
            param($l2BridgeSwitchName)
            Get-HNSNetwork | Where-Object Name -EQ $l2BridgeSwitchName 
        } -ArgumentList $l2BridgeSwitchName
        if ($found) {
            Write-Log "$iteration L2 bridge network switch name: $l2BridgeSwitchName still exists, attempting removal"
            Invoke-HNSCommand -Command { 
                param($l2BridgeSwitchName)
                Get-HNSNetwork | Where-Object Name -EQ $l2BridgeSwitchName | Remove-HNSNetwork -ErrorAction SilentlyContinue
            } -ArgumentList $l2BridgeSwitchName
            Start-Sleep -Seconds 2
        }
        else {
            Write-Log "L2 bridge network switch name: $l2BridgeSwitchName removed"
            break
        }
    }
}

function Set-InterfacePrivate {
    param (
        [Parameter()]
        [string] $InterfaceAlias
    )

    $startTime = Get-Date
    Write-Log "OK: $InterfaceAlias trying to set to private..."

    # check if the interface is already available as a connection profile
    $connectionProfile = Get-NetConnectionProfile -InterfaceAlias $InterfaceAlias -ErrorAction SilentlyContinue
    # check if the connection profile is available
    if (-not $connectionProfile) {
        Write-Log "$InterfaceAlias has no connection profile !"
        return
    }

    # check if the interface is already set to private
    if ($connectionProfile) {
        if ($connectionProfile.NetworkCategory -eq 'Private') {
            Write-Log "$InterfaceAlias is already set to private"
            return
        }
    }    

    $iteration = 60
    while ($iteration -gt 0) {
        $iteration--

        Set-NetConnectionProfile -InterfaceAlias $InterfaceAlias -NetworkCategory Private -ErrorAction SilentlyContinue

        if ($?) {
            if ($((Get-NetConnectionProfile -interfacealias $InterfaceAlias).NetworkCategory) -eq 'Private') {
                break
            }
        }

        Write-Log "$InterfaceAlias not set to private yet..."

        if ($iteration -eq 30) {
            Write-Log "Exhausted 30 attempts to set $InterfaceAlias to private. This could be due to issues in NlaSvc. Triggering its restart...."
            Restart-NlaSvc
        }

        Start-Sleep 5
    }

    if ($iteration -eq 0 -and $((Get-NetConnectionProfile -interfacealias $InterfaceAlias).NetworkCategory) -ne 'Private') {
        throw "$InterfaceAlias could not set to private in time"
    }

    $endTime = Get-Date
    $durationSeconds = Get-DurationInSeconds -StartTime $startTime -EndTime $endTime
    Write-Log "OK: $InterfaceAlias set to private after $iteration attempts, total duration: ${durationSeconds} seconds"
}

# Single place that executes 'netsh nlm'; all other functions go through it.
function Invoke-NetshNlm {
    param (
        [Parameter(Mandatory = $true)]
        [string[]] $Arguments
    )

    $output = & netsh nlm @Arguments 2>&1
    return [PSCustomObject]@{
        ExitCode = $LASTEXITCODE
        Output   = ($output | Out-String).Trim()
    }
}

<#
.SYNOPSIS
Checks if this Windows version supports 'netsh nlm set hidden'.

.DESCRIPTION
Calls 'netsh nlm set hidden' without parameters, which changes nothing and prints its usage
if the command exists. The result is cached for the lifetime of the module.
#>
function Test-NetshNlmHiddenSupported {
    if ($null -eq $script:netshNlmHiddenSupported) {
        $result = Invoke-NetshNlm -Arguments @('set', 'hidden')
        $script:netshNlmHiddenSupported = ($result.Output -match '\bunhide\b')
        Write-Log "[NlmHidden] 'netsh nlm set hidden' supported: $($script:netshNlmHiddenSupported)"
    }
    return $script:netshNlmHiddenSupported
}

# Registry location of the network adapter instances (one numbered subkey per adapter, 0000, 0001, ...).
# The NCF_HIDDEN bit (0x8) in the 'Characteristics' value of such a subkey is what 'Get-NetAdapter' reports as 'Hidden'.
# It is the fallback for Windows versions without 'netsh nlm set hidden'.

<#
.SYNOPSIS
Returns the aliases of the K2s-owned virtual interfaces that may be hidden through the registry.

.DESCRIPTION
The registry method writes to HKLM, so it is restricted to the interfaces K2s creates itself: the KubeSwitch,
the cbr0 host endpoint and the loopback adapter switch (whatever name Get-L2BridgeName resolves to, unless an
L2 bridge adapter override is configured). Everything else (physical NICs, the WSL switch, an
external switch bound to a real NIC when the L2 bridge adapter is overridden, adapters hidden by their driver)
is rejected.
#>
function Get-K2sHidableInterfaceAliases {
    $aliases = @(
        "vEthernet ($(Get-ControlPlaneNodeDefaultSwitchName))",
        "vEthernet ($(Get-L2BridgeSwitchName)_ep)"
    )
    # with an L2 bridge adapter override the switch is bound to a real NIC, so it must never be hidden
    if (-not (Get-L2BridgeAdapterOverride)) {
        try {
            $aliases += "vEthernet ($(Get-L2BridgeName))"
        }
        catch {
            Write-Log "[NlmHidden] Loopback adapter not resolved, it is not hidable: $($_.Exception.Message)"
        }
    }
    return $aliases
}

<#
.SYNOPSIS
Checks if the registry method may be used for an interface.

.OUTPUTS
Object with Allowed (bool), Reason (string) and Adapter (the adapter object, if found).
#>
function Test-K2sInterfaceRegistryHidingAllowed {
    param (
        [Parameter(Mandatory = $true)]
        [ValidateNotNullOrEmpty()]
        [string] $InterfaceAlias
    )

    $newResult = {
        param([bool] $Allowed, [string] $Reason, $Adapter)
        [PSCustomObject]@{ Allowed = $Allowed; Reason = $Reason; Adapter = $Adapter }
    }

    if ($InterfaceAlias -notin (Get-K2sHidableInterfaceAliases)) {
        return & $newResult $false "'$InterfaceAlias' is not a K2s-owned interface" $null
    }

    $adapter = Get-NetAdapter -Name $InterfaceAlias -IncludeHidden -ErrorAction SilentlyContinue
    if (-not $adapter) {
        return & $newResult $false 'Interface not found' $null
    }
    if ($adapter.Virtual -ne $true) {
        return & $newResult $false "'$InterfaceAlias' is not a virtual adapter" $adapter
    }

    return & $newResult $true $null $adapter
}

<#
.SYNOPSIS
Finds the registry key of a network adapter by its interface GUID.

.DESCRIPTION
Matches the 'NetCfgInstanceId' value of the numbered subkeys of the network adapter class key.
Never guesses: if there is no key, or more than one key (e.g. a stale leftover), Path stays $null and Error
explains why. All candidate paths are returned so that an ambiguity can be diagnosed.

.OUTPUTS
Object with InterfaceGuid, Path, Candidates (string[]) and Error.
#>
function Get-K2sAdapterRegistryKey {
    param (
        [Parameter(Mandatory = $true)]
        [ValidateNotNullOrEmpty()]
        [string] $InterfaceGuid,
        [Parameter()]
        [string] $ClassKeyPath = 'HKLM:\SYSTEM\CurrentControlSet\Control\Class\{4d36e972-e325-11ce-bfc1-08002be10318}'
    )

    $newResult = {
        param([string] $Path, [string[]] $Candidates, [string] $ErrorText)
        [PSCustomObject]@{ InterfaceGuid = $InterfaceGuid; Path = $Path; Candidates = @($Candidates); Error = $ErrorText }
    }

    # only the four-digit subkeys are adapters; the class key also contains an access-denied 'Properties' subkey
    $found = @()
    $instanceKeys = Get-ChildItem -LiteralPath $ClassKeyPath -ErrorAction SilentlyContinue | Where-Object { $_.PSChildName -match '^\d{4}$' }
    foreach ($instanceKey in $instanceKeys) {
        $instanceId = (Get-ItemProperty -LiteralPath $instanceKey.PSPath -Name 'NetCfgInstanceId' -ErrorAction SilentlyContinue).NetCfgInstanceId
        if ($instanceId -and ($instanceId -ieq $InterfaceGuid)) {
            $found += $instanceKey.PSPath
        }
    }

    if ($found.Count -eq 0) {
        return & $newResult $null @() "no adapter registry key with NetCfgInstanceId $InterfaceGuid"
    }
    if ($found.Count -gt 1) {
        return & $newResult $null $found "ambiguous: $($found.Count) adapter registry keys with NetCfgInstanceId $InterfaceGuid ($($found -join ', '))"
    }
    return & $newResult $found[0] $found $null
}

<#
.SYNOPSIS
Reads the NCF_HIDDEN bit from the registry key of an interface. Read-only, works for any interface.

.OUTPUTS
Object with InterfaceAlias, RegistryPath, Characteristics, IsHiddenFlagSet and Error.
#>
function Get-K2sAdapterHiddenFlag {
    param (
        [Parameter(Mandatory = $true)]
        [ValidateNotNullOrEmpty()]
        [string] $InterfaceAlias,
        [Parameter()]
        [string] $ClassKeyPath = 'HKLM:\SYSTEM\CurrentControlSet\Control\Class\{4d36e972-e325-11ce-bfc1-08002be10318}'
    )

    $newResult = {
        param([string] $Path, $Characteristics, [string] $ErrorText)
        [PSCustomObject]@{
            InterfaceAlias  = $InterfaceAlias
            RegistryPath    = $Path
            Characteristics = $Characteristics
            IsHiddenFlagSet = ($null -ne $Characteristics) -and ((([int]$Characteristics) -band 0x8) -ne 0)
            Error           = $ErrorText
        }
    }

    $adapter = Get-NetAdapter -Name $InterfaceAlias -IncludeHidden -ErrorAction SilentlyContinue
    if (-not $adapter) {
        return & $newResult $null $null 'Interface not found'
    }

    $key = Get-K2sAdapterRegistryKey -InterfaceGuid $adapter.InterfaceGuid -ClassKeyPath $ClassKeyPath
    if ($key.Error) {
        return & $newResult $null $null $key.Error
    }

    $value = (Get-ItemProperty -LiteralPath $key.Path -Name 'Characteristics' -ErrorAction SilentlyContinue).Characteristics
    if ($null -eq $value) {
        return & $newResult $key.Path $null "no 'Characteristics' value in $($key.Path)"
    }
    return & $newResult $key.Path ([int]$value) $null
}

<#
.SYNOPSIS
Sets the NCF_HIDDEN bit (0x8) in the 'Characteristics' value of a K2s interface, keeping all other bits.

.DESCRIPTION
Only for the K2s-owned virtual interfaces (see Get-K2sHidableInterfaceAliases). Needs administrator rights.
This only sets the flag: Windows keeps the network profile of an adapter that is already up until the adapter
is restarted (see Set-K2sInterfaceHiddenViaRegistry). Never throws.

.OUTPUTS
Object with InterfaceAlias, RegistryPath, Applied (flag is set afterwards), Changed (value was written),
PreviousCharacteristics and Error.
#>
function Set-K2sAdapterHiddenFlag {
    [CmdletBinding(SupportsShouldProcess)]
    param (
        [Parameter(Mandatory = $true)]
        [ValidateNotNullOrEmpty()]
        [string] $InterfaceAlias,
        [Parameter()]
        [string] $ClassKeyPath = 'HKLM:\SYSTEM\CurrentControlSet\Control\Class\{4d36e972-e325-11ce-bfc1-08002be10318}'
    )

    $newResult = {
        param([bool] $Applied, [bool] $Changed, [string] $Path, $Previous, [string] $ErrorText)
        [PSCustomObject]@{
            InterfaceAlias          = $InterfaceAlias
            RegistryPath            = $Path
            Applied                 = $Applied
            Changed                 = $Changed
            PreviousCharacteristics = $Previous
            Error                   = $ErrorText
        }
    }

    $allowed = Test-K2sInterfaceRegistryHidingAllowed -InterfaceAlias $InterfaceAlias
    if (-not $allowed.Allowed) {
        return & $newResult $false $false $null $null $allowed.Reason
    }

    $flag = Get-K2sAdapterHiddenFlag -InterfaceAlias $InterfaceAlias -ClassKeyPath $ClassKeyPath
    if ($flag.Error) {
        return & $newResult $false $false $flag.RegistryPath $flag.Characteristics $flag.Error
    }
    if ($flag.IsHiddenFlagSet) {
        return & $newResult $true $false $flag.RegistryPath $flag.Characteristics $null
    }

    if (-not $PSCmdlet.ShouldProcess($flag.RegistryPath, 'Set NCF_HIDDEN (0x8) in Characteristics')) {
        return & $newResult $false $false $flag.RegistryPath $flag.Characteristics 'skipped (WhatIf)'
    }

    try {
        Set-ItemProperty -LiteralPath $flag.RegistryPath -Name 'Characteristics' -Value ($flag.Characteristics -bor 0x8) -Type DWord -ErrorAction Stop
    }
    catch {
        return & $newResult $false $false $flag.RegistryPath $flag.Characteristics "writing $($flag.RegistryPath) failed (administrator rights required): $($_.Exception.Message)"
    }
    return & $newResult $true $true $flag.RegistryPath $flag.Characteristics $null
}

<#
.SYNOPSIS
Clears the NCF_HIDDEN bit (0x8) in the 'Characteristics' value of a K2s interface, keeping all other bits.

.DESCRIPTION
Undoes Set-K2sAdapterHiddenFlag. Restricted to the K2s-owned virtual interfaces, so that an adapter hidden by its
driver is never unhidden. The adapter has to be restarted for the network profile to come back. Never throws.

.OUTPUTS
Object with InterfaceAlias, RegistryPath, Applied (flag is cleared afterwards), Changed (value was written),
PreviousCharacteristics and Error.
#>
function Clear-K2sAdapterHiddenFlag {
    [CmdletBinding(SupportsShouldProcess)]
    param (
        [Parameter(Mandatory = $true)]
        [ValidateNotNullOrEmpty()]
        [string] $InterfaceAlias,
        [Parameter()]
        [string] $ClassKeyPath = 'HKLM:\SYSTEM\CurrentControlSet\Control\Class\{4d36e972-e325-11ce-bfc1-08002be10318}'
    )

    $newResult = {
        param([bool] $Applied, [bool] $Changed, [string] $Path, $Previous, [string] $ErrorText)
        [PSCustomObject]@{
            InterfaceAlias          = $InterfaceAlias
            RegistryPath            = $Path
            Applied                 = $Applied
            Changed                 = $Changed
            PreviousCharacteristics = $Previous
            Error                   = $ErrorText
        }
    }

    $allowed = Test-K2sInterfaceRegistryHidingAllowed -InterfaceAlias $InterfaceAlias
    if (-not $allowed.Allowed) {
        return & $newResult $false $false $null $null $allowed.Reason
    }

    $flag = Get-K2sAdapterHiddenFlag -InterfaceAlias $InterfaceAlias -ClassKeyPath $ClassKeyPath
    if ($flag.Error) {
        return & $newResult $false $false $flag.RegistryPath $flag.Characteristics $flag.Error
    }
    if (-not $flag.IsHiddenFlagSet) {
        return & $newResult $true $false $flag.RegistryPath $flag.Characteristics $null
    }

    if (-not $PSCmdlet.ShouldProcess($flag.RegistryPath, 'Clear NCF_HIDDEN (0x8) in Characteristics')) {
        return & $newResult $false $false $flag.RegistryPath $flag.Characteristics 'skipped (WhatIf)'
    }

    try {
        Set-ItemProperty -LiteralPath $flag.RegistryPath -Name 'Characteristics' -Value ($flag.Characteristics -band (-bnot 0x8)) -Type DWord -ErrorAction Stop
    }
    catch {
        return & $newResult $false $false $flag.RegistryPath $flag.Characteristics "writing $($flag.RegistryPath) failed (administrator rights required): $($_.Exception.Message)"
    }
    return & $newResult $true $true $flag.RegistryPath $flag.Characteristics $null
}

<#
.SYNOPSIS
Disables and enables a network adapter again. The adapter is always enabled again, even if disabling failed.

.OUTPUTS
$true if the adapter is 'Up' within the timeout, otherwise $false. Throws if the adapter cannot be enabled again. The cbr0 host endpoint is also ready when 'Disconnected'
(a healthy endpoint reports that state), see Test-NetworkL2BridgeReady.
#>
function Restart-K2sNetAdapter {
    param (
        [Parameter(Mandatory = $true)]
        [ValidateNotNullOrEmpty()]
        [string] $InterfaceAlias,
        [Parameter()]
        [int] $TimeoutSeconds = 30
    )

    # '-IncludeHidden' is required, a hidden adapter is not found by name otherwise
    try {
        Disable-NetAdapter -Name $InterfaceAlias -IncludeHidden -Confirm:$false -ErrorAction Stop
    }
    catch {
        Write-Log "[NlmHidden] Disabling '$InterfaceAlias' failed: $($_.Exception.Message)"
    }

    # a disabled KubeSwitch would break the cluster network, so enabling is retried
    $enabled = $false
    for ($attempt = 1; ($attempt -le 3) -and (-not $enabled); $attempt++) {
        try {
            Enable-NetAdapter -Name $InterfaceAlias -IncludeHidden -Confirm:$false -ErrorAction Stop
            $enabled = $true
        }
        catch {
            Write-Log "[NlmHidden] Enabling '$InterfaceAlias' failed (attempt $attempt of 3): $($_.Exception.Message)"
            Start-Sleep -Seconds 2
        }
    }
    if (-not $enabled) {
        throw "Adapter '$InterfaceAlias' could not be enabled again after it was disabled, enable it manually"
    }

    $readyStatuses = @('Up')
    if ($InterfaceAlias -eq "vEthernet ($(Get-L2BridgeSwitchName)_ep)") {
        $readyStatuses += 'Disconnected'
    }
    for ($waited = 0; $waited -lt $TimeoutSeconds; $waited++) {
        $adapter = Get-NetAdapter -Name $InterfaceAlias -IncludeHidden -ErrorAction SilentlyContinue
        if ($adapter -and $adapter.Status -in $readyStatuses) {
            return $true
        }
        Start-Sleep -Seconds 1
    }
    Write-Log "[NlmHidden] '$InterfaceAlias' is not $($readyStatuses -join '/') $TimeoutSeconds seconds after enabling"
    return $false
}

<#
.SYNOPSIS
Hides a K2s interface through the adapter's registry key and makes sure Windows drops its network profile.

.DESCRIPTION
Fallback for Windows versions without 'netsh nlm set hidden':
1. sets the NCF_HIDDEN bit in the adapter's 'Characteristics' value (flips 'Hidden' immediately),
2. if the interface still has a network profile other than Private, restarts the adapter (Windows keeps the
   profile of an adapter that is already up until it is restarted; setting the bit earlier does not help),
3. verifies the result with Test-K2sInterfaceFirewallPosture.
If it cannot be verified, the registry change is reverted (and the adapter restarted again if it had been
restarted), so no flag is left behind that does not work. Never throws: returns Applied = $false and an Error
text, so that callers can fall back to the Private network profile.

.OUTPUTS
Object with InterfaceAlias, Applied, Restarted and Error.
#>
function Set-K2sInterfaceHiddenViaRegistry {
    [CmdletBinding(SupportsShouldProcess)]
    param (
        [Parameter(Mandatory = $true)]
        [ValidateNotNullOrEmpty()]
        [string] $InterfaceAlias,
        [Parameter()]
        [int] $TimeoutSeconds = 30,
        [Parameter()]
        [int] $SettleSeconds = 5,
        [Parameter()]
        [string] $ClassKeyPath = 'HKLM:\SYSTEM\CurrentControlSet\Control\Class\{4d36e972-e325-11ce-bfc1-08002be10318}'
    )

    $newResult = {
        param([bool] $Applied, [bool] $Restarted, [string] $ErrorText)
        [PSCustomObject]@{ InterfaceAlias = $InterfaceAlias; Applied = $Applied; Restarted = $Restarted; Error = $ErrorText }
    }

    $allowed = Test-K2sInterfaceRegistryHidingAllowed -InterfaceAlias $InterfaceAlias
    if (-not $allowed.Allowed) {
        Write-Log "[NlmHidden] Registry method not used for '$InterfaceAlias': $($allowed.Reason)"
        return & $newResult $false $false $allowed.Reason
    }
    if (-not $PSCmdlet.ShouldProcess($InterfaceAlias, 'Hide interface through its adapter registry key')) {
        return & $newResult $false $false 'skipped (WhatIf)'
    }

    $flag = Set-K2sAdapterHiddenFlag -InterfaceAlias $InterfaceAlias -ClassKeyPath $ClassKeyPath
    if (-not $flag.Applied) {
        Write-Log "[NlmHidden] Registry method failed for '$InterfaceAlias': $($flag.Error)"
        return & $newResult $false $false $flag.Error
    }
    Write-Log "[NlmHidden] NCF_HIDDEN set for '$InterfaceAlias' in $($flag.RegistryPath) (changed: $($flag.Changed))"

    $restarted = $false
    $revert = {
        param([string] $Reason)
        Write-Log "[NlmHidden] Registry method for '$InterfaceAlias' not effective ($Reason), reverting"
        if ($flag.Changed) {
            $cleared = Clear-K2sAdapterHiddenFlag -InterfaceAlias $InterfaceAlias -ClassKeyPath $ClassKeyPath
            if (-not $cleared.Applied) {
                Write-Log "[NlmHidden] Reverting the registry change for '$InterfaceAlias' failed: $($cleared.Error)"
            }
        }
        # the adapter is restored whether or not the flag was changed by this call, it must not stay disabled
        if ($restarted) {
            # give Windows the chance to classify the adapter again
            $restored = $false
            try {
                $restored = Restart-K2sNetAdapter -InterfaceAlias $InterfaceAlias -TimeoutSeconds $TimeoutSeconds
            }
            catch {
                throw "Restoring '$InterfaceAlias' after the failed hiding attempt failed: $($_.Exception.Message)"
            }
            if (-not $restored) {
                throw "Restoring '$InterfaceAlias' after the failed hiding attempt failed: the adapter did not reach a ready state"
            }
        }
        & $newResult $false $restarted $Reason
    }

    # the flag is read by Windows within a second; wait a few seconds before giving up
    $posture = $null
    for ($check = 0; $check -lt 5; $check++) {
        $posture = Test-K2sInterfaceFirewallPosture -InterfaceAlias $InterfaceAlias
        if ($posture.IsHidden) { break }
        Start-Sleep -Seconds 1
    }
    if (-not $posture.IsHidden) {
        return & $revert "interface is not reported as hidden after setting the flag"
    }

    if (-not $posture.IsAcceptable) {
        Write-Log "[NlmHidden] '$InterfaceAlias' is hidden but still has the network profile '$($posture.CurrentCategory)', restarting the adapter"
        $restarted = $true
        $restartError = $null
        $isUp = $false
        try {
            $isUp = Restart-K2sNetAdapter -InterfaceAlias $InterfaceAlias -TimeoutSeconds $TimeoutSeconds
        }
        catch {
            $restartError = $_.Exception.Message
        }
        if ($restartError) {
            # the adapter is still disabled: revert, try to restore it once more and surface the error if that fails
            return & $revert "adapter could not be enabled after the restart ($restartError)"
        }
        if (-not $isUp) {
            return & $revert "adapter is not 'Up' after the restart"
        }
        Start-Sleep -Seconds $SettleSeconds
        $posture = Test-K2sInterfaceFirewallPosture -InterfaceAlias $InterfaceAlias
        if (-not ($posture.IsHidden -and $posture.IsAcceptable)) {
            return & $revert "network profile is '$($posture.CurrentCategory)' after the restart"
        }
    }

    Write-Log "[NlmHidden] '$InterfaceAlias' is hidden through the registry (restarted: $restarted)"
    return & $newResult $true $restarted $null
}

<#
.SYNOPSIS
Hides a K2s network interface (NCF_HIDDEN) so that it is not evaluated by firewall network profiles.

.DESCRIPTION
Uses 'netsh nlm set hidden alias <alias> action hide category <category>'. If that command is not available
on this Windows version, or fails, the adapter's registry key is used instead (Set-K2sInterfaceHiddenViaRegistry).
Never throws: returns an object with Applied = $false and an Error text if hiding is not possible,
so that callers can fall back to the Private network profile. Method tells which way worked ('netsh' or 'registry').
#>
function Set-K2sInterfaceHidden {
    param (
        [Parameter(Mandatory = $true)]
        [ValidateNotNullOrEmpty()]
        [string] $InterfaceAlias,
        [Parameter()]
        [ValidateSet('private', 'public', 'unchanged')]
        [string] $Category = 'private',
        [Parameter()]
        [int] $MaxAttempts = 3,
        [Parameter()]
        [int] $RetryDelaySeconds = 2
    )

    $newResult = {
        param([bool] $Applied, [string] $ErrorText, [string] $Method)
        [PSCustomObject]@{ InterfaceAlias = $InterfaceAlias; Applied = $Applied; Error = $ErrorText; Method = $Method }
    }

    $adapter = Get-NetAdapter -Name $InterfaceAlias -IncludeHidden -ErrorAction SilentlyContinue
    if (-not $adapter) {
        Write-Log "[NlmHidden] Interface '$InterfaceAlias' not found, skipping hidden flag."
        return & $newResult $false 'Interface not found' $null
    }

    # only K2s-owned virtual interfaces are hidden, for netsh as well as for the registry method
    $allowed = Test-K2sInterfaceRegistryHidingAllowed -InterfaceAlias $InterfaceAlias
    if (-not $allowed.Allowed) {
        Write-Log "[NlmHidden] Not hiding '$InterfaceAlias': $($allowed.Reason)"
        return & $newResult $false $allowed.Reason $null
    }

    if (Test-NetshNlmHiddenSupported) {
        $lastError = ''
        for ($attempt = 1; $attempt -le $MaxAttempts; $attempt++) {
            Write-Log "[NlmHidden] Hiding '$InterfaceAlias' with category '$Category' (attempt $attempt of $MaxAttempts)"
            $result = Invoke-NetshNlm -Arguments @('set', 'hidden', 'alias', $InterfaceAlias, 'action', 'hide', 'category', $Category)
            if ($result.ExitCode -eq 0 -and $result.Output -notmatch 'parameter is incorrect') {
                Write-Log "[NlmHidden] '$InterfaceAlias' is hidden"
                return & $newResult $true $null 'netsh'
            }
            $lastError = "exit code $($result.ExitCode): $($result.Output)"
            Write-Log "[NlmHidden] Hiding '$InterfaceAlias' failed ($lastError)"
            if ($attempt -lt $MaxAttempts) {
                Start-Sleep -Seconds $RetryDelaySeconds
            }
        }
        $netshError = "netsh: $lastError"
    }
    else {
        $netshError = "netsh: 'netsh nlm set hidden' not supported"
    }

    Write-Log "[NlmHidden] $netshError, trying the registry method for '$InterfaceAlias'"
    $registryResult = Set-K2sInterfaceHiddenViaRegistry -InterfaceAlias $InterfaceAlias
    if ($registryResult.Applied) {
        return & $newResult $true $null 'registry'
    }
    return & $newResult $false "$netshError; registry: $($registryResult.Error)" $null
}

<#
.SYNOPSIS
Checks the firewall posture of an interface: hidden without a network profile, or with the Private category.

.DESCRIPTION
Acceptable is a hidden interface that has no network profile or a Private one, and a visible interface with the
Private category. A hidden interface that still has a Public/Domain profile is not acceptable (IsHidden stays $true).

.OUTPUTS
Hashtable with IsAcceptable, IsHidden, IsPrivate, CurrentCategory, InterfaceAlias and Error.
#>
function Test-K2sInterfaceFirewallPosture {
    param (
        [Parameter(Mandatory = $true)]
        [ValidateNotNullOrEmpty()]
        [string] $InterfaceAlias
    )

    $adapter = Get-NetAdapter -Name $InterfaceAlias -IncludeHidden -ErrorAction SilentlyContinue
    if (-not $adapter) {
        Write-Log "[NlmHidden] Interface '$InterfaceAlias' not found during firewall posture check."
        return @{
            IsAcceptable    = $false
            IsHidden        = $false
            IsPrivate       = $false
            CurrentCategory = 'Unknown'
            InterfaceAlias  = $InterfaceAlias
            Error           = 'Interface not found'
        }
    }

    # a hidden adapter is not returned by Get-NetAdapter without -IncludeHidden
    $visibleAdapter = Get-NetAdapter -Name $InterfaceAlias -ErrorAction SilentlyContinue
    $isHidden = ($adapter.Hidden -eq $true) -or (-not $visibleAdapter)

    $profileErrors = $null
    $connectionProfile = Get-NetConnectionProfile -InterfaceAlias $InterfaceAlias -ErrorAction SilentlyContinue -ErrorVariable profileErrors
    # no profile for the interface is an expected result, any other error means the profile is unknown
    $queryError = @($profileErrors) | Where-Object {
        $_ -and $_.CategoryInfo.Category -ne 'ObjectNotFound' -and "$($_.FullyQualifiedErrorId)" -notmatch 'NotFound'
    } | Select-Object -First 1
    if ($queryError) {
        $queryErrorText = "Querying the network profile failed: $($queryError.Exception.Message)"
        Write-Log "[NlmHidden] $queryErrorText"
        return @{
            IsAcceptable    = $false
            IsHidden        = $isHidden
            IsPrivate       = $false
            CurrentCategory = 'Unknown'
            InterfaceAlias  = $InterfaceAlias
            Error           = $queryErrorText
        }
    }
    if ($isHidden) {
        # Setting the hidden flag does not remove the network profile of an adapter that is already up:
        # hidden without a profile, or with a Private one, is fine, a Public/Domain profile is not.
        if (-not $connectionProfile) {
            return @{
                IsAcceptable    = $true
                IsHidden        = $true
                IsPrivate       = $false
                CurrentCategory = 'Hidden'
                InterfaceAlias  = $InterfaceAlias
                Error           = $null
            }
        }
        $hiddenCategory = $connectionProfile.NetworkCategory
        return @{
            IsAcceptable    = ($hiddenCategory -eq 'Private')
            IsHidden        = $true
            IsPrivate       = ($hiddenCategory -eq 'Private')
            CurrentCategory = $hiddenCategory
            InterfaceAlias  = $InterfaceAlias
            Error           = $null
        }
    }

    if (-not $connectionProfile) {
        return @{
            IsAcceptable    = $false
            IsHidden        = $false
            IsPrivate       = $false
            CurrentCategory = 'NoProfile'
            InterfaceAlias  = $InterfaceAlias
            Error           = 'No connection profile found'
        }
    }

    $category = $connectionProfile.NetworkCategory
    return @{
        IsAcceptable    = ($category -eq 'Private')
        IsHidden        = $false
        IsPrivate       = ($category -eq 'Private')
        CurrentCategory = $category
        InterfaceAlias  = $InterfaceAlias
        Error           = $null
    }
}

<#
.SYNOPSIS
Hides the interface if possible, otherwise sets it to the Private network profile (previous behavior).
#>
function Set-K2sInterfaceHiddenOrPrivate {
    param (
        [Parameter(Mandatory = $true)]
        [ValidateNotNullOrEmpty()]
        [string] $InterfaceAlias
    )

    $posture = Test-K2sInterfaceFirewallPosture -InterfaceAlias $InterfaceAlias
    if ($posture.IsHidden -and $posture.IsAcceptable) {
        Write-Log "[NlmHidden] '$InterfaceAlias' is already hidden"
        return
    }

    # netsh nlm first, adapter registry key as fallback (both inside Set-K2sInterfaceHidden)
    $hiddenResult = Set-K2sInterfaceHidden -InterfaceAlias $InterfaceAlias
    if ($hiddenResult.Applied) {
        return
    }
    Write-Log "[NlmHidden] Could not hide '$InterfaceAlias' ($($hiddenResult.Error)), falling back to Private network profile"

    try {
        Set-InterfacePrivate -InterfaceAlias $InterfaceAlias
    }
    catch {
        Write-Log "[NlmHidden] WARNING: Could not set '$InterfaceAlias' to the Private network profile: $($_.Exception.Message)"
    }
}

<#
.SYNOPSIS
Makes sure the cbr0 host endpoint is hidden, or Private if hiding is not possible. To be called once the cluster is started.
#>
function Set-K2sL2BridgeEndpointHiddenOrPrivate {
    $endpointAlias = "vEthernet ($(Get-L2BridgeSwitchName)_ep)"
    if (-not (Get-NetAdapter -Name $endpointAlias -IncludeHidden -ErrorAction SilentlyContinue)) {
        Write-Log "[NlmHidden] Interface '$endpointAlias' not found, nothing to do."
        return
    }
    Set-K2sInterfaceHiddenOrPrivate -InterfaceAlias $endpointAlias
}

function Set-IPAddressAndDnsClientServerAddress {
    param (
        [Parameter()]
        [ValidateNotNullOrEmpty()]
        [string] $IPAddress = $(throw 'Please specify the target IP address.'),
        [Parameter()]
        [ValidateNotNullOrEmpty()]
        [string] $DefaultGateway = $(throw 'Please specify the default gateway.'),
        [Parameter()]
        [ValidateNotNullOrEmpty()]
        [UInt32] $Index = $(throw 'Please specify index of card.'),
        [Parameter(Mandatory = $False)]
        [string[]]$DnsAddresses = @('8.8.8.8', '8.8.4.4')

    )
    New-NetIPAddress -IPAddress $IPAddress -PrefixLength 24 -InterfaceIndex $Index -DefaultGateway $DefaultGateway -ErrorAction SilentlyContinue | Out-Null
    
    # Filter out empty strings and validate DNS addresses
    $DnsAddresses = $DnsAddresses | Where-Object { -not [string]::IsNullOrWhiteSpace($_) }
    if ($DnsAddresses.Count -eq 0) {
        $DnsAddresses = @('8.8.8.8', '8.8.4.4')
        Write-Log "No DNS addresses provided, using default: $($DnsAddresses -join ', ')"
    }

    Write-Log "Setting DNSProxy(6) server to empty addresses and no DNS partition on interface index $Index"
    Set-DnsClient -InterfaceIndex $Index -ResetConnectionSpecificSuffix -RegisterThisConnectionsAddress $false

    $kubePath = Get-KubePath
    if ( !(Test-Path "$kubePath\bin\dnsproxy.yaml")) {
        Write-Log '           dnsproxy.exe is not configured, skipping DNS server config...'
        return
    }

    $nameServer = $DnsAddresses[0]
    $nameServerSet = Get-Content "$kubePath\bin\dnsproxy.yaml" | Select-String -Pattern $nameServer

    if ( $nameServerSet ) {
        Write-Log '           DNS Server is already configured in dnsproxy.yaml (config for dnsproxy.exe)'
        return
    }

    #Last entry in the dnsproxy.yaml is reserved for default DNS Server, we will replace the default one with machine DNS server
    $existingNameServer = Get-Content "$kubePath\bin\dnsproxy.yaml" | Select-String -Pattern '  -' | Select-Object -Last 1 | Select-Object -ExpandProperty Line
    $existingNameServer = $existingNameServer.Substring(4)
    Write-Log "           Existing DNS Address in dnsproxy.yaml $existingNameServer"
    Write-Log "           Updating dnsproxy.yaml (config for dnsproxy.exe) with DNS Address $nameServer"
    $newContent = Get-content "$kubePath\bin\dnsproxy.yaml" | ForEach-Object { $_ -replace $existingNameServer, """$nameServer""" }
    $newContent | Set-Content "$kubePath\bin\dnsproxy.yaml"
}

function Set-WSLSwitch() {
    param(
        [string]$IpAddress
    )
    $wslSwitch = 'WSL*'
    Write-Log "Configuring internal switch $wslSwitch"

    $iteration = 60
    while ($iteration -gt 0) {
        $iteration--
        $ipindex = Get-NetAdapter -Name "vEthernet ($wslSwitch)" -ErrorAction SilentlyContinue -IncludeHidden | Select-Object -expandproperty 'ifIndex'
        $interfaceAlias = Get-NetAdapter -Name "vEthernet ($wslSwitch)" -ErrorAction SilentlyContinue -IncludeHidden | Select-Object -expandproperty name
        $oldIp = $null
        if ($ipindex) {
            # needs some sync time
            Start-Sleep 2
            $oldIp = (Get-NetIPAddress -InterfaceIndex $ipindex).IPAddress
        }
        if ($ipindex -and $oldIp) {
            Test-WslNetwork
            Write-Log "ifindex of ${interfaceAlias}: $ipindex"
            Write-Log "Old ip: $oldIp"
            if ($oldIp) {
                foreach ($ip in $oldIp) {
                    Remove-NetIPAddress -InterfaceIndex $ipindex -IPAddress $oldIp -Confirm:$False -ErrorAction SilentlyContinue
                }
            }

            break
        }

        Write-Log "No vEthernet ($wslSwitch) detected yet!"
        Start-Sleep 2
    }

    if ($iteration -eq 0) {
        throw "No vEthernet ($wslSwitch) found!"
    }

    New-NetIPAddress -IPAddress $IpAddress -PrefixLength 24 -InterfaceAlias $interfaceAlias
    # enable forwarding
    netsh int ipv4 set int $interfaceAlias forwarding=enabled | Out-Null
    # change index in order to have the Ethernet card as first card (also for much better DNS queries)
    $ipindex1 = Get-NetIPInterface | Where-Object InterfaceAlias -Like $interfaceAlias | Where-Object AddressFamily -Eq IPv4 | Select-Object -expand 'ifIndex'
    Write-Log "Index for interface $interfaceAlias : ($ipindex1) -> metric 100"
    Set-NetIPInterface -InterfaceIndex $ipindex1 -InterfaceMetric 100
}

<# .DESCRIPTION
	This function restarts the Network Location Awareness Service in Windows 10.
	After 128 cluster start and stop operations, a buffer overflow happens in this service
	This causes the Loopback Adapter detection failures in SmallK8s.
	Restarting this service resets the buffer.

	For now the hook will suffice. An official solution for this shall come as part of K2s 1.1 or beyond.

	The NlaSvc has to be killed explicitly since it has dependents.
#>
function Restart-NlaSvc {
    $networkLocationAwarenessServiceName = 'NlaSvc'
    $nlaSvcProcess = Get-CimInstance -Class Win32_Service -Filter "Name LIKE '$networkLocationAwarenessServiceName'"
    # if NlaSvc is found
    if ($null -ne $nlaSvcProcess) {
        $nlaSvcStartMode = $nlaSvcProcess.StartMode
        $nlaSvcPid = $nlaSvcProcess.ProcessId
        $nlaSvcState = $nlaSvcProcess.State

        # if service is in Manual mode and in Stopped state, the service should not be started by K2s.
        if (($nlaSvcStartMode -eq 'Manual') -and (($nlaSvcState -eq 'Stopped') -or ($nlaSvcPid -eq 0))) {
            Write-Log 'Network Location Awareness service found in Manual mode and Stopped state. Service will not be restarted...'
            return;
        }

        Write-Log "Network Location Awareness service found on host running with pid $nlaSvcPid. Initiating service restart..."
        Invoke-Expression "taskkill /f /pid $nlaSvcPid"
        Start-Sleep -seconds 10
        $serviceRestarted = $false
        if ((Get-Service -Name $networkLocationAwarenessServiceName).Status -ne 'Running') {
            Write-Log "'$networkLocationAwarenessServiceName' Service is not restarted. Starting it explicitly..."
            Start-Service $networkLocationAwarenessServiceName
            $serviceRestarted = Wait-ForServiceRunning -ServiceName $networkLocationAwarenessServiceName
        }
        
        if ($serviceRestarted -eq $false) {
            Write-Log "[WARNING] '$networkLocationAwarenessServiceName' Service could not be successfully restarted !!" -Console
        }
        else {
            Write-Log "Service re-started '$networkLocationAwarenessServiceName'"
        }
    }
}

function Get-VfpRulesFilePath {
    $kubeBinPath = Get-KubeBinPath
    return "$kubeBinPath\cni\vfprules.json"
}

function Remove-VfpRulesFromWindowsNode {
    $file = Get-VfpRulesFilePath
    Remove-Item -Path $file -Force -ErrorAction SilentlyContinue
    Write-Log "Removed file '$file'"
}

function Add-VfpRulesToWindowsNode {
    param (
        [string]$VfpRulesInJsonFormat = $(throw 'Argument missing: VfpRulesInJsonFormat')
    )
    $file = Get-VfpRulesFilePath
    Remove-Item -Path $file -Force -ErrorAction SilentlyContinue
    Write-Log "Removed file '$file'"

    # The VFP rules only serve the K2s 'bridge' plugin. A pod network that uses 'win-bridge'
    # (the Linux-host worker) has no use for them, so the file stays absent.
    if ((Get-ConfigCniBridgePlugin) -eq 'win-bridge') {
        Write-Log "Not adding VFP rules: the pod bridge plugin is 'win-bridge'."
        return
    }

    $VfpRulesInJsonFormat | Out-File "$file" -Encoding ascii
    Write-Log "Added file '$file' with vfp rules"
}

# TODO: Move to infra module
function Add-VfpRoute {
    param (
        [Parameter()]
        [ValidateNotNullOrEmpty()]
        [string] $Name = $(throw 'Please specify the name of the route.'),
        [Parameter()]
        [ValidateNotNullOrEmpty()]
        [string] $Subnet = $(throw 'Please specify the subnet for the route.'),
        [Parameter()]
        [ValidateNotNullOrEmpty()]
        [string] $Gateway = $(throw 'Please specify the gateway for the route.'),
        [Parameter(Mandatory = $False)]
        [UInt32]$Priority = 0
    )

    # Hold the vfprules.json lock for the whole read-modify-write; the nodereconciler service
    # (internal/windows/nodereconciler) updates the same file under the same '<file>.lock'.
    $vfpFilePath = Get-VfpRulesFilePath
    Invoke-WithFileLock -FilePath $vfpFilePath -ScriptBlock {
        $json = Get-JsonContent -FilePath $vfpFilePath
        if (-Not $json) { return }

        $existingRoute = $json.routes | Where-Object { $_.name -eq $Name }
        if ($existingRoute) {
            Write-Log "[WARN] A VFP route with the name '$Name' already exists."
            return
        }

        # Get the highest existing priority
        $maxPriority = ($json.routes | Measure-Object -Property priority -Maximum).Maximum
        $routePriority = $Priority
        if (-Not $routePriority -or $routePriority -le $maxPriority) {
            $routePriority = $maxPriority + 1
        }

        Write-Log 'Adding new VFP route:'
        Write-Log "  Name: $Name"
        Write-Log "  Subnet: $Subnet"
        Write-Log "  Gateway: $Gateway"
        Write-Log "  Priority: $routePriority"

        $newRoute = @{
            name     = $Name
            subnet   = $Subnet
            gateway  = $Gateway
            priority = "$routePriority"
        }
        $json.routes += $newRoute
        Save-JsonContent -JsonObject $json -FilePath $vfpFilePath
        Write-Log "VFP Route '$Name' added successfully."
    }
}

function Remove-VfpRoute {
    param (
        [string]$Name
    )
    $vfpFilePath = Get-VfpRulesFilePath
    Invoke-WithFileLock -FilePath $vfpFilePath -ScriptBlock {
        $json = Get-JsonContent -FilePath $vfpFilePath
        if (-Not $json) { return }

        $routeToRemove = $json.routes | Where-Object { $_.name -eq $Name }
        if (-Not $routeToRemove) {
            Write-Log "No VFP route found with the name '$Name'."
            return
        }

        $json.routes = @($json.routes | Where-Object { $_.name -ne $Name })
        Save-JsonContent -JsonObject $json -FilePath $vfpFilePath
        Write-Log "VFP Route '$Name' removed successfully."
    }
}

function Get-VirtualSwitchName {
    param (
        [string]$Name
    )

    $interfaces = Get-NetIPInterface | Where-Object { $_.InterfaceAlias -like "vEthernet ($Name*" }
    if ($interfaces.Count -eq 0) {
        throw "No interface found with name '$Name'"
    }
    # if there are multiple interfaces with the same name, we need to find the one with the highest index
    $interface = $interfaces | Sort-Object -Property InterfaceIndex | Select-Object -First 1
    Write-Log "Found interface '$($interface.InterfaceAlias)' with index $($interface.InterfaceIndex)"
    return $interface.InterfaceAlias
}

function Wait-ForServiceRunning {
    param (
        [string] $ServiceName,
        [int] $MaxRetries = 5,
        [int] $SleepSeconds = 2
    )

    $iteration = 0
    while ($true) {
        $iteration++
        $svcstatus = $(Get-Service -Name $ServiceName -ErrorAction SilentlyContinue).Status
        if ($svcstatus -eq 'Running') {
            return $true
        }
        if ($iteration -ge $MaxRetries) {
            Write-Log "'$ServiceName' Service is not running !!"
            return $false
        }
        Write-Log "'$ServiceName' Waiting for service status to be started."
        Start-Sleep -Seconds $SleepSeconds
    }
}

function Wait-ForServiceStopped {
    param (
        [string] $ServiceName,
        [int] $MaxRetries = 10,
        [int] $SleepSeconds = 1
    )

    $iteration = 0
    while ($true) {
        $iteration++
        $service = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
        
        # Service doesn't exist or is stopped
        if ($null -eq $service -or $service.Status -eq 'Stopped') {
            return $true
        }
        
        if ($iteration -ge $MaxRetries) {
            Write-Log "'$ServiceName' Service did not stop in time (status: $($service.Status))"
            return $false
        }
        
        Write-Log "'$ServiceName' Waiting for service to stop (current status: $($service.Status))..."
        Start-Sleep -Seconds $SleepSeconds
    }
}

function Restart-HNSService {
    Write-Log "Attempting to restart '$hnsService' service..."
    
    try {
        # Try graceful restart first
        Restart-Service $hnsService -ErrorAction Stop
        Write-Log "Service '$hnsService' restarted successfully"
    }
    catch {
        Write-Log "[WARNING] Graceful restart failed: $_. Attempting force stop..."
        
        try {
            # Force stop the service if graceful restart fails
            Stop-Service $hnsService -Force -ErrorAction Stop
            Start-Sleep -Seconds 2
            Start-Service $hnsService -ErrorAction Stop
            Write-Log "Service '$hnsService' force-restarted successfully"
        }
        catch {
            Write-Log "[WARNING] Force restart also failed: $_. Service may require manual intervention."
        }
    }
    
    $serviceRestarted = Wait-ForServiceRunning -ServiceName $hnsService
    
    if ($serviceRestarted -eq $false) {
        Write-Log "[WARNING] '$hnsService' Service could not be successfully restarted !!" -Console
    }
    else {
        Write-Log "Service re-started '$hnsService'"
    }
}

function Invoke-HNSCommand {
    param (
        [scriptblock] $Command,
        [object[]] $ArgumentList,
        [int] $BaseDelayInSeconds = 2,
        [int] $MaxDelayInSeconds = 60,
        [int] $TimeoutMinutes = 10
    )

    $startTime = Get-Date
    $delay = $BaseDelayInSeconds

    while ($true) {
        try {
            if ($ArgumentList) {
                return & $Command @ArgumentList
            }
            else {
                return & $Command
            }
        }
        catch {
            Write-Log "Error encountered: $_"

            if (-not $global:HNSRestarted) {
                Restart-HNSService
                $global:HNSRestarted = $true
            }
            else {
                $elapsedMinutes = (New-TimeSpan -Start $startTime -End (Get-Date)).TotalMinutes
                if ($elapsedMinutes -ge $TimeoutMinutes) {
                    throw "HNS API failed after $TimeoutMinutes minutes of retries."
                }
                $delay = [math]::Min($delay * 2, $MaxDelayInSeconds)
            }

            Write-Log "Retrying in $delay seconds..."
            Start-Sleep -Seconds $delay
        }
    }
}

function Set-KubeSwitchToPrivate {
    
    Write-Log 'Trying to check the KubeSwitch, set to private if not set yet...'

    # get the switch name
    $WSL = Get-ConfigWslFlag
    $switchname = ''
    if ($WSL) {
        $switchname = Get-WslSwitchName
    }
    else {
        $switchname = Get-ControlPlaneNodeDefaultSwitchName
    }

    # get the real switch name
    $switchRealName = Get-VirtualSwitchName($switchname)

    # hide the switch (Private network profile as fallback); the WSL switch is only set to Private
    if ($WSL) {
        try {
            Set-InterfacePrivate -InterfaceAlias $switchRealName
        }
        catch {
            Write-Log "WARNING: Could not set '$switchRealName' to the Private network profile: $($_.Exception.Message)"
        }
    }
    else {
        Set-K2sInterfaceHiddenOrPrivate -InterfaceAlias $switchRealName
    }

    Write-Log 'Kubeswitch check finished.'
}

<#
.SYNOPSIS
Checks if the KubeSwitch firewall posture is acceptable.

.DESCRIPTION
Verifies that the KubeSwitch (Hyper-V internal switch) is hidden or has its network category set to Private.
This is required for proper communication between the Windows host and VMs on the switch.
Returns a hashtable with IsAcceptable (bool), IsHidden (bool), IsPrivate (bool) and CurrentCategory (string).

.EXAMPLE
$result = Test-KubeSwitchPrivateProfile
if (-not $result.IsAcceptable) {
    throw "KubeSwitch is set to '$($result.CurrentCategory)' - must be hidden or Private"
}
#>
function Test-KubeSwitchPrivateProfile {
    $WSL = Get-ConfigWslFlag
    $switchname = ''
    if ($WSL) {
        $switchname = Get-WslSwitchName
    }
    else {
        $switchname = Get-ControlPlaneNodeDefaultSwitchName
    }

    # get the real switch name (vEthernet interface)
    $switchRealName = $null
    try {
        $switchRealName = Get-VirtualSwitchName($switchname)
    }
    catch {
        Write-Log "[KubeSwitchCheck] Could not find interface for switch '$switchname': $_"
        return @{
            IsPrivate       = $false
            IsHidden        = $false
            IsAcceptable    = $false
            CurrentCategory = 'Unknown'
            SwitchName      = $switchname
            InterfaceAlias  = $null
            Error           = "Switch interface not found: $_"
        }
    }

    $posture = Test-K2sInterfaceFirewallPosture -InterfaceAlias $switchRealName
    Write-Log "[KubeSwitchCheck] KubeSwitch '$switchRealName' firewall posture: category=$($posture.CurrentCategory), hidden=$($posture.IsHidden), acceptable=$($posture.IsAcceptable)"

    return @{
        IsPrivate       = $posture.IsPrivate
        IsHidden        = $posture.IsHidden
        IsAcceptable    = $posture.IsAcceptable
        CurrentCategory = $posture.CurrentCategory
        SwitchName      = $switchname
        InterfaceAlias  = $switchRealName
        Error           = $posture.Error
    }
}

function Add-HostBridgeIpReservation {
    param(
        [string] $PodSubnetworkNumber = $(throw 'Argument missing: PodSubnetworkNumber')
    )
    # Reserve the host bridge endpoint IP in the host-local IPAM state directory
    # so that the CNI IPAM plugin does not allocate it to pods, avoiding HCN error 0x803b002f
    $l2BridgeName = Get-L2BridgeSwitchName
    $stateDir = Join-Path $hostLocalIpamStateDir $l2BridgeName
    $bridgeIp = Get-ConfiguredClusterCIDRNextHop -PodSubnetworkNumber $PodSubnetworkNumber

    if (-not (Test-Path $stateDir)) {
        New-Item -ItemType Directory -Path $stateDir -Force | Out-Null
        Write-Log "[IPAM] Created host-local state directory: $stateDir"
    }

    $reservationFile = Join-Path $stateDir $bridgeIp
    if (-not (Test-Path $reservationFile)) {
        # host-local format: containerID\r\nifname
        Set-Content -Path $reservationFile -Value "host-bridge-reservation`r`ncbr0_ep" -NoNewline
        Write-Log "[IPAM] Reserved bridge endpoint IP $bridgeIp in host-local IPAM state" -Console
    }
    else {
        Write-Log "[IPAM] Bridge endpoint IP $bridgeIp already reserved in host-local IPAM state"
    }
}

function Remove-HostBridgeIpReservation {
    param(
        [string] $PodSubnetworkNumber = $(throw 'Argument missing: PodSubnetworkNumber')
    )
    $l2BridgeName = Get-L2BridgeSwitchName
    $stateDir = Join-Path $hostLocalIpamStateDir $l2BridgeName
    $bridgeIp = Get-ConfiguredClusterCIDRNextHop -PodSubnetworkNumber $PodSubnetworkNumber
    $reservationFile = Join-Path $stateDir $bridgeIp

    if (Test-Path $reservationFile) {
        $content = Get-Content -Path $reservationFile -Raw -ErrorAction SilentlyContinue
        if ($content -and $content.Contains('host-bridge-reservation')) {
            Remove-Item -Path $reservationFile -Force -ErrorAction SilentlyContinue
            Write-Log "[IPAM] Removed bridge endpoint IP reservation for $bridgeIp"
        }
    }
}

Export-ModuleMember -Function Add-Route, Remove-Route, Update-RoutePriority
Export-ModuleMember Set-IndexForDefaultSwitch, Get-ConfiguredClusterCIDRHost,
New-ExternalSwitch, Remove-ExternalSwitch,
Set-InterfacePrivate,
Get-L2BridgeSwitchName,
Set-IPAddressAndDnsClientServerAddress, Set-WSLSwitch,
Add-VfpRulesToWindowsNode, Remove-VfpRulesFromWindowsNode, Get-ConfiguredClusterCIDRNextHop,
Add-VfpRoute, Remove-VfpRoute, Get-VirtualSwitchName, Set-KubeSwitchToPrivate, Invoke-HNSCommand,
Wait-ForServiceStopped, Wait-ForServiceRunning, Test-KubeSwitchPrivateProfile,
Add-HostBridgeIpReservation, Remove-HostBridgeIpReservation,
Test-NetshNlmHiddenSupported, Set-K2sInterfaceHidden, Set-K2sInterfaceHiddenOrPrivate, Set-K2sL2BridgeEndpointHiddenOrPrivate, Test-K2sInterfaceFirewallPosture,
Set-K2sInterfaceHiddenViaRegistry, Get-K2sAdapterHiddenFlag, Set-K2sAdapterHiddenFlag, Clear-K2sAdapterHiddenFlag,
Get-K2sAdapterRegistryKey
