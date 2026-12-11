# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

$configModule = "$PSScriptRoot\..\..\..\..\infra\k2s.infra.module\config\config.module.psm1"
$vmModule = "$PSScriptRoot\..\..\..\..\node\k2s.node.module\linuxnode\vm\vm.module.psm1"
$pathModule = "$PSScriptRoot\..\..\..\..\infra\k2s.infra.module\path\path.module.psm1"
$containerRuntimeModule = "$PSScriptRoot\..\..\..\..\node\k2s.node.module\linuxnode\runtime\container-runtime.module.psm1"
Import-Module $configModule, $vmModule, $pathModule, $containerRuntimeModule

$setupJsonFile = Get-SetupConfigFilePath
$kubePath = Get-KubePath
$binDir = "$kubePath\bin"
$nerdctlExe = "$binDir\nerdctl.exe"
$dockerDir = "$binDir\docker"
$dockerExe = "$dockerDir\docker.exe"

function Add-RegistryToSetupJson([string]$Name) {
    $parsedSetupJson = Get-Content -Raw $setupJsonFile | ConvertFrom-Json

    $registryMemberExists = Get-Member -InputObject $parsedSetupJson -Name 'Registries' -MemberType Properties
    if (!$registryMemberExists) {
        $parsedSetupJson = $parsedSetupJson | Add-Member -NotePropertyMembers @{Registries = @() } -PassThru
    }

    $registryAlreadyExists = $parsedSetupJson.Registries | Where-Object { $_ -eq $Name }
    if (!$registryAlreadyExists) {
        $parsedSetupJson.Registries += $Name
        $tempPath = "$setupJsonFile.tmp"
        $parsedSetupJson | ConvertTo-Json -Depth 100 | Set-Content -Force $tempPath -Confirm:$false
        Move-Item -Path $tempPath -Destination $setupJsonFile -Force
    }
}

function Remove-RegistryFromSetupJson([string]$Name, [bool]$IsRegex) {
    $parsedSetupJson = Get-Content -Raw $setupJsonFile | ConvertFrom-Json

    $registryMemberExists = Get-Member -InputObject $parsedSetupJson -Name 'Registries' -MemberType Properties
    if ($registryMemberExists) {
        $registries = $parsedSetupJson.Registries
        if ($IsRegex) {
            $newRegistry = @($registries | Where-Object { $_ -notmatch $Name })
        }
        else {
            $newRegistry = @($registries | Where-Object { $_ -ne $Name })
        }

        if ($newRegistry) {
            $parsedSetupJson.Registries = $newRegistry
        }
        else {
            $parsedSetupJson.PSObject.Properties.Remove('Registries')
        }
        $tempPath = "$setupJsonFile.tmp"
        $parsedSetupJson | ConvertTo-Json -Depth 100 | Set-Content -Force $tempPath -Confirm:$false
        Move-Item -Path $tempPath -Destination $setupJsonFile -Force
    }
}

function Get-RegistriesFromSetupJson() {
    $parsedSetupJson = Get-Content -Raw $setupJsonFile | ConvertFrom-Json
    $registryMemberExists = Get-Member -InputObject $parsedSetupJson -Name 'Registries' -MemberType Properties
    if ($registryMemberExists) {
        return $parsedSetupJson.Registries
    }
    return $null
}

function Add-RegistryAuthToContainerdConfigToml {
    param(
        [Parameter()]
        [String]
        $registryName,
        [Parameter()]
        [String]
        $authJson
    )
    $containerdConfig = "$kubePath\cfg\containerd\config.toml"
    Write-Log "Changing $containerdConfig"

    $content = Get-Content $containerdConfig | Out-String
    if ($content.Contains("[plugins.""io.containerd.grpc.v1.cri"".registry.configs.""$registryName"".auth]")) {
        return
    }

    $dockerConfig = $authJson | ConvertFrom-Json
    $dockerAuth = $dockerConfig.psobject.properties['auths'].value
    $authk2s = $dockerAuth.psobject.properties["$registryName"].value
    $auth = $authk2s.psobject.properties['auth'].value

    $authPlaceHolder = Get-Content $containerdConfig | Select-String '#add_new_registry_auth' | Select-Object -ExpandProperty Line
    if ( $authPlaceHolder ) {
        $content = Get-Content $containerdConfig
        $content | ForEach-Object { $_.replace($authPlaceHolder, "        [plugins.""io.containerd.grpc.v1.cri"".registry.configs.""$registryName"".auth]`r`n          auth = ""$auth""`r`n`r`n        #add_new_registry_auth") } | Set-Content $containerdConfig
    }
}

function Remove-RegistryAuthToContainerdConfigToml {
    param(
        [Parameter()]
        [String]
        $registryName,
        [Parameter()]
        [String]
        $authJson
    )
    $containerdConfig = "$kubePath\cfg\containerd\config.toml"
    Write-Log "Changing $containerdConfig"

    $authk2s = Get-RegistryAuthEntry -RegistryName $registryName -AuthJson $authJson
    
    # Only proceed if auth entry exists for this registry
    if ($null -ne $authk2s) {
        $auth = $authk2s.psobject.properties['auth'].value
        (Get-Content $containerdConfig | Select-String "$registryName"".auth]" -notmatch) | Set-Content $containerdConfig
        (Get-Content $containerdConfig | Select-String "auth = ""$auth""" -notmatch) | Set-Content $containerdConfig
    }
    else {
        Write-Log "[Registry] No auth entry found for '$registryName' in auth.json, skipping containerd config update"
    }
}


function Connect-Docker {
    param (
        [Parameter(Mandatory = $false)]
        [string]$username = '',
        [Parameter(Mandatory = $false)]
        [string]$password = '',
        [Parameter(Mandatory = $false)]
        [string]$registry
    )

    $retries = 5
    $success = $false
    while ($retries -gt 0) {
        $retries--
        if ($username -eq '' -and $password -eq '') {
            $success = $(&$dockerExe login $registry 2>$null | % { $_ -match 'Login Succeeded' })
        }
        else {
            $success = $(&$dockerExe login -u $username -p $password $registry 2>$null | % { $_ -match 'Login Succeeded' })
        }

        if ($success) {
            Write-Log 'docker login succeeded'
            break
        }
        Start-Sleep 1
    }

    if (!$success) {
        throw "Login to registry $registry not possible! Please check credentials!"
    }
}

function Connect-Nerdctl {
    param (
        [Parameter(Mandatory = $false)]
        [string]$username = '',
        [Parameter(Mandatory = $false)]
        [string]$password = '',
        [Parameter(Mandatory = $false)]
        [string]$registry
    )

    $retries = 5
    $success = $false
    while ($retries -gt 0) {
        $retries--
        if ($username -eq '' -and $password -eq '') {
            $success = $(&$nerdctlExe -n="k8s.io" --insecure-registry login $registry 2>$null | % { $_ -match 'Login Succeeded' })
        }
        else {
            $success = $(&$nerdctlExe -n="k8s.io" --insecure-registry login -u $username -p $password $registry 2>$null | % { $_ -match 'Login Succeeded' })
        }

        if ($success) {
            Write-Log 'nerdctl login succeeded'
            break
        }
        Start-Sleep 1
    }

    if (!$success) {
        throw "Login to registry $registry not possible! Please check credentials!"
    }
}

function Disconnect-Nerdctl {
    param (
        [Parameter(Mandatory = $false)]
        [string]$registry
    )

    &$nerdctlExe -n="k8s.io" logout $registry
}

function Connect-Buildah {
    param (
        [Parameter(Mandatory = $false)]
        [string]$username = '',
        [Parameter(Mandatory = $false)]
        [string]$password = '',
        [Parameter(Mandatory = $false)]
        [string]$registry
    )

    $retries = 5
    $success = $false
    while ($retries -gt 0) {
        $retries--
        if ($username -eq '' -and $password -eq '') {
            $success = (Invoke-CmdOnControlPlaneViaSSHKey "sudo buildah login --authfile /root/.config/containers/auth.json '$registry' > /dev/null 2>&1").Success
        }
        else {
            $success = (Invoke-CmdOnControlPlaneViaSSHKey "sudo buildah login --authfile /root/.config/containers/auth.json -u '$username' -p '$password' '$registry' > /dev/null 2>&1" -NoLog -IgnoreErrors).Success
            Write-Log("cmd: sudo buildah login --authfile /root/.config/containers/auth.json -u 'user' -p '<redacted>' '$registry' > /dev/null 2>&1 (redacted output)")
        }

        if ($success) {
            Write-Log 'buildah login succeeded'
            break
        }
        Start-Sleep 1
    }

    if (!$success) {
        throw "Login to registry $registry not possible! Please check credentials!"
    }
}

function Disconnect-Buildah {
    param (
        [Parameter(Mandatory = $false)]
        [string]$registry
    )

    (Invoke-CmdOnControlPlaneViaSSHKey "sudo buildah logout --authfile /root/.config/containers/auth.json '$registry'").Output | Write-Log
}

<#
.SYNOPSIS
Logs in to a registry on the Linux control plane, with the tool of its container runtime.
.DESCRIPTION
CRI-O: Buildah. containerd: nerdctl; containerd also gets the credentials, so that the kubelet can pull
the images of pods from the registry as on the Windows node.
.PARAMETER Insecure
containerd only: accept a registry without a trusted certificate or with plain HTTP. CRI-O reads that from the registry configuration.
#>
function Connect-LinuxRegistry {
    param (
        [Parameter(Mandatory = $false)]
        [string]$username = '',
        [Parameter(Mandatory = $false)]
        [string]$password = '',
        [Parameter(Mandatory = $false)]
        [string]$registry,
        [Parameter(Mandatory = $false)]
        [switch]$Insecure
    )

    if ((Get-ConfigLinuxContainerRuntime) -ne 'containerd') {
        Connect-Buildah -username $username -password $password -registry $registry
        return
    }

    $proxyPrefix = Get-LinuxContainerRuntimeProxyEnvironmentPrefix -Runtime 'containerd' -Reference $registry
    $loginCommand = Get-ContainerdRegistryLoginCommand -Registry $registry -UserName $username -Password $password -EnvironmentPrefix $proxyPrefix -Insecure:$Insecure
    $retries = 5
    $success = $false
    while ($retries -gt 0) {
        $retries--
        $success = (Invoke-CmdOnControlPlaneViaSSHKey $loginCommand -NoLog -IgnoreErrors).Success
        if ($success) {
            Write-Log 'nerdctl login on the Linux control plane succeeded'
            break
        }
        Start-Sleep 1
    }

    if (!$success) {
        throw "Login to registry $registry not possible! Please check credentials!"
    }

    foreach ($command in (Get-ContainerdRegistryAuthCommands -Registry $registry -UserName $username -Password $password)) {
        if (!(Invoke-CmdOnControlPlaneViaSSHKey $command -NoLog -IgnoreErrors).Success) {
            throw "The credentials of registry $registry could not be added to containerd on the Linux control plane!"
        }
    }
}

<#
.SYNOPSIS
Removes the credentials of a registry from the Linux control plane, with the tool of its container runtime.
#>
function Disconnect-LinuxRegistry {
    param (
        [Parameter(Mandatory = $false)]
        [string]$registry
    )

    if ((Get-ConfigLinuxContainerRuntime) -ne 'containerd') {
        Disconnect-Buildah -registry $registry
        return
    }

    (Invoke-CmdOnControlPlaneViaSSHKey (Get-ContainerdRegistryLogoutCommand -Registry $registry) -IgnoreErrors).Output | Write-Log
}

<#
.SYNOPSIS
Returns the credentials of a registry in the format of the auth file of the Linux control plane.
.DESCRIPTION
CRI-O: the auth file, in which Buildah stores the credentials under the name of the registry.
containerd: nerdctl can store them under another name, so the credentials are taken from the login that was made with them.
#>
function Get-RegistryAuthJson {
    param (
        [Parameter(Mandatory = $true)]
        [string]$RegistryName,
        [Parameter(Mandatory = $false)]
        [string]$UserName = '',
        [Parameter(Mandatory = $false)]
        [string]$Password = ''
    )

    if ((Get-ConfigLinuxContainerRuntime) -ne 'containerd') {
        return (Invoke-CmdOnControlPlaneViaSSHKey 'sudo cat /root/.config/containers/auth.json' -NoLog).Output | Out-String
    }

    $auth = [Convert]::ToBase64String([System.Text.Encoding]::UTF8.GetBytes("${UserName}:$Password"))
    return @{ auths = @{ $RegistryName = @{ auth = $auth } } } | ConvertTo-Json -Depth 3
}

# Returns the entry of a registry in the content of an auth file, or $null. Buildah stores the credentials under the
# name of the registry; nerdctl adds the HTTPS port to a name without a port.
function Get-RegistryAuthEntry {
    param (
        [string]$RegistryName,
        [string]$AuthJson
    )

    $auths = ($AuthJson | ConvertFrom-Json).psobject.properties['auths'].value
    if ($null -eq $auths) {
        return $null
    }
    foreach ($name in @($RegistryName, "${RegistryName}:443")) {
        $entry = $auths.psobject.properties[$name]
        if ($null -ne $entry) {
            return $entry.value
        }
    }
    return $null
}

function Get-ConfiguredRegistryFromImageName {
    param (
        [Parameter()]
        [string] $ImageName
    )

    if (!$ImageName.Contains('/')) {
        throw 'Please check ImageName! Cannot get registry name!'
    }

    $registry = $($ImageName -split '/')[0]

    $registries = Get-RegistriesFromSetupJson
    if ($null -eq $registries) {
        return $null
    }
    $registryExists = $registries | Where-Object { $_ -eq $registry }

    if ($registryExists) {
        return $registry
    }
    else {
        return $null
    }
}

function Set-Registry {
    param(
        [Parameter()]
        [String]
        $Name,
        [Parameter()]
        [switch]
        $Https,
        [Parameter()]
        [switch] $SkipVerify,
        [Parameter()]
        [switch] $LocalRegistry,
        [Parameter(Mandatory = $false)]
        [String]
        $Mirror,
        [Parameter(Mandatory = $false)]
        [String]
        $Server
    )

    if (!$Https -or $LocalRegistry) {
        $SkipVerify = $true
    }

    # Control-plane CRI-O, reached via SSH from the Windows host
    $fileName = $Name -replace ':', ''

    $linuxRuntime = Get-ConfigLinuxContainerRuntime
    if ($linuxRuntime -ne 'containerd') {
        (Invoke-CmdOnControlPlaneViaSSHKey -Timeout 2 -CmdToExecute 'mkdir -p /etc/containers/registries.conf.d').Output | Write-Log
        (Invoke-CmdOnControlPlaneViaSSHKey -Timeout 2 -CmdToExecute "echo -e `'[[registry]]\nlocation=\""$Name\""\ninsecure=$($SkipVerify.ToString().ToLower())`' | sudo tee /etc/containers/registries.conf.d/$fileName.conf").Output | Write-Log

        if ($Mirror -and $Server) {
            (Invoke-CmdOnControlPlaneViaSSHKey -Timeout 2 -CmdToExecute "echo -e `'[[registry.mirror]]\nlocation=\""$Mirror\""\ninsecure=$($SkipVerify.ToString().ToLower())`' | sudo tee -a /etc/containers/registries.conf.d/$fileName.conf").Output | Write-Log
        }

        (Invoke-CmdOnControlPlaneViaSSHKey -Timeout 2 -CmdToExecute 'sudo systemctl daemon-reload').Output | Write-Log
        (Invoke-CmdOnControlPlaneViaSSHKey -Timeout 2 -CmdToExecute 'sudo systemctl restart crio').Output | Write-Log
    }

    Set-ContainerdRegistry -Name $Name -Https:$Https -SkipVerify:$SkipVerify -LocalRegistry:$LocalRegistry -Mirror $Mirror -Server $Server

    ######################
    # Linux (containerd) #
    ######################
    if ($linuxRuntime -eq 'containerd') {
        # the Linux node gets the hosts.toml of the Windows node; BuildKit has its own registry settings
        $folderName = $Name -replace ':', ''
        $hostsTomlContent = Get-Content -Path "$(Get-SystemDriveLetter):\etc\containerd\certs.d\$folderName\hosts.toml" -Raw
        $commands = @(Get-ContainerdRegistryConfigCommands -Registry $Name -HostsToml ($hostsTomlContent -replace "`r", ''))
        if ($Mirror -and $Server) {
            $commands += Get-BuildKitRegistryConfigCommands -Registry $Name -Mirror $Mirror -SkipVerify:$SkipVerify
        }
        else {
            $commands += Get-BuildKitRegistryConfigCommands -Registry $Name -PlainHttp:(!$Https) -SkipVerify:$SkipVerify
        }
        foreach ($command in $commands) {
            $result = Invoke-CmdOnControlPlaneViaSSHKey -Timeout 2 -CmdToExecute $command
            $result.Output | Write-Log
            if (!$result.Success) {
                throw "The registry '$Name' could not be configured on the Linux control plane"
            }
        }
    }
}

<#
.DESCRIPTION
Configures the registry for the containerd of the local Windows node only.
#>
function Set-ContainerdRegistry {
    param(
        [Parameter()]
        [String]
        $Name,
        [Parameter()]
        [switch]
        $Https,
        [Parameter()]
        [switch] $SkipVerify,
        [Parameter()]
        [switch] $LocalRegistry,
        [Parameter(Mandatory = $false)]
        [String]
        $Mirror,
        [Parameter(Mandatory = $false)]
        [String]
        $Server
    )

    if ($Https) {
        $protocol = 'https'
    }
    else {
        $protocol = 'http'
        $SkipVerify = $true
    }

    if ($LocalRegistry) {
        $SkipVerify = $true
    }

    $folderName = $Name -replace ':', ''

    New-Item -Path "$(Get-SystemDriveLetter):\etc\containerd\certs.d\$folderName" -ItemType Directory -Force | Out-Null

    $content = ''

    if ($LocalRegistry) {
        $content += @"
server = "${protocol}://$Name"
"@
    }

    if ($Mirror -and $Server) {
        $content += @"

server = "${protocol}://$Server"  # default after trying hosts

[host."${protocol}://$Mirror"]
  capabilities = ["pull", "resolve"]
  skip_verify = $($SkipVerify.ToString().ToLower())

[host."${protocol}://$Server"]
  capabilities = ["pull", "resolve"]
"@
    } 
    else {    

        $content += @"

[host."${protocol}://$Name"]
  capabilities = ["pull", "resolve", "push"]
  skip_verify = $($SkipVerify.ToString().ToLower())
  plain_http = $($(!$Https).ToString().ToLower())
"@
    }
    
    $content | Set-Content -Path "$(Get-SystemDriveLetter):\etc\containerd\certs.d\$folderName\hosts.toml"
}

function Remove-Registry {
    param(
        [Parameter()]
        [String]
        $Name
    )

    if ((Get-ConfigLinuxContainerRuntime) -eq 'containerd') {
        # Linux (containerd)
        foreach ($command in (Get-ContainerdRegistryRemovalCommands -Registry $Name)) {
            (Invoke-CmdOnControlPlaneViaSSHKey -Timeout 2 -CmdToExecute $command).Output | Write-Log
        }
    }
    else {
        # Linux (cri-o)
        $fileName = $Name -replace ':', ''
        (Invoke-CmdOnControlPlaneViaSSHKey -Timeout 2 -CmdToExecute "sudo rm -rf /etc/containers/registries.conf.d/$fileName.conf").Output | Write-Log

        (Invoke-CmdOnControlPlaneViaSSHKey -Timeout 2 -CmdToExecute 'sudo systemctl daemon-reload').Output | Write-Log
        (Invoke-CmdOnControlPlaneViaSSHKey -Timeout 2 -CmdToExecute 'sudo systemctl restart crio').Output | Write-Log
    }

    # Windows (containerd)
    $folderName = $Name -replace ':', ''
    Remove-Item -Force "$(Get-SystemDriveLetter):\etc\containerd\certs.d\$folderName" -Recurse -Confirm:$False -ErrorAction SilentlyContinue
}

Export-ModuleMember -Function Add-RegistryToSetupJson,
Remove-RegistryFromSetupJson,
Get-RegistriesFromSetupJson,
Add-RegistryAuthToContainerdConfigToml,
Remove-RegistryAuthToContainerdConfigToml,
Connect-Docker,
Connect-Buildah,
Disconnect-Buildah,
Connect-LinuxRegistry,
Disconnect-LinuxRegistry,
Get-RegistryAuthJson,
Connect-Nerdctl,
Disconnect-Nerdctl,
Get-ConfiguredRegistryFromImageName,
Set-Registry,
Set-ContainerdRegistry,
Remove-Registry
