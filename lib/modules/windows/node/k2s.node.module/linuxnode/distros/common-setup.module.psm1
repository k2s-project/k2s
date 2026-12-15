# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0


$infraModule = "$PSScriptRoot\..\..\..\..\infra\k2s.infra.module\k2s.infra.module.psm1"
$provisioningModule = "$PSScriptRoot\..\baseimage\provisioning.module.psm1"
$vmModule = "$PSScriptRoot\..\vm\vm.module.psm1"
$containerRuntimeModule = "$PSScriptRoot\..\runtime\container-runtime.module.psm1"
$webhookAuthModule = "$PSScriptRoot\clusterip-webhook-auth.module.psm1"
Import-Module $infraModule, $provisioningModule, $vmModule, $containerRuntimeModule, $webhookAuthModule

$kubernetesVersion = Get-DefaultK8sVersion

$controlPlaneUserName = Get-DefaultUserNameControlPlane
$controlPlaneIpAddress = Get-ConfiguredIPControlPlane
$wslConfigurationFilePath = '/etc/wsl.conf'
$offlineK2sDebPackagesDirectory = 'apt-offline-k2s'
$kubernetesDebPackagesDirectory = 'kubernetes'
$buildahDebPackagesDirectory = 'buildah'
$containerdArtifactsDirectory = 'containerd'

$binPath = Get-KubeBinPath
$directoryOfLinuxNodeArtifactsOnWindowsHost = "$binPath\linuxnode"
$baseDirectoryOfKubenodeDebPackagesOnWindowsHost = "$directoryOfLinuxNodeArtifactsOnWindowsHost\packages"
$directoryOfKubenodeImagesOnWindowsHost = "$directoryOfLinuxNodeArtifactsOnWindowsHost\images"

$linuxNodeArtifactsZipFileName = 'LinuxNodeArtifacts.zip'
$pathOfLinuxNodeArtifactsPackageOnWindowsHost = "$binPath\$linuxNodeArtifactsZipFileName"

function Get-KubenodeNoProxy {
    $entries = @(
        'localhost',
        '127.0.0.1',
        '::1',
        '.local',
        '.cluster.local',
        '.svc',
        (Get-ConfiguredIPControlPlane),
        (Get-ConfiguredKubeSwitchIP),
        (Get-ConfiguredClusterCIDR),
        (Get-ConfiguredClusterCIDRServices),
        (Get-ConfiguredKubeDnsServiceIP)
    )

    return (($entries | Where-Object { ![string]::IsNullOrWhiteSpace($_) } | Sort-Object -Unique) -join ',')
}

Function Assert-GeneralComputerPrerequisites {
    Param(
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = $(throw 'Argument missing: UserPwd'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress')
    )
    $remoteUser = "$UserName@$IpAddress"
    $remoteUserPwd = $UserPwd

    Write-Log 'Checking if the hostname contains only allowed characters...'
    $hostnameResult = Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute 'hostname' -RemoteUser "$remoteUser" -RemoteUserPwd "$remoteUserPwd" -Retries 3 -Timeout 3
    if (-not $hostnameResult.Success) {
        throw "Could not retrieve the hostname of the computer with IP '$IpAddress': SSH command 'hostname' failed after retrying. Output: $($hostnameResult.Output)"
    }
    [string]$hostname = $hostnameResult.Output
    if ([string]::IsNullOrWhiteSpace($hostname) -eq $true) {
        throw "The hostname of the computer with IP '$IpAddress' could not be retrieved."
    }
    $hasHostnameUppercaseChars = [regex]::IsMatch($hostname, '[^a-z]+')
    if ($hasHostnameUppercaseChars) {
        throw "The hostname '$hostname' of the computer reachable on IP '$IpAddress' contains not allowed characters. " +
        'Only a hostname that follows the pattern [a-z] is allowed.'
    }
    else {
        Write-Log ' ...done'
    }
}

Function Set-UpComputerBeforeProvisioning {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = '',
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress'),
        [parameter(Mandatory = $false)]
        [string] $Proxy = '',
        [string] $InstalledDistribution = 'debian13'
    )
    $remoteUser = "$UserName@$IpAddress"
    $remoteUserPwd = $UserPwd
    if ( $Proxy -ne '' ) {
        Write-Log "Setting proxy '$Proxy'"
        $linuxScriptDir = Get-LinuxScriptPath -InstalledDistribution $InstalledDistribution -InstallationPath $installationPath
        $setProxyScript = "$linuxScriptDir\setproxy.sh"
        
        Invoke-RemoteScript -LocalScriptPath $setProxyScript `
                            -UserName $UserName `
                            -IpAddress $IpAddress `
                            -UserPwd $UserPwd `
                            -Arguments @($Proxy) `
                            -CleanupAfterExecution `
                            -Retries 3
        
        Write-Log "Proxy configuration completed" -Console
    }

    if (![string]::IsNullOrWhiteSpace($UserPwd)) {
        Write-Log 'Retrieve hostname'
        [string]$hostname = (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute 'hostname' -RemoteUser "$remoteUser" -RemoteUserPwd "$remoteUserPwd").Output
        if ([string]::IsNullOrWhiteSpace($hostname) -eq $true) {
            throw "The hostname of the computer with IP '$IpAddress' could not be retrieved."
        }
        
        Write-Log "Add hostname '$hostname' to /etc/hosts"
        (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute "sudo sed -i 's/\tlocalhost/\tlocalhost $hostname/g' /etc/hosts" -RemoteUser "$remoteUser" -RemoteUserPwd "$remoteUserPwd").Output
    }
}

Function Set-UpComputerAfterProvisioning {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = $(throw 'Argument missing: UserPwd'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress')
    )
    $remoteUser = "$UserName@$IpAddress"
    $remoteUserPwd = $UserPwd

    Write-Log 'Copying some dotfiles to remote computer ...'
    CopyDotFile -SourcePath "$PSScriptRoot\..\common\dotfiles\" -DotFile '.inputrc' -RemoteUser $remoteUser -RemoteUserPwd $remoteUserPwd
    CopyDotFile -SourcePath "$PSScriptRoot\..\common\dotfiles\" -DotFile '.bash_kubectl' -RemoteUser $remoteUser -RemoteUserPwd $remoteUserPwd
    CopyDotFile -SourcePath "$PSScriptRoot\..\common\dotfiles\" -DotFile '.bash_docker' -RemoteUser $remoteUser -RemoteUserPwd $remoteUserPwd
    CopyDotFile -SourcePath "$PSScriptRoot\..\common\dotfiles\" -DotFile '.bash_aliases' -RemoteUser $remoteUser -RemoteUserPwd $remoteUserPwd

    Write-Log 'Set time zone in VM to UTC (will be updated to host timezone on first start)...'
    (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute 'sudo timedatectl set-timezone UTC' -RemoteUser $remoteUser -RemoteUserPwd $remoteUserPwd).Output | Write-Log

    Write-Log 'Enable hushlogin...'
    (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute 'touch ~/.hushlogin' -RemoteUser $remoteUser -RemoteUserPwd $remoteUserPwd).Output | Write-Log
}

Function Set-KubernetesAptRepository {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $UserName = $(throw 'Argument missing: UserName'),
        [string] $UserPwd = '',
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string] $IpAddress = $(throw 'Argument missing: IpAddress'),
        [string] $Proxy = '',
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $K8sVersion = $(throw 'Argument missing: K8sVersion')
    )
    $remoteUser = "$UserName@$IpAddress"
    
    $executeRemoteCommand = {
        param(
            $command = $(throw 'Argument missing: Command'),
            [switch]$IgnoreErrors = $false, [string]$RepairCmd = $null, [uint16]$Retries = 0
        )
        if ([string]::IsNullOrWhiteSpace($UserPwd)) {
            (Invoke-CmdOnVmViaSSHKey -CmdToExecute $command -UserName $UserName -IpAddress $IpAddress -Retries $Retries -RepairCmd $RepairCmd -IgnoreErrors:$IgnoreErrors).Output | Write-Log
        }
        else {
            (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $command -RemoteUser "$remoteUser" -RemoteUserPwd "$UserPwd" -Retries $Retries -RepairCmd $RepairCmd -IgnoreErrors:$IgnoreErrors).Output | Write-Log
        }
    }
    Write-Log 'Prepare for Kubernetes installation'
    &$executeRemoteCommand 'sudo DEBIAN_FRONTEND=noninteractive apt-get install -y gpg' -Retries 2 -RepairCmd 'sudo dpkg --configure -a; sudo apt --fix-broken install'

    Write-Log 'Install curl'
    &$executeRemoteCommand 'sudo DEBIAN_FRONTEND=noninteractive apt-get install -qq --yes curl' -Retries 2 -RepairCmd 'sudo dpkg --configure -a; sudo apt --fix-broken install'


    # we need major and minor for apt keys
    $proxyToAdd = ''
    if ($Proxy -ne '') {
        $proxyToAdd = " --Proxy $Proxy"
    }
    $pkgShortK8sVersion = $K8sVersion.Substring(0, $K8sVersion.lastIndexOf('.'))
    $kubernetesPublicKeyFilePath = '/tmp/kubernetes.key'
    $kubernetesAptKeyFilePath = '/usr/share/keyrings/kubernetes-apt-keyring.gpg'
    &$executeRemoteCommand "sudo rm -f $kubernetesPublicKeyFilePath" -Retries 2 
    &$executeRemoteCommand "sudo rm -f $kubernetesAptKeyFilePath" -Retries 2 
    &$executeRemoteCommand "sudo curl --retry 3 --retry-all-errors -fsSL https://pkgs.k8s.io/core:/stable:/$pkgShortK8sVersion/deb/Release.key$proxyToAdd -o $kubernetesPublicKeyFilePath" -IgnoreErrors 
    &$executeRemoteCommand "sudo gpg --dearmor -o $kubernetesAptKeyFilePath $kubernetesPublicKeyFilePath" -IgnoreErrors
    &$executeRemoteCommand "echo 'deb [signed-by=$kubernetesAptKeyFilePath] https://pkgs.k8s.io/core:/stable:/$pkgShortK8sVersion/deb/ /' | sudo tee /etc/apt/sources.list.d/kubernetes.list" 
    &$executeRemoteCommand "sudo rm -f $kubernetesPublicKeyFilePath" -IgnoreErrors

    # package location for cri-o
    $crioPublicKeyFilePath = '/tmp/crio.key'
    $crioAptKeyFilePath = '/usr/share/keyrings/cri-o-apt-keyring.gpg'
    &$executeRemoteCommand "sudo rm -f $crioPublicKeyFilePath" -Retries 2 
    &$executeRemoteCommand "sudo rm -f $crioAptKeyFilePath" -Retries 2 
    &$executeRemoteCommand "sudo curl --retry 3 --retry-all-errors -fsSL https://download.opensuse.org/repositories/isv:/cri-o:/stable:/$pkgShortK8sVersion/deb/Release.key$proxyToAdd -o $crioPublicKeyFilePath" -IgnoreErrors
    &$executeRemoteCommand "sudo gpg --dearmor -o $crioAptKeyFilePath $crioPublicKeyFilePath" -IgnoreErrors
    &$executeRemoteCommand "echo 'deb [signed-by=$crioAptKeyFilePath] https://download.opensuse.org/repositories/isv:/cri-o:/stable:/$pkgShortK8sVersion/deb/ /' | sudo tee /etc/apt/sources.list.d/cri-o.list" 
    &$executeRemoteCommand "sudo rm -f $crioPublicKeyFilePath" -IgnoreErrors 

    # update apt information
    &$executeRemoteCommand 'sudo apt-get update' -Retries 2 -RepairCmd 'sudo dpkg --configure -a; sudo apt --fix-broken install'
}

Function Get-KubernetesArtifactsFromInternet {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $UserName = $(throw 'Argument missing: UserName'),
        [string] $UserPwd = '',
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string] $IpAddress = $(throw 'Argument missing: IpAddress'),
        [string] $Proxy = '',
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $K8sVersion = $(throw 'Argument missing: K8sVersion'),
        [string] $TargetPath = $(throw 'Argument missing: TargetPath'),
        [string] $InstalledDistribution = $(throw 'Argument missing: InstalledDistribution')    
    )
    # Copy ZScaler certificate if needed
    Write-Log "Copying ZScaler Root CA certificate to computer with IP '$IpAddress'"
    $zScalerCertificateSourcePath = "$(Get-KubePath)\lib\modules\windows\node\k2s.node.module\linuxnode\setup\certificate\ZScalerRootCA.crt"
    $zScalerCertificateTargetPath = '/tmp/ZScalerRootCA.crt'
    if ([string]::IsNullOrWhiteSpace($UserPwd)) {
        Copy-ToRemoteComputerViaSshKey -Source $zScalerCertificateSourcePath -Target $zScalerCertificateTargetPath -UserName $UserName -IpAddress $IpAddress
    }
    else {
        Copy-ToRemoteComputerViaUserAndPwd -Source $zScalerCertificateSourcePath -Target $zScalerCertificateTargetPath -UserName $UserName -UserPwd $UserPwd -IpAddress $IpAddress
    }

    # Copy and execute the shell script
    Write-Log "Downloading Kubernetes artifacts for $InstalledDistribution"
    $scriptSourcePath ="$(Get-LinuxScriptPath -InstalledDistribution $InstalledDistribution)\download-k8s-packages.sh"
    
    Invoke-RemoteScript -LocalScriptPath $scriptSourcePath `
                        -UserName $UserName `
                        -IpAddress $IpAddress `
                        -UserPwd $UserPwd `
                        -Arguments @($TargetPath, $K8sVersion, $Proxy) `
                        -CleanupAfterExecution `
                        -Retries 2
    
    Write-Log 'Kubernetes artifacts downloaded successfully'
}

Function Add-KubernetesArtifactsToRemoteComputer {
    Param(
        [string] $UserName = $(throw 'Argument missing: UserName'),
        [string] $IpAddress = $(throw 'Argument missing: IpAddress'),
        [string] $Proxy = '',
        [string] $SourcePath = $(throw 'Argument missing: SourcePath'),
        [string] $TargetPath = $(throw 'Argument missing: TargetPath'),
        [string] $InstalledDistribution = $(throw 'Argument missing: InstalledDistribution'),
        [string] $Architecture = 'amd64',
        [string] $ControlPlaneArchitecture = 'amd64',
        [switch] $UseNodePackageArtifacts = $false
    )

    #binPath\linuxnode\packages\debian12\ kubernetes
    $debPackagesSourcePath = "$SourcePath\$kubernetesDebPackagesDirectory"
    
    $packageCacheExists = Test-Path -Path $debPackagesSourcePath
    if ($packageCacheExists -and (Test-DebPackageArchitecture -SourcePath $debPackagesSourcePath -Architecture $Architecture)) {
        Copy-DebPackagesFromWindowsHostToRemoteComputer -UserName $UserName -IpAddress $IpAddress -SourcePath $debPackagesSourcePath -TargetPath $TargetPath
        return
    }
    if ($UseNodePackageArtifacts) {
        throw "[NodeAdd] Node package Kubernetes artifacts are missing or do not match worker architecture '$Architecture'"
    }
    if ($packageCacheExists) {
        Write-Log "[NodeAdd] Ignoring Kubernetes package cache that does not match worker architecture '$Architecture'."
    }
    if ($Architecture -ne $ControlPlaneArchitecture) {
        Write-Log "[NodeAdd] Worker architecture '$Architecture' differs from control-plane architecture '$ControlPlaneArchitecture'; downloading Kubernetes packages for the worker."
    }
    Get-KubernetesArtifactsFromInternet -UserName $UserName -IpAddress $IpAddress -Proxy $Proxy -K8sVersion $kubernetesVersion -TargetPath $TargetPath -InstalledDistribution $InstalledDistribution
}

Function Add-BuildahArtifactsToRemoteComputer {
    Param(
        [string] $UserName = $(throw 'Argument missing: UserName'),
        [string] $IpAddress = $(throw 'Argument missing: IpAddress'),
        [string] $SourcePath = $(throw 'Argument missing: SourcePath'),
        [string] $TargetPath = $(throw 'Argument missing: TargetPath'),
        [string] $InstalledDistribution = $(throw 'Argument missing: InstalledDistribution'),
        [string] $Architecture = 'amd64',
        [string] $ControlPlaneArchitecture = 'amd64',
        [switch] $UseNodePackageArtifacts = $false
    )

    $debPackagesSourcePath = "$SourcePath\$buildahDebPackagesDirectory"
    
    $packageCacheExists = Test-Path -Path $debPackagesSourcePath
    if ($packageCacheExists -and (Test-DebPackageArchitecture -SourcePath $debPackagesSourcePath -Architecture $Architecture)) {
        Copy-DebPackagesFromWindowsHostToRemoteComputer -UserName $UserName -IpAddress $IpAddress -SourcePath $debPackagesSourcePath -TargetPath $TargetPath
        return
    }
    if ($UseNodePackageArtifacts) {
        throw "[NodeAdd] Node package Buildah artifacts are missing or do not match worker architecture '$Architecture'"
    }
    if ($packageCacheExists) {
        Write-Log "[NodeAdd] Ignoring Buildah package cache that does not match worker architecture '$Architecture'."
    }
    if ($Architecture -ne $ControlPlaneArchitecture) {
        Write-Log "[NodeAdd] Worker architecture '$Architecture' differs from control-plane architecture '$ControlPlaneArchitecture'; downloading buildah packages for the worker."
    }
    Get-BuildahDebPackagesFromInternet -UserName $userName -IpAddress $IpAddress -TargetPath $TargetPath -InstalledDistribution $InstalledDistribution
}

Function Test-DebPackageArchitecture {
    param (
        [string] $SourcePath = $(throw 'Argument missing: SourcePath'),
        [string] $Architecture = $(throw 'Argument missing: Architecture')
    )
    $debPackages = @(Get-ChildItem -LiteralPath $SourcePath -Filter '*.deb' -File -ErrorAction SilentlyContinue)
    if ($debPackages.Count -eq 0) {
        return $false
    }

    $architecturePattern = "_(all|$([regex]::Escape($Architecture)))\.deb$"
    $incompatiblePackages = @($debPackages | Where-Object { $_.Name -notmatch $architecturePattern })
    if ($incompatiblePackages.Count -gt 0) {
        Write-Log "[NodeAdd] Package cache '$SourcePath' contains packages incompatible with '$Architecture': $($incompatiblePackages.Name -join ', ')"
        return $false
    }
    return $true
}

Function Get-OfflineK2sDebPackagesPath {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $UserName = $(throw 'Argument missing: UserName')
    )
    return "/home/$UserName/$offlineK2sDebPackagesDirectory"
}

Function Get-KubernetesDebPackagesPath {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $UserName = $(throw 'Argument missing: UserName')
    )
    $basePath = Get-OfflineK2sDebPackagesPath -UserName $UserName
    return "$basePath/$kubernetesDebPackagesDirectory"
}

Function Get-BuildahDebPackagesPath {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $UserName = $(throw 'Argument missing: UserName')
    )
    $basePath = Get-OfflineK2sDebPackagesPath -UserName $UserName
    return "$basePath/$buildahDebPackagesDirectory"
}

Function Get-ContainerdArtifactsPath {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $UserName = $(throw 'Argument missing: UserName')
    )
    $basePath = Get-OfflineK2sDebPackagesPath -UserName $UserName
    return "$basePath/$containerdArtifactsDirectory"
}

Function Get-InstalledDistribution {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = '',
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress')
    )

    $remoteUser = "$UserName@$IpAddress"

    $executeRemoteCommand = { 
        param(
            $Command = $(throw 'Argument missing: Command'), 
            [switch]$IgnoreErrors = $false, [string]$RepairCmd = $null, [uint16]$Retries = 0
        )
        if ([string]::IsNullOrWhiteSpace($UserPwd)) {
            $commandOutput = (Invoke-CmdOnVmViaSSHKey -CmdToExecute $Command -UserName $UserName -IpAddress $IpAddress -Retries $Retries -RepairCmd $RepairCmd -IgnoreErrors:$IgnoreErrors).Output
        }
        else {
            $commandOutput = (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $Command -RemoteUser "$remoteUser" -RemoteUserPwd "$UserPwd" -Retries $Retries -RepairCmd $RepairCmd -IgnoreErrors:$IgnoreErrors).Output
        }

        return $commandOutput
    }

    $distributionName = &$executeRemoteCommand -Command "lsb_release -i | cut -d ':' -f 2 | tr -d '[:blank:]'"
    if ([string]::IsNullOrWhiteSpace($distributionName)) {
        throw "Cannot get the distribution name from the computer with IP '$IpAddress'"
    }
    $distributionReleaseNumber = &$executeRemoteCommand -Command "lsb_release -r | cut -d ':' -f 2 | tr -d '[:blank:]'"
    if ([string]::IsNullOrWhiteSpace($distributionReleaseNumber)) {
        throw "Cannot get the distribution release number from the computer with IP '$IpAddress'"
    }
    
    $installedDistribution = "$distributionName$distributionReleaseNumber".ToLower()

    return $installedDistribution
}

Function Get-RemoteArchitecture {
    <#
    .SYNOPSIS
        Detects the CPU architecture of a remote Linux computer via SSH, normalized to
        Go-style names (amd64/arm64), matching the normalization already used for the
        control-plane in install-cli-tools.sh.
    #>
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress')
    )

    $unameResult = Invoke-CmdOnVmViaSSHKey -CmdToExecute 'uname -m' -UserName $UserName -IpAddress $IpAddress
    if (!$unameResult.Success) {
        throw "Cannot get the CPU architecture from the computer with IP '$IpAddress': $($unameResult.Output)"
    }
    $unameOutput = $unameResult.Output
    if ([string]::IsNullOrWhiteSpace($unameOutput)) {
        throw "Cannot get the CPU architecture from the computer with IP '$IpAddress'"
    }
    $arch = ([string]$unameOutput).Trim()

    switch ($arch) {
        'x86_64' { return 'amd64' }
        'aarch64' { return 'arm64' }
        default { return $arch }
    }
}



Function Copy-DebPackagesFromControlPlaneToWindowsHost {
    param (
        [string] $TargetPath = $(throw 'Argument missing: TargetPath')
    )
    $windowsHostTargetPath = $TargetPath

    if (Test-Path -Path $windowsHostTargetPath) {
        Write-Log "The path '$windowsHostTargetPath' with deb packages from the control plane already exists --> its content will not be overwritten"
    }
    else {
        $kubenodeSourcePath = Get-OfflineK2sDebPackagesPath -UserName $controlPlaneUserName
        Write-Log "Checking the existence of path '$kubenodeSourcePath' in the control plane node"
        $sourcePathExistenceCheckOutput = (Invoke-CmdOnVmViaSSHKey -CmdToExecute "ls $kubenodeSourcePath" -UserName $controlPlaneUserName -IpAddress $controlPlaneIpAddress -IgnoreErrors).Output
        
        if ($sourcePathExistenceCheckOutput.Contains('No such file or directory')) {
            Write-Log "The path '$kubenodeSourcePath' does not exist in control plane node --> no deb packages will be copied to the Windows host."
        }
        else {
            Write-Log "Deb packages will be copied from the control plane node ('$kubenodeSourcePath') to the Windows host ('$windowsHostTargetPath')"
            New-Item -Path $windowsHostTargetPath -ItemType Directory -Force -ErrorAction Stop | Out-Null

            Copy-FromRemoteComputerViaSSHKey -Source "$kubenodeSourcePath/*" -Target $windowsHostTargetPath -UserName $controlPlaneUserName -IpAddress $controlPlaneIpAddress
        }
    }
}


Function Copy-DebPackagesFromWindowsHostToRemoteComputer {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $UserName = $(throw 'Argument missing: UserName'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string] $IpAddress = $(throw 'Argument missing: IpAddress'),
        [string] $SourcePath = $(throw 'Argument missing: SourcePath'), 
        [string] $TargetPath = $(throw 'Argument missing: TargetPath')
    )

    if (!(Test-Path -Path $SourcePath)) {
        throw "The path '$SourcePath' does not exist."
    } 

    (Invoke-CmdOnVmViaSSHKey -CmdToExecute 'sudo rm -f /tmp/*.deb' -UserName $UserName -IpAddress $IpAddress).Output | Write-Log
    (Invoke-CmdOnVmViaSSHKey -CmdToExecute "[ -d $TargetPath ] && rm -rf $TargetPath; mkdir -p $TargetPath" -UserName $UserName -IpAddress $IpAddress).Output | Write-Log

    $allPackageFiles = $(Get-Item -Path "$SourcePath\*.deb" | Select-Object -ExpandProperty 'FullName')
    $allPackageFiles | ForEach-Object { Copy-ToRemoteComputerViaSshKey -Source "$_" -Target '/tmp' -UserName $UserName -IpAddress $IpAddress }
    
    (Invoke-CmdOnVmViaSSHKey -CmdToExecute "cd /tmp; sudo find -name \`"*.deb\`" -exec sudo mv {} $TargetPath ';'" -UserName $UserName -IpAddress $IpAddress).Output | Write-Log
}

Function Install-KubernetesArtifacts {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $UserName = $(throw 'Argument missing: UserName'),
        [string] $UserPwd = '',
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string] $IpAddress = $(throw 'Argument missing: IpAddress'),
        [string] $Proxy = '',
        [string] $SourcePath = $(throw 'Argument missing: SourcePath'),
        [string] $InstalledDistribution = 'debian13'
    )

    $token = Get-RegistryToken
    $isWsl = if (Get-ConfigWslFlag) { 'true' } else { 'false' }
    $noProxy = Get-KubenodeNoProxy

    Write-Log "[InstallK8s] Installing Kubernetes artifacts on '$IpAddress' from '$SourcePath'"
    Write-Log "[InstallK8s] WSL support: $isWsl"

    $scriptSourcePath = "$(Get-LinuxScriptPath -InstalledDistribution $InstalledDistribution)\install-k8s-packages.sh"

    Invoke-RemoteScript -LocalScriptPath $scriptSourcePath `
                        -UserName $UserName `
                        -IpAddress $IpAddress `
                        -UserPwd $UserPwd `
                        -Arguments @($SourcePath, $Proxy, $token, $isWsl, $noProxy, 'false') `
                        -SecretArgumentIndex 2 `
                        -CleanupAfterExecution `
                        -Retries 2

    Write-Log '[InstallK8s] Kubernetes artifacts installation completed'
}

Function Copy-KubernetesImagesFromControlPlaneNodeToWindowsHost {
    param (
        [string] $TargetPath = $(throw 'Argument missing: TargetPath'),
        [string] $K8sVersion = $kubernetesVersion
    )

    if ([string]::IsNullOrWhiteSpace($K8sVersion)) {
        throw 'K8sVersion is required but was not provided and $kubernetesVersion is not set.'
    }

    $executeRemoteCommand = { 
        param(
            [string] $Command = $(throw 'Argument missing: Command'), 
            [switch] $ReturnCommandOutput = $false,
            [switch] $IgnoreErrors = $false, 
            [string] $RepairCmd = $null, 
            [uint16] $Retries = 0
        )
        $commandOutput = (Invoke-CmdOnVmViaSSHKey -CmdToExecute $Command -UserName $controlPlaneUserName -IpAddress $controlPlaneIpAddress -RepairCmd $RepairCmd -Retries $Retries -IgnoreErrors:$IgnoreErrors)

        if ($ReturnCommandOutput) {
            return $commandOutput
        }
        else {
            $commandOutput.Output | Write-Log
        }
    }
  
    $imagesPath = $TargetPath

    if (Test-Path -Path $imagesPath) {
        Write-Log "The path '$imagesPath' with container images already exists --> its content will not be overwritten"
    }
    else {
        New-Item -Path $imagesPath -ItemType Directory -Force -ErrorAction Stop | Out-Null
        
        $kubeadmImagesCmd = "sudo kubeadm config images list --kubernetes-version $K8sVersion | grep -E '^[^[:space:]]+/[^[:space:]]+:[^[:space:]]+$'"
        $cmdExecutionResult = $(&$executeRemoteCommand -Command $kubeadmImagesCmd -ReturnCommandOutput)

        if (!$cmdExecutionResult.Success) {
            throw "Could not retrieve kubeadm image list for Kubernetes version '$K8sVersion' from control plane"
        }
        $imageRefsToExport = @($cmdExecutionResult.Output | ForEach-Object { $_.Trim() } | Where-Object { ![string]::IsNullOrWhiteSpace($_) })

        $retrieveAdditionalImagesCmd = 'sudo crictl images | grep -e "docker.io/flannel" | grep -v "\<none\>" | awk ''{ print $1":"$2 }'''
        $additionalImagesResult = $(&$executeRemoteCommand -Command $retrieveAdditionalImagesCmd -ReturnCommandOutput -IgnoreErrors)
        if ($additionalImagesResult.Success) {
            $imageRefsToExport += @($additionalImagesResult.Output | ForEach-Object { $_.Trim() } | Where-Object { ![string]::IsNullOrWhiteSpace($_) })
        }

        $imageRefsToExport = @($imageRefsToExport | Select-Object -Unique)
        Write-Host $imageRefsToExport
        
        if (@($imageRefsToExport).Count -eq 0) {
            throw "No kubeadm or flannel images could be found in the control plane."
        }

        # On a CRI-O cluster a failed export is only written to the log, as it always was.
        $failOnExportError = (Get-ConfigLinuxContainerRuntime) -eq 'containerd'
        try {
            foreach ($imageFullName in $imageRefsToExport) {
                $finalExportPath = "$imagesPath/$($imageFullName.Replace('/','_').Replace(':', '__')).tar"

                $targetFilePath = "/tmp/$($imageFullName.Replace('/','_').Replace(':', '__')).tar"
                $exportResult = &$executeRemoteCommand (Get-LinuxContainerRuntimeImageExportCommand -Image $imageFullName -ArchivePath $targetFilePath) -ReturnCommandOutput
                Assert-ProvisioningCommandResult -Result $exportResult -RemoteUser "$controlPlaneUserName@$controlPlaneIpAddress" -IgnoreErrors:(!$failOnExportError)
                Copy-FromRemoteComputerViaSSHKey -Source $targetFilePath -Target $finalExportPath -UserName $controlPlaneUserName -IpAddress $controlPlaneIpAddress

                &$executeRemoteCommand "sudo rm -f ${targetFilePath}"
            }
        }
        catch {
            if ($failOnExportError) {
                # the next run would take an incomplete directory for all images of the control plane
                Remove-Item -Path $imagesPath -Recurse -Force -ErrorAction SilentlyContinue
            }
            throw
        }
    }
}

Function Copy-KubernetesImagesFromControlPlaneToRemoteComputer {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $UserName = $(throw 'Argument missing: UserName'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string] $IpAddress = $(throw 'Argument missing: IpAddress'),
        [string] $Architecture = 'amd64',
        [string] $ControlPlaneArchitecture = 'amd64',
        [switch] $UseNodePackageArtifacts = $false
    )

    $executeRemoteCommandOnRemoteComputer = {
        param(
            $command = $(throw 'Argument missing: Command'),
            [switch]$IgnoreErrors = $false, [string]$RepairCmd = $null, [uint16]$Retries = 0
        )
        (Invoke-CmdOnVmViaSSHKey -CmdToExecute $command -UserName $UserName -IpAddress $IpAddress -Retries $Retries -RepairCmd $RepairCmd -IgnoreErrors:$IgnoreErrors).Output | Write-Log
    }

    # the images go into the store of the container runtime that the cluster uses
    $importImageArchiveCmd = Get-LinuxContainerRuntimeImageImportCommand -ArchivePath '/tmp/import.tar'
    # On a CRI-O cluster a failed import is only written to the log, as it always was. On a containerd
    # cluster it stops the node from being added: without one of these images it does not become ready offline.
    $failOnImportError = (Get-ConfigLinuxContainerRuntime) -eq 'containerd'

    $imagesPath = Get-DirectoryOfKubenodeImagesOnWindowsHost -Architecture $Architecture
    if ($UseNodePackageArtifacts) {
        $imageArchives = @(Get-ChildItem -LiteralPath $imagesPath -Filter '*.tar' -File -ErrorAction SilentlyContinue)
        if ($imageArchives.Count -eq 0) {
            throw "[NodeAdd] Explicit node package contains no usable images for architecture '$Architecture' in '$imagesPath'."
        }

        Write-Log "[NodeAdd] Importing bundled container images for architecture '$Architecture' from '$imagesPath'"
        foreach ($imageArchive in $imageArchives) {
            Copy-ToRemoteComputerViaSshKey -Source $imageArchive.FullName -Target '/tmp/import.tar' -UserName $UserName -IpAddress $IpAddress
            $importResult = Invoke-CmdOnVmViaSSHKey -CmdToExecute $importImageArchiveCmd -UserName $UserName -IpAddress $IpAddress
            &$executeRemoteCommandOnRemoteComputer 'cd /tmp && sudo rm -rf import.tar'
            Assert-ProvisioningCommandResult -Result $importResult -RemoteUser "$UserName@$IpAddress" -IgnoreErrors:(!$failOnImportError)
        }
        return
    }

    if ($Architecture -ne $ControlPlaneArchitecture) {
        $remoteUser = "$UserName@$IpAddress"
        $criSocket = Get-LinuxContainerRuntimeCriSocket
        Write-Log "[NodeAdd] Worker architecture '$Architecture' differs from control-plane architecture '$ControlPlaneArchitecture'; pulling compatible Kubernetes and flannel images on the worker."
        $kubernetesImageResult = Invoke-CmdOnVmViaSSHKey -CmdToExecute "sudo kubeadm config images pull --cri-socket $criSocket --kubernetes-version $kubernetesVersion" -UserName $UserName -IpAddress $IpAddress
        Assert-ProvisioningCommandResult -Result $kubernetesImageResult -RemoteUser $remoteUser
        foreach ($image in @('docker.io/flannel/flannel-cni-plugin:v1.10.0-flannel1', 'docker.io/flannel/flannel:v0.28.11')) {
            $flannelImageResult = Invoke-CmdOnVmViaSSHKey -CmdToExecute "sudo crictl --runtime-endpoint $criSocket pull $image" -UserName $UserName -IpAddress $IpAddress
            Assert-ProvisioningCommandResult -Result $flannelImageResult -RemoteUser $remoteUser
        }
        return
    }

    Write-Log 'Copy container images from the control plane node to the Windows host' 
    Copy-KubernetesImagesFromControlPlaneNodeToWindowsHost -TargetPath $imagesPath

    if (Test-Path -Path $imagesPath) {
        Write-Log "Copy container images from Windows host to the computer with IP address '$IpAddress'"
        Get-Item -path "$imagesPath\*.tar" | Select-Object -ExpandProperty 'FullName' | ForEach-Object {
            Copy-ToRemoteComputerViaSshKey -Source $_ -Target '/tmp/import.tar' -UserName $UserName -IpAddress $IpAddress
            $importResult = Invoke-CmdOnVmViaSSHKey -CmdToExecute $importImageArchiveCmd -UserName $UserName -IpAddress $IpAddress
            &$executeRemoteCommandOnRemoteComputer 'cd /tmp && sudo rm -rf import.tar'
            Assert-ProvisioningCommandResult -Result $importResult -RemoteUser "$UserName@$IpAddress" -IgnoreErrors:(!$failOnImportError)
        }
    }
    else {
        Write-Log "The path '$imagesPath' with container images from the control plane does not exist --> no offline installation possible."
    }
}

Function Remove-KubernetesArtifacts {
    param (
        [string] $UserName = $(throw 'Argument missing: UserName'),
        [string] $IpAddress = $(throw 'Argument missing: IpAddress')
    )

    $executeRemoteCommand = {
        param(
            $command = $(throw 'Argument missing: Command'),
            [switch]$IgnoreErrors = $false, [string]$RepairCmd = $null, [uint16]$Retries = 0
        )
        (Invoke-CmdOnVmViaSSHKey -CmdToExecute $command -UserName $UserName -IpAddress $IpAddress -Retries $Retries -RepairCmd $RepairCmd -IgnoreErrors:$IgnoreErrors).Output | Write-Log
    }

    &$executeRemoteCommand 'sudo systemctl stop kubelet'
    &$executeRemoteCommand 'sudo systemctl disable kubelet'

    &$executeRemoteCommand 'sudo systemctl stop crio'
    &$executeRemoteCommand 'sudo systemctl disable crio'

    # only the containerd that K2s installed is removed; one that came with the machine stays
    $containerdProbeResult = Invoke-CmdOnVmViaSSHKey -CmdToExecute (Get-ContainerdOwnershipProbeCommand) -UserName $UserName -IpAddress $IpAddress -IgnoreErrors
    if ($containerdProbeResult.Success) {
        foreach ($containerdRemovalCommand in (Get-ContainerdRemovalCommands)) {
            &$executeRemoteCommand $containerdRemovalCommand
        }
    }

    &$executeRemoteCommand 'sudo systemctl daemon-reload'

    &$executeRemoteCommand 'sudo DEBIAN_FRONTEND=noninteractive dpkg -P kubeadm' 
    &$executeRemoteCommand 'sudo DEBIAN_FRONTEND=noninteractive dpkg -P kubectl' 
    &$executeRemoteCommand 'sudo DEBIAN_FRONTEND=noninteractive dpkg -P kubelet' 
    &$executeRemoteCommand 'sudo DEBIAN_FRONTEND=noninteractive dpkg -P cri-tools' 

    &$executeRemoteCommand 'sudo rm -f /etc/containers/registries.conf'
    &$executeRemoteCommand 'sudo sh -c ''for f in /etc/containers/registries.conf.d/*.conf; do [ -f "$f" ] || continue; if grep -q "^[[:space:]]*\[\[registry\.mirror\]\]" "$f"; then rm -f "$f"; fi; done'''
    &$executeRemoteCommand 'sudo rm -f /etc/cni/net.d/100-crio-bridge.conf'
    &$executeRemoteCommand 'sudo rm -drf /root/.config/containers'
    &$executeRemoteCommand 'sudo rm -drf /etc/systemd/system/crio.service.d'
    &$executeRemoteCommand 'sudo rm -f /etc/crictl.yaml'

    &$executeRemoteCommand "sudo rm -f $crioAptKeyFilePath"
    &$executeRemoteCommand 'sudo rm -f /etc/apt/sources.list.d/cri-o.list'

    &$executeRemoteCommand "sudo rm -f $kubernetesAptKeyFilePath"
    &$executeRemoteCommand 'sudo rm -f /etc/apt/sources.list.d/kubernetes.list'

    &$executeRemoteCommand 'sudo rm -drf /etc/kubernetes'
    &$executeRemoteCommand 'sudo rm -drf /etc/crio'

    &$executeRemoteCommand 'sudo rm -fr /var/lib/crio/*'

    &$executeRemoteCommand 'sudo rm -f /etc/sysctl.d/k8s.conf'
    &$executeRemoteCommand 'sudo rm -f /etc/modules-load.d/k8s.conf'
    &$executeRemoteCommand 'sudo sysctl --system'
    &$executeRemoteCommand 'sudo rm -f /etc/apt/apt.conf.d/95k2s-proxy'

    &$executeRemoteCommand 'sudo DEBIAN_FRONTEND=noninteractive dpkg -P cri-o' 
    &$executeRemoteCommand 'sudo DEBIAN_FRONTEND=noninteractive dpkg -P buildah' 

    &$executeRemoteCommand 'sudo DEBIAN_FRONTEND=noninteractive apt-get --fix-broken install -y'
}

Function Get-BuildahDebPackagesFromInternet {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = '',
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress'),
        [string]$Proxy = '',
        [string]$TargetPath = $(throw 'Argument missing: TargetPath'),
        [string]$InstalledDistribution = 'debian13'
    )

    Write-Log '[BuildahPkg] Downloading buildah packages'

    $scriptSourcePath = "$(Get-LinuxScriptPath -InstalledDistribution $InstalledDistribution)\download-buildah-packages.sh"

    Invoke-RemoteScript -LocalScriptPath $scriptSourcePath `
                        -UserName $UserName `
                        -IpAddress $IpAddress `
                        -UserPwd $UserPwd `
                        -Arguments @($TargetPath, $Proxy) `
                        -CleanupAfterExecution `
                        -Retries 2

    Write-Log '[BuildahPkg] Finished downloading buildah packages'
}

Function Install-BuildahDebPackages {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = '',
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress'),
        [string]$SourcePath = $(throw 'Argument missing: SourcePath'),
        [string]$InstalledDistribution = 'debian13'
    )

    Write-Log '[BuildahInstall] Installing buildah packages'

    $scriptSourcePath = "$(Get-LinuxScriptPath -InstalledDistribution $InstalledDistribution)\install-buildah-packages.sh"

    Invoke-RemoteScript -LocalScriptPath $scriptSourcePath `
                        -UserName $UserName `
                        -IpAddress $IpAddress `
                        -UserPwd $UserPwd `
                        -Arguments @($SourcePath) `
                        -CleanupAfterExecution `
                        -Retries 2

    Write-Log '[BuildahInstall] Finished installing buildah packages'
}

<#
.SYNOPSIS
Downloads the upstream containerd runtime artifacts (containerd, runc, nerdctl, BuildKit) on a Linux node.
.PARAMETER TargetPath
Directory on the node receiving the artifacts and their checksum file.
#>
Function Get-ContainerdArtifactsFromInternet {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = '',
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress'),
        [string]$Proxy = '',
        [string]$TargetPath = $(throw 'Argument missing: TargetPath'),
        [string]$InstalledDistribution = 'debian13'
    )

    Write-Log '[ContainerdArtifacts] Downloading containerd runtime artifacts'

    $scriptSourcePath = "$(Get-LinuxScriptPath -InstalledDistribution $InstalledDistribution)\download-containerd-artifacts.sh"

    Invoke-RemoteScript -LocalScriptPath $scriptSourcePath `
                        -UserName $UserName `
                        -IpAddress $IpAddress `
                        -UserPwd $UserPwd `
                        -Arguments @($TargetPath, $Proxy) `
                        -CleanupAfterExecution `
                        -Retries 2

    Write-Log '[ContainerdArtifacts] Finished downloading containerd runtime artifacts'
}

<#
.SYNOPSIS
Installs the containerd runtime on a Linux node from previously downloaded artifacts.
.DESCRIPTION
The containerd and BuildKit services are installed, but neither enabled nor started.
.PARAMETER SourcePath
Directory on the node holding the artifacts and their checksum file.
#>
Function Install-ContainerdArtifacts {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = '',
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress'),
        [string]$Proxy = '',
        [string]$SourcePath = $(throw 'Argument missing: SourcePath'),
        [string]$InstalledDistribution = 'debian13'
    )

    Write-Log "[ContainerdInstall] Installing the containerd runtime on '$IpAddress' from '$SourcePath'"

    # the registry credential is read by the script on the node, so that it is not logged as an argument
    $noProxy = Get-KubenodeNoProxy
    $scriptSourcePath = "$(Get-LinuxScriptPath -InstalledDistribution $InstalledDistribution)\install-containerd-artifacts.sh"

    Invoke-RemoteScript -LocalScriptPath $scriptSourcePath `
                        -UserName $UserName `
                        -IpAddress $IpAddress `
                        -UserPwd $UserPwd `
                        -Arguments @($SourcePath, $Proxy, $noProxy) `
                        -CleanupAfterExecution `
                        -Retries 2

    Write-Log '[ContainerdInstall] Finished installing the containerd runtime'
}

<#
.SYNOPSIS
Provides the containerd runtime artifacts on a Linux worker node.
.DESCRIPTION
Copies the artifacts cached on the Windows host if they fit the architecture of the node; otherwise
the node downloads them.
.PARAMETER SourcePath
Directory on the Windows host holding the package caches of the node's distribution and architecture.
.PARAMETER TargetPath
Directory on the node receiving the artifacts and their checksum file.
#>
Function Add-ContainerdArtifactsToRemoteComputer {
    Param(
        [string] $UserName = $(throw 'Argument missing: UserName'),
        [string] $IpAddress = $(throw 'Argument missing: IpAddress'),
        [string] $Proxy = '',
        [string] $SourcePath = $(throw 'Argument missing: SourcePath'),
        [string] $TargetPath = $(throw 'Argument missing: TargetPath'),
        [string] $InstalledDistribution = $(throw 'Argument missing: InstalledDistribution'),
        [string] $Architecture = 'amd64',
        [switch] $UseNodePackageArtifacts = $false
    )

    $artifactsSourcePath = "$SourcePath\$containerdArtifactsDirectory"

    $cachedArtifacts = @(Get-ChildItem -LiteralPath $artifactsSourcePath -File -ErrorAction SilentlyContinue)
    $cacheIsComplete = @($cachedArtifacts | Where-Object { $_.Name -eq 'SHA256SUMS' }).Count -eq 1
    $cacheFitsArchitecture = @($cachedArtifacts | Where-Object { $_.Name -like "containerd-*-linux-$Architecture.tar.gz" }).Count -eq 1
    if ($cacheIsComplete -and $cacheFitsArchitecture) {
        Write-Log "[NodeAdd] Copying the containerd artifacts from '$artifactsSourcePath' to node $IpAddress"
        (Invoke-CmdOnVmViaSSHKey -CmdToExecute "sudo rm -rf $TargetPath; sudo mkdir -p $TargetPath; sudo chown $UserName $TargetPath" -UserName $UserName -IpAddress $IpAddress).Output | Write-Log
        $cachedArtifacts | ForEach-Object { Copy-ToRemoteComputerViaSshKey -Source $_.FullName -Target $TargetPath -UserName $UserName -IpAddress $IpAddress }
        return
    }
    if ($UseNodePackageArtifacts) {
        throw "[NodeAdd] Node package containerd artifacts are missing or do not match worker architecture '$Architecture'"
    }
    if ($cachedArtifacts.Count -gt 0) {
        Write-Log "[NodeAdd] Ignoring containerd artifact cache that is incomplete or does not match worker architecture '$Architecture'."
    }
    Get-ContainerdArtifactsFromInternet -UserName $UserName -IpAddress $IpAddress -Proxy $Proxy -TargetPath $TargetPath -InstalledDistribution $InstalledDistribution
}

<#
.SYNOPSIS
Makes a Linux container runtime the only active one on a Linux node.
.DESCRIPTION
A node image carries both runtimes with their services disabled. The runtime selected for the cluster
is enabled here, because kubeadm and crictl need exactly one CRI endpoint on the node.
.PARAMETER Runtime
'containerd' or 'crio'. If omitted, the runtime of the installed cluster.
#>
function Set-LinuxContainerRuntimeOnKubenode {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = '',
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress'),
        [ValidateSet('containerd', 'crio')]
        [string]$Runtime = $(Get-ConfigLinuxContainerRuntime)
    )
    $remoteUser = "$UserName@$IpAddress"
    $serviceName = Get-LinuxContainerRuntimeServiceName -Runtime $Runtime

    Write-Log "[ContainerRuntime] Selecting '$Runtime' as the container runtime of node $IpAddress"

    # the answer is printed, so that a failed connection is not taken for a missing runtime
    $probeResult = Invoke-CmdOnVmWithSSHPwd -Command "systemctl cat $serviceName.service >/dev/null 2>&1 && echo installed || echo missing" -UserName $UserName -IpAddress $IpAddress -UserPwd $UserPwd -IgnoreErrors
    if (!$probeResult.Success) {
        throw "[ContainerRuntime] Node $IpAddress could not be asked for the container runtime '$Runtime'"
    }
    $probeAnswers = @($probeResult.Output) | ForEach-Object { "$_" -split "`r?`n" } | ForEach-Object { $_.Trim() }
    if ($probeAnswers -notcontains 'installed') {
        $otherRuntime = @(Get-SupportedLinuxContainerRuntimes | Where-Object { $_ -ne $Runtime })[0]
        throw "[ContainerRuntime] The container runtime '$Runtime' is not installed on node $IpAddress. If this is the control plane of a new installation, its Linux node image was built by an earlier K2s version and has no '$Runtime': run 'k2s uninstall', then either 'k2s install --force-online-installation' to build a new image or 'k2s install --linux-runtime $otherRuntime'."
    }

    foreach ($command in (Get-LinuxContainerRuntimeSelectionCommands -Runtime $Runtime)) {
        $result = Invoke-CmdOnVmWithSSHPwd -Command $command -UserName $UserName -IpAddress $IpAddress -UserPwd $UserPwd
        Assert-ProvisioningCommandResult -Result $result -RemoteUser $remoteUser
    }

    Write-Log "[ContainerRuntime] '$Runtime' is the active container runtime of node $IpAddress"
}

<#
.SYNOPSIS
Fails if a Linux node has a containerd that K2s did not install.
.DESCRIPTION
To be called for a node of a containerd cluster before anything on the node is changed: K2s installs its
containerd only on a node that has none, because another one, for example as part of Docker, would lose its
configuration and its containers.
#>
function Assert-NoForeignContainerdOnLinuxNode {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress')
    )
    $probeResult = Invoke-CmdOnVmViaSSHKey -CmdToExecute (Get-ContainerdForeignProbeCommand) -UserName $UserName -IpAddress $IpAddress -IgnoreErrors
    if (!$probeResult.Success) {
        throw "[ContainerRuntime] Node $IpAddress could not be checked for a containerd of its own"
    }
    if ("$($probeResult.Output)" -match '\bforeign (\S+)') {
        throw "[ContainerRuntime] Node $IpAddress has a containerd that K2s did not install ('$($Matches[1])'), for example as part of Docker. Remove it from the node, or use a cluster with the CRI-O runtime ('k2s install --linux-runtime crio')."
    }
}

<#
.SYNOPSIS
Stops and disables every container runtime of a Linux node image.
.DESCRIPTION
The image serves both runtimes. Set-LinuxContainerRuntimeOnKubenode enables the one that is selected
for a cluster, so none may start on its own when a node boots from the image.
#>
function Disable-LinuxContainerRuntimesOnKubenode {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = '',
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress')
    )
    $remoteUser = "$UserName@$IpAddress"

    Write-Log '[ContainerRuntime] Disabling the container runtimes of the Linux node image'
    foreach ($runtime in (Get-SupportedLinuxContainerRuntimes)) {
        foreach ($command in (Get-LinuxContainerRuntimeDisableCommands -Runtime $runtime)) {
            $result = Invoke-CmdOnVmWithSSHPwd -Command $command -UserName $UserName -IpAddress $IpAddress -UserPwd $UserPwd
            Assert-ProvisioningCommandResult -Result $result -RemoteUser $remoteUser
        }
    }
}

function Assert-ProvisioningCommandResult {
    param (
        [pscustomobject]$Result,
        [string]$RemoteUser,
        [switch]$IgnoreErrors
    )

    $Result.Output | Write-Log
    if (!$Result.Success -and !$IgnoreErrors) {
        throw "[Provision] Remote provisioning command failed on '$RemoteUser'. See command output above."
    }
}

<#
.SYNOPSIS
Returns the shell commands that configure CRI-O to keep its image store after an unclean shutdown.
.DESCRIPTION
CRI-O's internal repair wipes the whole storage directory (images included) when the storage check
or repair fails after an unclean shutdown. On offline nodes this removes the control plane images.
The commands disable the internal repair and install a systemd ExecStartPre hook that runs
'crio check --quick --repair --force' (never --wipe) only after an unclean shutdown. The hook always exits 0.
#>
function Get-CrioOfflineImageRetentionCommands {
    $precheckScript = @'
#!/bin/sh
# K2s: repair CRI-O storage after an unclean shutdown without wiping images
if [ ! -e /var/lib/crio/clean.shutdown ] && [ -e /var/lib/crio/clean.shutdown.supported ]; then
    crio check --quick --repair --force || echo "k2s-crio-precheck: crio check exited with $?, continuing without wipe"
fi
exit 0
'@
    $crioDropIn = @'
[crio]
internal_repair = false
'@
    $systemdDropIn = @'
[Service]
ExecStartPre=/usr/local/sbin/k2s-crio-precheck
'@
    $toBase64 = { param($text) [Convert]::ToBase64String([System.Text.Encoding]::UTF8.GetBytes(($text -replace "`r`n", "`n"))) }

    return @(
        "echo '$(& $toBase64 $precheckScript)' | base64 -d | sudo tee /usr/local/sbin/k2s-crio-precheck > /dev/null",
        'sudo chmod 755 /usr/local/sbin/k2s-crio-precheck',
        'sudo mkdir -p /etc/crio/crio.conf.d /etc/systemd/system/crio.service.d',
        "echo '$(& $toBase64 $crioDropIn)' | base64 -d | sudo tee /etc/crio/crio.conf.d/99-k2s-image-retention.conf > /dev/null",
        "echo '$(& $toBase64 $systemdDropIn)' | base64 -d | sudo tee /etc/systemd/system/crio.service.d/99-k2s-image-retention.conf > /dev/null",
        'sudo systemctl daemon-reload'
    )
}

<#
.SYNOPSIS
Configures CRI-O on a Linux node to keep its image store after an unclean shutdown.
.PARAMETER ExecuteRemoteCommand
Script block that runs one shell command on the node (first positional argument = command).
#>
function Set-CrioOfflineImageRetention {
    param (
        [Parameter(Mandatory = $true)]
        [scriptblock] $ExecuteRemoteCommand
    )
    Write-Log '[CrioRetention] Disabling CRI-O internal repair and installing pre-start storage check'
    foreach ($command in (Get-CrioOfflineImageRetentionCommands)) {
        & $ExecuteRemoteCommand $command
    }
}

# Returns the image reference with the highest version tag per repository, e.g. kube-apiserver:v1.37.4 over v1.36.4.
function Select-NewestImageRefs {
    param (
        [string[]] $ImageRefs
    )
    $versionKey = {
        param([string] $tag)
        $numbers = @(if ($tag -match '^v?(\d+(?:\.\d+)*)') { @($Matches[1].Split('.') | ForEach-Object { [long]$_ }) } else { @() })
        while ($numbers.Count -lt 4) { $numbers += 0 }
        ($numbers[0..3] | ForEach-Object { $_.ToString('D10') }) -join '.'
    }
    $ImageRefs | Group-Object { $_.Substring(0, $_.LastIndexOf(':')) } | ForEach-Object {
        $_.Group | Sort-Object -Property @{ Expression = { & $versionKey $_.Substring($_.LastIndexOf(':') + 1) } }, @{ Expression = { $_ } } | Select-Object -Last 1
    }
}

<#
.SYNOPSIS
Exports the K2s system images (control plane, flannel, clusterip-webhook) present on the control plane node as OCI archives to the Windows host.
.DESCRIPTION
Image references are read from the node (crictl images), not hardcoded. All cached tags are kept so images referenced
by the active cluster configuration remain recoverable. Only archives that are missing are written; other system
archives are removed so the folder matches the images present on the node.
.PARAMETER TargetPath
The folder on the Windows host receiving the archives (normally bin\linuxnode\images).
#>
function Export-SystemImageArchivesToWindowsHost {
    param (
        [string] $TargetPath = $(throw 'Argument missing: TargetPath')
    )

    # no double quotes: Windows PowerShell drops them when passing the command to ssh.exe
    $listCmd = 'sudo crictl images | grep -E ''registry.k8s.io/|docker.io/flannel|clusterip-webhook'' | grep -v ''<none>'' | awk -v OFS=: ''{ print $1, $2 }'''
    $listResult = Invoke-CmdOnVmViaSSHKey -CmdToExecute $listCmd -UserName $controlPlaneUserName -IpAddress $controlPlaneIpAddress
    if (!$listResult.Success) {
        throw '[ImageArchive] Could not list system images on the control plane node'
    }
    $imageRefs = @($listResult.Output | ForEach-Object { "$_".Trim() } | Where-Object { $_ -match '^[^\s]+/[^\s]+:[^\s]+$' } | Select-Object -Unique)
    if ($imageRefs.Count -eq 0) {
        throw '[ImageArchive] No system images found on the control plane node'
    }

    if (!(Test-Path -Path $TargetPath)) {
        New-Item -Path $TargetPath -ItemType Directory -Force -ErrorAction Stop | Out-Null
    }

    $expectedFiles = @{}
    foreach ($imageRef in $imageRefs) {
        $fileName = "$($imageRef.Replace('/','_').Replace(':', '__')).tar"
        $expectedFiles[$fileName] = $true
        $finalPath = Join-Path $TargetPath $fileName
        if (Test-Path -Path $finalPath) {
            Write-Log "[ImageArchive] Archive for '$imageRef' already present"
            continue
        }
        $remotePath = "/tmp/$fileName"
        $partialPath = "$finalPath.partial"
        Write-Log "[ImageArchive] Exporting '$imageRef'"
        $pushResult = Invoke-CmdOnVmViaSSHKey -CmdToExecute (Get-LinuxContainerRuntimeImageExportCommand -Image $imageRef -ArchivePath $remotePath) -UserName $controlPlaneUserName -IpAddress $controlPlaneIpAddress
        $pushResult.Output | Write-Log
        if (!$pushResult.Success) {
            throw "[ImageArchive] Could not export '$imageRef' on the control plane node"
        }
        # publish only complete archives; an existing final archive is never re-exported
        Remove-Item -Path $partialPath -Force -ErrorAction SilentlyContinue
        Copy-FromRemoteComputerViaSSHKey -Source $remotePath -Target $partialPath -UserName $controlPlaneUserName -IpAddress $controlPlaneIpAddress
        Move-Item -Path $partialPath -Destination $finalPath -Force
        (Invoke-CmdOnVmViaSSHKey -CmdToExecute "sudo rm -f $remotePath" -UserName $controlPlaneUserName -IpAddress $controlPlaneIpAddress -IgnoreErrors).Output | Write-Log
    }

    $systemArchivePattern = '^(registry\.k8s\.io_|docker\.io_flannel|.*clusterip-webhook)'
    Get-ChildItem -Path $TargetPath -Filter '*.tar' -File | Where-Object { !$expectedFiles.ContainsKey($_.Name) } | ForEach-Object {
        if ($_.Name -notmatch $systemArchivePattern) {
            Write-Log "[ImageArchive] Keeping non-system archive '$($_.Name)'"
            return
        }
        Write-Log "[ImageArchive] Removing stale system archive '$($_.Name)'"
        Remove-Item -Path $_.FullName -Force
    }
}

<#
.SYNOPSIS
Installs tools into the VM.
.DESCRIPTION
Installs the following tool:
- buildah (container image creation tool)
.PARAMETER UserName
The user name to log in into the VM.
.PARAMETER UserPwd
The password to use to log in into the VM.
.PARAMETER IpAddress
The IP address of the VM.
.PARAMETER Proxy
The proxy to use.
#>
Function Install-Tools {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = $(throw 'Argument missing: UserPwd'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress'),
        [string] $Proxy = ''
    )
    $remoteUser = "$UserName@$IpAddress"
    $remoteUserPwd = $UserPwd

    $executeRemoteCommand = { 
        param(
            $Command = $(throw 'Argument missing: Command'), 
            [switch]$IgnoreErrors = $false, [string]$RepairCmd = $null, [uint16]$Retries = 0
        )
        $result = Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $Command -RemoteUser $remoteUser -RemoteUserPwd $remoteUserPwd -IgnoreErrors:$IgnoreErrors -RepairCmd $RepairCmd -Retries $Retries
        Assert-ProvisioningCommandResult -Result $result -RemoteUser $remoteUser -IgnoreErrors:$IgnoreErrors
    }

    Write-Log 'Start installing tools in the Linux VM'

    $buildahDebPackagesPath = Get-BuildahDebPackagesPath -UserName $controlPlaneUserName
    Get-BuildahDebPackagesFromInternet -UserName $UserName -UserPwd $UserPwd -IpAddress $IpAddress -TargetPath $buildahDebPackagesPath
    Install-BuildahDebPackages -UserName $UserName -UserPwd $UserPwd -IpAddress $IpAddress -SourcePath $buildahDebPackagesPath

    # Verify buildah is installed and working
    &$executeRemoteCommand 'sudo buildah -v'

    # Ensure hwclock is available to keep time-sync behavior aligned with Debian 12 images
    # Debian 13 cloud images may require util-linux-extra for hwclock.
    &$executeRemoteCommand "if ! sudo sh -c 'command -v hwclock >/dev/null 2>&1 || [ -x /usr/sbin/hwclock ] || [ -x /sbin/hwclock ]'; then sudo DEBIAN_FRONTEND=noninteractive apt-get install -qq --yes util-linux util-linux-extra; fi 2>&1"
    Write-Log '[TimeSync] Verifying hwclock installation'
    &$executeRemoteCommand "if sudo sh -c 'command -v hwclock >/dev/null 2>&1 || [ -x /usr/sbin/hwclock ] || [ -x /sbin/hwclock ]'; then echo '[TimeSync] hwclock installed at:'; sudo sh -c 'command -v hwclock || ls -l /usr/sbin/hwclock /sbin/hwclock 2>/dev/null'; sudo hwclock --version; else echo '[TimeSync] hwclock not installed'; fi 2>&1"

    # clusterip-webhook-auth.sh needs openssl on the control-plane node; it is installed explicitly so that the base
    # image does not depend on another package pulling it in.
    Write-Log '[Tools] Installing openssl for the webhook client authentication'
    &$executeRemoteCommand 'sudo DEBIAN_FRONTEND=noninteractive apt-get install -qq --yes openssl 2>&1' -Retries 2 -RepairCmd 'sudo dpkg --configure -a; sudo apt --fix-broken install'
    &$executeRemoteCommand 'command -v openssl && openssl version 2>&1'
    
    # Temporary fix for [master] not recognized in buildah 1.22.3, we comment the section as this is only specific to container engine
    # Issue is fixed in buildah 1.26 but exists in experimental stage
    #&$executeRemoteCommand "sudo sed -i 's/\[machine/#&/' /usr/share/containers/containers.conf"

    if ($Proxy -ne '') {
        &$executeRemoteCommand 'echo [engine] | sudo tee -a /etc/containers/containers.conf'
        if ($PSVersionTable.PSVersion.Major -gt 5) {
            &$executeRemoteCommand "echo env = [\""https_proxy=$Proxy\""] | sudo tee -a /etc/containers/containers.conf"
        }
        else {
            &$executeRemoteCommand "echo env = [\\\""https_proxy=$Proxy\\\""] | sudo tee -a /etc/containers/containers.conf"
        }
    }

    # The registry credential is copied to the VM as a file inside a private directory instead of being part of a
    # command line, so it appears neither in logs nor in process lists. auth.json is installed with mode 600.
    $token = Get-RegistryToken
    $defaultRegistryHost = ((Get-DefaultRegistry) -split '/')[0]
    $jsonConfig = @{
        'auths' = @{
            $defaultRegistryHost = @{
                'auth' = "$token"
            }
        }
    }
    $jsonString = ConvertTo-Json -InputObject $jsonConfig

    $remoteSecretDirectory = "/tmp/k2s-secret-$([guid]::NewGuid().ToString('N'))"
    $localAuthFile = [System.IO.Path]::GetTempFileName()
    try {
        [System.IO.File]::WriteAllText($localAuthFile, $jsonString, [System.Text.UTF8Encoding]::new($false))
        &$executeRemoteCommand "mkdir -p -m 700 $remoteSecretDirectory"
        Copy-ToRemoteComputerViaUserAndPwd -Source $localAuthFile -Target "$remoteSecretDirectory/auth.json" -IpAddress $IpAddress -UserName $UserName -UserPwd $UserPwd
        &$executeRemoteCommand "sudo install -m 600 -D $remoteSecretDirectory/auth.json /root/.config/containers/auth.json"
    }
    finally {
        Remove-Item -Path $localAuthFile -Force -ErrorAction SilentlyContinue
        try {
            &$executeRemoteCommand "rm -rf $remoteSecretDirectory" -IgnoreErrors | Out-Null
        }
        catch {
            Write-Log "[Tools] Could not remove the secret directory '$remoteSecretDirectory' on '$IpAddress': $($_.Exception.Message)"
        }
    }

    Write-Log 'Need to update registry conf file which is added as part of buildah installation'
    # Encode the TOML payload so Windows native argument parsing cannot strip its quotes.
    $registryConfig = "unqualified-search-registries = [`"docker.io`", `"quay.io`"]`n"
    $registryConfigEncoded = [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($registryConfig))
    &$executeRemoteCommand "if ! grep -q '^[[:space:]]*unqualified-search-registries[[:space:]]*=' /etc/containers/registries.conf 2>/dev/null; then echo '$registryConfigEncoded' | base64 -d | sudo tee -a /etc/containers/registries.conf; fi"
    Set-CrioOfflineImageRetention -ExecuteRemoteCommand $executeRemoteCommand
    # restart crio after updating registry.conf
    &$executeRemoteCommand 'sudo systemctl daemon-reload'
    &$executeRemoteCommand 'if ! sudo systemctl restart crio; then sudo systemctl status crio --no-pager -l; sudo journalctl -u crio -b --no-pager -n 100; exit 1; fi'
    &$executeRemoteCommand 'sudo crictl --runtime-endpoint unix:///var/run/crio/crio.sock info'

    Install-CliToolsOnKubeMaster -UserName $UserName -UserPwd $UserPwd -IpAddress $IpAddress

    Write-Log 'Finished installing tools in Linux'

}

function Install-DnsServer {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = $(throw 'Argument missing: UserPwd'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress')
    )
    $remoteUser = "$UserName@$IpAddress"
    $remoteUserPwd = $UserPwd

    $executeRemoteCommand = {
        param(
            $Command = $(throw 'Argument missing: Command'),
            [switch]$IgnoreErrors = $false,
            [string]$RepairCmd = $null,
            [uint16]$Retries = 0
        )
        (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $Command -RemoteUser "$remoteUser" -RemoteUserPwd "$remoteUserPwd" -Retries $Retries -RepairCmd $RepairCmd -IgnoreErrors:$IgnoreErrors).Output | Write-Log
    }

    Write-Log 'Remove existing DNS server'
    &$executeRemoteCommand 'sudo systemctl disable systemd-resolved' 
    &$executeRemoteCommand 'sudo systemctl stop systemd-resolved' 

    Write-Log 'Install custom DNS server'
    &$executeRemoteCommand 'sudo DEBIAN_FRONTEND=noninteractive apt-get install dnsutils --yes' -Retries 2 -RepairCmd 'sudo dpkg --configure -a; sudo apt --fix-broken install'
    &$executeRemoteCommand 'sudo DEBIAN_FRONTEND=noninteractive apt-get install dnsmasq --yes' -Retries 2 -RepairCmd 'sudo dpkg --configure -a; sudo apt --fix-broken install'

    Write-Log 'Stop custom DNS server'
    &$executeRemoteCommand 'sudo systemctl stop dnsmasq'
}

function Get-FlannelImages {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = $(throw 'Argument missing: UserPwd'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress'),
        [string]$CriSocket = ''
    )
    $remoteUser = "$UserName@$IpAddress"
    $remoteUserPwd = $UserPwd

    $executeRemoteCommand = { param($Command = $(throw 'Argument missing: Command'))
        $result = Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $Command -RemoteUser $remoteUser -RemoteUserPwd $remoteUserPwd
        Assert-ProvisioningCommandResult -Result $result -RemoteUser $remoteUser
    }

    Write-Log 'Get images used by flannel'

    $crictl = if ($CriSocket) { "sudo crictl --runtime-endpoint $CriSocket" } else { 'sudo crictl' }
    &$executeRemoteCommand "$crictl pull docker.io/flannel/flannel-cni-plugin:v1.10.0-flannel1"
    &$executeRemoteCommand "$crictl pull docker.io/flannel/flannel:v0.28.11"
}

<#
.SYNOPSIS
    Downloads NVIDIA Container Toolkit packages for GPU support.
.DESCRIPTION
    Sets up the NVIDIA apt repository on the remote Linux machine and downloads
    the NVIDIA Container Toolkit packages (libnvidia-container, nvidia-container-toolkit, etc.)
    to the specified target path. These packages enable GPU container workloads.
.PARAMETER UserName
    The user name to log in into the VM.
.PARAMETER UserPwd
    The password to use to log in into the VM.
.PARAMETER IpAddress
    The IP address of the VM.
.PARAMETER Proxy
    Optional HTTP proxy to use for package downloads.
.PARAMETER TargetPath
    Remote path where downloaded .deb packages will be stored.
#>
function Get-NvidiaGpuDebPackagesFromInternet {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = '',
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress'),
        [string]$Proxy = '',
        [string]$TargetPath = $(throw 'Argument missing: TargetPath')
    )
    $remoteUser = "$UserName@$IpAddress"

    Write-Log '[GpuPkg] Downloading NVIDIA Container Toolkit packages'

    $aptProxyConfigured = $false
    $curlProxy = ''
    if (![string]::IsNullOrWhiteSpace($Proxy)) {
        $curlProxy = "-x $Proxy"
        Write-Log "[GpuPkg] Configuring apt proxy: $Proxy"
        $aptProxyConf = "Acquire::http::Proxy `"$Proxy`";`nAcquire::https::Proxy `"$Proxy`";`n"
        $aptProxyConfBase64 = [Convert]::ToBase64String([System.Text.Encoding]::UTF8.GetBytes($aptProxyConf))
        $aptProxyCmd = "echo '$aptProxyConfBase64' | base64 -d | sudo tee /etc/apt/apt.conf.d/95k2s-proxy"
        (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $aptProxyCmd -RemoteUser $remoteUser -RemoteUserPwd $UserPwd -IgnoreErrors).Output | Write-Log
        $aptProxyConfigured = $true
    }

    try {
        # Add NVIDIA Container Toolkit repository
        $repoSetupCmd = "curl --retry 3 --retry-all-errors -fsSL https://nvidia.github.io/libnvidia-container/gpgkey $curlProxy | sudo gpg --dearmor --batch --yes -o /usr/share/keyrings/nvidia-container-toolkit-keyring.gpg && curl --retry 3 --retry-all-errors -s -L https://nvidia.github.io/libnvidia-container/stable/deb/nvidia-container-toolkit.list $curlProxy | sed 's#deb https://#deb [signed-by=/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg] https://#g' | sudo tee /etc/apt/sources.list.d/nvidia-container-toolkit.list"
        Write-Log '[GpuPkg] Setting up NVIDIA repository...'
        (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $repoSetupCmd -RemoteUser $remoteUser -RemoteUserPwd $UserPwd -IgnoreErrors).Output | Write-Log

        $updateCmd = 'sudo apt-get update'
        (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $updateCmd -RemoteUser $remoteUser -RemoteUserPwd $UserPwd -IgnoreErrors).Output | Write-Log

        # Create target directory
        (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute "mkdir -p $TargetPath && cd $TargetPath && sudo chown -R _apt:root ." -RemoteUser $remoteUser -RemoteUserPwd $UserPwd).Output | Write-Log

        $gpuPackages = @('libnvidia-container1', 'libnvidia-container-tools', 'nvidia-container-toolkit-base', 'nvidia-container-runtime', 'nvidia-container-toolkit')
        foreach ($pkg in $gpuPackages) {
            Write-Log "[GpuPkg] Downloading GPU package: $pkg"
            # Download the package
            $downloadCmd = "cd $TargetPath && sudo apt-get download $pkg 2>&1"
            (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $downloadCmd -RemoteUser $remoteUser -RemoteUserPwd $UserPwd -IgnoreErrors).Output | Write-Log
            
            # Download dependencies
            $depsCmd = "cd $TargetPath && sudo DEBIAN_FRONTEND=noninteractive apt-get --reinstall install -y --no-install-recommends --no-install-suggests --simulate ./${pkg}*.deb 2>/dev/null | grep 'Inst ' | cut -d ' ' -f 2 | sort -u | xargs -r sudo apt-get download 2>&1 || true"
            (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $depsCmd -RemoteUser $remoteUser -RemoteUserPwd $UserPwd -IgnoreErrors).Output | Write-Log
        }

        $remoteGpuDebCount = (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute "ls -1 $TargetPath/*.deb 2>/dev/null | wc -l" -RemoteUser $remoteUser -RemoteUserPwd $UserPwd -IgnoreErrors).Output
        Write-Log "[GpuPkg] GPU packages downloaded: $($remoteGpuDebCount.Trim())"
        Write-Log '[GpuPkg] Finished downloading NVIDIA Container Toolkit packages'
    }
    finally {
        if ($aptProxyConfigured) {
            Write-Log '[GpuPkg] Removing temporary apt proxy configuration (/etc/apt/apt.conf.d/95k2s-proxy)'
            (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute 'sudo rm -f /etc/apt/apt.conf.d/95k2s-proxy' -RemoteUser $remoteUser -RemoteUserPwd $UserPwd -IgnoreErrors).Output | Write-Log
        }
    }
}

<#
.SYNOPSIS
    Pulls GPU container images (NVIDIA device plugin, DCGM exporter).
.DESCRIPTION
    Pulls the container images required for GPU workloads in Kubernetes:
    - NVIDIA device plugin: Exposes GPUs to the Kubernetes scheduler
    - DCGM exporter: Exports GPU metrics (optional, may not work on all setups)
.PARAMETER UserName
    The user name to log in into the VM.
.PARAMETER UserPwd
    The password to use to log in into the VM.
.PARAMETER IpAddress
    The IP address of the VM.
#>
function Get-GpuContainerImages {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = $(throw 'Argument missing: UserPwd'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress'),
        [string]$Proxy = ''
    )
    $remoteUser = "$UserName@$IpAddress"
    $remoteUserPwd = $UserPwd

    $executeRemoteCommand = { param($Command = $(throw 'Argument missing: Command'))
        (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $Command -RemoteUser "$remoteUser" -RemoteUserPwd "$remoteUserPwd").Output | Write-Log
    }

    # Resolve manifest path relative to this module's location
    $repoRoot = (Get-Item -Path $PSScriptRoot).Parent.Parent.Parent.Parent.Parent.Parent.Parent.FullName
    $manifestPath = Join-Path -Path $repoRoot -ChildPath 'addons\gpu-node\addon.manifest.yaml'
    
    if (!(Test-Path -Path $manifestPath)) {
        throw "[GpuImg] GPU addon manifest not found at: $manifestPath"
    }
    
    $manifestContent = Get-Content -Path $manifestPath -Raw
    if ([string]::IsNullOrWhiteSpace($manifestContent)) {
        throw "[GpuImg] GPU addon manifest is empty: $manifestPath"
    }
    
    $images = @([regex]::Matches($manifestContent, 'nvcr\.io/nvidia/[A-Za-z0-9_./-]+:[A-Za-z0-9_.-]+') | ForEach-Object { $_.Value } | Select-Object -Unique)

    if ($images.Count -eq 0) {
        Write-Log '[GpuImg] No NVIDIA container images found in addon manifest (GPU addon may not be updated)' -Console
        return
    }
    
    $devicePluginVersion = ($images | Where-Object { $_ -match '^nvcr\.io/nvidia/k8s-device-plugin:' } | Select-Object -First 1) -replace '^.*:', ''
    $dcgmExporterVersion = ($images | Where-Object { $_ -match '^nvcr\.io/nvidia/k8s/dcgm-exporter:' } | Select-Object -First 1) -replace '^.*:', ''

    Write-Log "[GpuImg] k8s-device-plugin version from addon manifest: $devicePluginVersion"
    Write-Log "[GpuImg] dcgm-exporter version from addon manifest: $dcgmExporterVersion"
    Write-Log "[GpuImg] Pulling GPU container images from addon manifest: $($images -join ', ')"

    foreach ($image in $images) {
        if (![string]::IsNullOrWhiteSpace($Proxy)) {
            # Normalize proxy URL - strip existing scheme and ensure http:// prefix
            $proxyHost = $Proxy -replace '^https?://', ''
            &$executeRemoteCommand "sudo HTTPS_PROXY=http://$proxyHost HTTP_PROXY=http://$proxyHost buildah pull '$image'"
        } else {
            &$executeRemoteCommand "sudo buildah pull '$image'"
        }
    }

    Write-Log '[GpuImg] Finished pulling GPU container images'
}

function Get-ClusterIPWebhookImages {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = $(throw 'Argument missing: UserPwd'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress'),
        [string]$CriSocket = ''
    )
    $remoteUser = "$UserName@$IpAddress"
    $remoteUserPwd = $UserPwd

    $executeRemoteCommand = { param($Command = $(throw 'Argument missing: Command'))
        $result = Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $Command -RemoteUser $remoteUser -RemoteUserPwd $remoteUserPwd
        Assert-ProvisioningCommandResult -Result $result -RemoteUser $remoteUser
    }

    Write-Log 'Get images used by clusterip-webhook'

    $defaultRegistry = Get-DefaultRegistry
    $crictl = if ($CriSocket) { "sudo crictl --runtime-endpoint $CriSocket" } else { 'sudo crictl' }
    &$executeRemoteCommand "$crictl pull $defaultRegistry/clusterip-webhook:v1.3.20"
}

function AddRegistryMirrors {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = $(throw 'Argument missing: UserPwd'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress')
    )
    Write-Log 'Add mirrors for registry from config.json'
    $remoteUser = "$UserName@$IpAddress"
    $remoteUserPwd = $UserPwd

    $executeRemoteCommand = { param($Command = $(throw 'Argument missing: Command')) 
        $result = Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $Command -RemoteUser $remoteUser -RemoteUserPwd $remoteUserPwd
        Assert-ProvisioningCommandResult -Result $result -RemoteUser $remoteUser
    }

    Write-Log "Add mirrors to registry for VM with ip address: $IpAddress"
    $mirrorRegistries = Get-MirrorRegistries
    if ($null -eq $mirrorRegistries -or @($mirrorRegistries).Count -eq 0) {
        Write-Log "[RegistryMirror] No mirrorRegistries configured in config.json, skipping mirror setup on VM $IpAddress."
        return
    }

    &$executeRemoteCommand 'mkdir -p /etc/containers/registries.conf.d'
    foreach ($registry in $mirrorRegistries) {
        $Name = $registry.registry
        $Mirror = $registry.mirror
        $fileName = $Name -replace ':', ''
        &$executeRemoteCommand "echo -e `'[[registry]]\nlocation=\""$Name\""\ninsecure=true`' | sudo tee /etc/containers/registries.conf.d/$fileName.conf"
        &$executeRemoteCommand "echo -e `'[[registry.mirror]]\nlocation=\""$Mirror\""\ninsecure=true`' | sudo tee -a /etc/containers/registries.conf.d/$fileName.conf" 
    } 
    &$executeRemoteCommand 'sudo systemctl daemon-reload'
    &$executeRemoteCommand 'if ! sudo systemctl restart crio; then sudo systemctl reset-failed crio; if ! sudo systemctl restart crio; then sudo systemctl status crio --no-pager -l; sudo journalctl -u crio -b --no-pager -n 100; exit 1; fi; fi'
}

function Get-KubernetesImages {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = $(throw 'Argument missing: UserPwd'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress'),
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $K8sVersion = $(throw 'Argument missing: K8sVersion'),
        [string]$CriSocket = ''
    )
    $remoteUser = "$UserName@$IpAddress"
    $remoteUserPwd = $UserPwd

    $executeRemoteCommand = { param($Command = $(throw 'Argument missing: Command')) 
        $result = Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $Command -RemoteUser $remoteUser -RemoteUserPwd $remoteUserPwd
        Assert-ProvisioningCommandResult -Result $result -RemoteUser $remoteUser
    }

    Write-Log 'Pull images used by K8s'
    $criSocketArgument = if ($CriSocket) { " --cri-socket $CriSocket" } else { '' }
    &$executeRemoteCommand "sudo kubeadm config images pull --kubernetes-version $K8sVersion$criSocketArgument" 
}

<#
.SYNOPSIS
Configures the registry mirrors from config.json for containerd on a Linux node.
#>
function Add-ContainerdRegistryMirrors {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = '',
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress')
    )
    $remoteUser = "$UserName@$IpAddress"

    $executeRemoteCommand = { param($Command = $(throw 'Argument missing: Command'))
        $result = Invoke-CmdOnVmWithSSHPwd -Command $Command -UserName $UserName -IpAddress $IpAddress -UserPwd $UserPwd
        Assert-ProvisioningCommandResult -Result $result -RemoteUser $remoteUser
    }

    $mirrorRegistries = Get-MirrorRegistries
    if ($null -eq $mirrorRegistries -or @($mirrorRegistries).Count -eq 0) {
        Write-Log "[RegistryMirror] No mirrorRegistries configured in config.json, skipping containerd mirror setup on VM $IpAddress."
        return
    }

    foreach ($registry in $mirrorRegistries) {
        # without a dedicated server the registry itself is the fallback after the mirror
        $server = if ([string]::IsNullOrWhiteSpace($registry.server)) { $registry.registry } else { $registry.server }
        Write-Log "[RegistryMirror] Mapping registry '$($registry.registry)' to mirror '$($registry.mirror)' for containerd on VM $IpAddress."
        $hostsToml = Get-ContainerdMirrorHostsToml -Mirror $registry.mirror -Server $server
        # BuildKit pulls the base images of a build itself and needs the mirror as well
        $commands = @(Get-ContainerdRegistryConfigCommands -Registry $registry.registry -HostsToml $hostsToml) +
        @(Get-BuildKitRegistryConfigCommands -Registry $registry.registry -Mirror $registry.mirror -SkipVerify)
        foreach ($command in $commands) {
            &$executeRemoteCommand $command
        }
    }
}

<#
.SYNOPSIS
Adds the containerd runtime with the K2s system images to a Linux node image.
.DESCRIPTION
The node image carries both Linux container runtimes, each with the system images in its own store, so
that an installation works offline with either of them. Expects the Kubernetes packages to be installed.
containerd only runs while its images are pulled: a second running CRI endpoint makes kubeadm and crictl
calls without an explicit socket ambiguous.
#>
function Add-ContainerdRuntimeToKubeNode {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = $(throw 'Argument missing: UserPwd'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress'),
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $K8sVersion = $(throw 'Argument missing: K8sVersion'),
        [string]$Proxy = ''
    )
    $remoteUser = "$UserName@$IpAddress"
    $remoteUserPwd = $UserPwd

    $executeRemoteCommand = { param($Command = $(throw 'Argument missing: Command'))
        $result = Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $Command -RemoteUser $remoteUser -RemoteUserPwd $remoteUserPwd
        Assert-ProvisioningCommandResult -Result $result -RemoteUser $remoteUser
    }

    Write-Log '[Containerd] Adding the containerd runtime to the Linux node image'

    $artifactsPath = Get-ContainerdArtifactsPath -UserName $controlPlaneUserName
    Get-ContainerdArtifactsFromInternet -UserName $UserName -UserPwd $UserPwd -IpAddress $IpAddress -Proxy $Proxy -TargetPath $artifactsPath
    Install-ContainerdArtifacts -UserName $UserName -UserPwd $UserPwd -IpAddress $IpAddress -Proxy $Proxy -SourcePath $artifactsPath
    Add-ContainerdRegistryMirrors -UserName $UserName -UserPwd $UserPwd -IpAddress $IpAddress

    $serviceName = Get-LinuxContainerRuntimeServiceName -Runtime 'containerd'
    $criSocket = Get-LinuxContainerRuntimeCriSocket -Runtime 'containerd'

    Write-Log '[Containerd] Starting containerd to pull the system images into its image store'
    &$executeRemoteCommand "if ! sudo systemctl start $serviceName; then sudo systemctl status $serviceName --no-pager -l; sudo journalctl -u $serviceName -b --no-pager -n 100; exit 1; fi"
    &$executeRemoteCommand (Get-LinuxContainerRuntimeReadinessCommand -Runtime 'containerd')

    Get-KubernetesImages -UserName $UserName -UserPwd $UserPwd -IpAddress $IpAddress -K8sVersion $K8sVersion -CriSocket $criSocket
    Get-FlannelImages -UserName $UserName -UserPwd $UserPwd -IpAddress $IpAddress -CriSocket $criSocket
    Get-ClusterIPWebhookImages -UserName $UserName -UserPwd $UserPwd -IpAddress $IpAddress -CriSocket $criSocket

    # containerd downloads no layer whose files it has from another image; 'k2s image repair' needs archives of
    # the system images, and an image without all of its content cannot be written to an archive
    Write-Log '[Containerd] Fetching the content that the system images lack'
    $proxyPrefix = if ([string]::IsNullOrWhiteSpace($Proxy)) { '' } else { "HTTP_PROXY=$Proxy HTTPS_PROXY=$Proxy NO_PROXY=$(Get-KubenodeNoProxy) " }
    &$executeRemoteCommand (Get-ContainerdImageContentCompletionCommand -EnvironmentPrefix $proxyPrefix)

    Write-Log '[Containerd] Stopping containerd; the installation enables the runtime selected for the cluster'
    &$executeRemoteCommand "sudo systemctl stop $serviceName"
}

function Set-Nameserver {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = $(throw 'Argument missing: UserPwd'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress')
    )
    $remoteUser = "$UserName@$IpAddress"
    $remoteUserPwd = $UserPwd

    $executeRemoteCommand = { param($Command = $(throw 'Argument missing: Command'))
        (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $Command -RemoteUser "$remoteUser" -RemoteUserPwd "$remoteUserPwd").Output | Write-Log
    }

    Write-Log 'Set nameserver'
    # DNS
    &$executeRemoteCommand 'sudo chattr -i /etc/resolv.conf'
    &$executeRemoteCommand 'sudo rm -f /etc/resolv.conf'
    &$executeRemoteCommand 'echo nameserver 172.19.1.100 | sudo tee /etc/resolv.conf'
}

<#
.SYNOPSIS
Adds a configuration file that is used when creating the support for WSL integration.
.DESCRIPTION
Creates a configuration file populated with needed information that is used to support the integration into WSL.
.PARAMETER UserName
The user name to log in into the VM.
.PARAMETER UserPwd
The password to use to log in into the VM.
.PARAMETER IpAddress
The IP address of the VM.
#>
Function Add-SupportForWSL {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = $(throw 'Argument missing: UserPwd'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress')
    )
    $remoteUser = "$UserName@$IpAddress"
    $remoteUserPwd = $UserPwd

    $executeRemoteCommand = { param($command = $(throw 'Argument missing: Command'))
        (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $command -RemoteUser "$remoteUser" -RemoteUserPwd "$remoteUserPwd").Output | Write-Log
    }

    # WSL2 config
    Write-Log 'Configure WSL2'
    &$executeRemoteCommand "sudo touch $wslConfigurationFilePath"
    &$executeRemoteCommand "echo [automount] | sudo tee -a $wslConfigurationFilePath"
    &$executeRemoteCommand "echo enabled = false | sudo tee -a $wslConfigurationFilePath"
    &$executeRemoteCommand "echo -e 'mountFsTab = false\n' | sudo tee -a $wslConfigurationFilePath"

    &$executeRemoteCommand "echo [interop] | sudo tee -a $wslConfigurationFilePath"
    &$executeRemoteCommand "echo enabled = false | sudo tee -a $wslConfigurationFilePath"
    &$executeRemoteCommand "echo -e 'appendWindowsPath = false\n' | sudo tee -a $wslConfigurationFilePath"

    &$executeRemoteCommand "echo [user] | sudo tee -a $wslConfigurationFilePath"
    &$executeRemoteCommand "echo -e 'default = __USERNAME__\n' | sudo tee -a $wslConfigurationFilePath"

    &$executeRemoteCommand "echo [network] | sudo tee -a $wslConfigurationFilePath"
    &$executeRemoteCommand "echo generateHosts = false | sudo tee -a $wslConfigurationFilePath"
    &$executeRemoteCommand "echo generateResolvConf = false | sudo tee -a $wslConfigurationFilePath"
    &$executeRemoteCommand "echo hostname = __HOSTNAME__ | sudo tee -a $wslConfigurationFilePath"
    &$executeRemoteCommand "echo | sudo tee -a $wslConfigurationFilePath"

    &$executeRemoteCommand "echo [boot] | sudo tee -a $wslConfigurationFilePath"
    &$executeRemoteCommand "echo systemd = true | sudo tee -a $wslConfigurationFilePath"
    &$executeRemoteCommand "echo 'command = sudo ifconfig __INTERFACE_NAME__ __IP_ADDRESS__ && sudo ifconfig __INTERFACE_NAME__ netmask __NETWORK_MASK__ && sudo route add default gw __GATEWAY_IP_ADDRESS__' | sudo tee -a $wslConfigurationFilePath"
}

function Edit-SupportForWSL {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = $(throw 'Argument missing: UserPwd'),
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$Hostname = $(throw 'Argument missing: Hostname'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress'),
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$NetworkInterfaceName = $(throw 'Argument missing: NetworkInterfaceName'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$NetworkMask = $(throw 'Argument missing: NetworkMask'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$GatewayIpAddress = $(throw 'Argument missing: GatewayIpAddress')
    )
    $remoteUser = "$UserName@$IpAddress"
    $remoteUserPwd = $UserPwd

    $executeRemoteCommand = { param($command = $(throw 'Argument missing: Command'))
        (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $command -RemoteUser "$remoteUser" -RemoteUserPwd "$remoteUserPwd").Output | Write-Log
    }

    Write-Log 'Edit WSL2 support'
    &$executeRemoteCommand "sudo sed -i `"s/__USERNAME__/$UserName/g`" $wslConfigurationFilePath"
    &$executeRemoteCommand "sudo sed -i `"s/__HOSTNAME__/$Hostname/g`" $wslConfigurationFilePath"
    &$executeRemoteCommand "sudo sed -i `"s/__IP_ADDRESS__/$IpAddress/g`" $wslConfigurationFilePath"
    &$executeRemoteCommand "sudo sed -i `"s/__INTERFACE_NAME__/$NetworkInterfaceName/g`" $wslConfigurationFilePath"
    &$executeRemoteCommand "sudo sed -i `"s/__NETWORK_MASK__/$NetworkMask/g`" $wslConfigurationFilePath"
    &$executeRemoteCommand "sudo sed -i `"s/__GATEWAY_IP_ADDRESS__/$GatewayIpAddress/g`" $wslConfigurationFilePath"
}

<#
.SYNOPSIS
Sets up a VM to act as master node.
.DESCRIPTION
An accessible VM with already installed Kubernetes artifacts is configured to act as master node.
.PARAMETER UserName
The user name to log in.
.PARAMETER UserPwd
The password to use to log in.
.PARAMETER IpAddress
The IP address of the VM.
.PARAMETER K8sVersion
The Kubernetes version to use.
.PARAMETER ClusterCIDR
The Kubernetes pod network CIDR.
.PARAMETER ClusterCIDR_Services
The Kubernetes service network CIDR.
.PARAMETER KubeDnsServiceIP
The IP address of the DNS service inside the Kubernetes cluster.
.PARAMETER IP_NextHop
The IP address of the Windows host reachable from the VM
.PARAMETER NetworkInterfaceName
The name of the network interface of the VM.
.PARAMETER NetworkInterfaceCni0IP_Master
The IP address of the the cni network interface in the VM.
.PARAMETER Hook
A script block that will get executed at the end of the set-up process (can be used for e.g. to install custom tools).
#>

Function Deploy-ClusterIPWebhook {
    param(
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress'),
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = ''
    )

    # Fresh installation only. kube-apiserver authenticates to the webhook with a client certificate:
    # manifests -> node Ready -> namespace/RBAC -> stage clusterip-webhook-auth.sh -> provision ->
    # ensure-apiserver (kube-apiserver restart with bounded readiness wait) -> publish (client CA ConfigMap) ->
    # MutatingWebhookConfiguration (before the Deployment: init-cert injects its caBundle) -> Deployment -> rollout ->
    # verify. Every failure aborts the installation; nothing is rolled back automatically.
    # clusterip-webhook-auth.module connects with StrictHostKeyChecking=yes against the known_hosts files of the Windows
    # account and fails closed on a missing or changed host key. Known limitation (separate SSH host-authentication
    # issue): during a fresh installation that entry is recorded by the earlier, unchecked SSH steps of the setup, so its
    # origin is trust on first use; the strict check pins the key for the provisioning but does not attest it.
    if (-not [string]::IsNullOrWhiteSpace($UserPwd)) {
        throw '[ClusterIP-Webhook] Password-based remote execution is not supported for the webhook client authentication; it runs only with the SSH key of the control-plane node. Installation aborted.'
    }
    $remoteUser = "$UserName@$IpAddress"
    $controlPlaneUser = Get-ControlPlaneRemoteUser
    if ("$controlPlaneUser" -cne $remoteUser) {
        throw "[ClusterIP-Webhook] The webhook client authentication is set up only on the K2s control-plane node '$controlPlaneUser', not on '$remoteUser'. Installation aborted."
    }

    $manifestDir = (Resolve-Path "$PSScriptRoot\..\..\..\..\..\..\manifests\clusterip-webhook").Path
    $remoteDir = '/tmp/clusterip-webhook'
    $remoteTarget = @{ UserName = $UserName; IpAddress = $IpAddress }

    Write-Log '[ClusterIP-Webhook] Deploying clusterip-webhook components' -Console

    Invoke-ClusterIPWebhookRemoteCommand -Command "mkdir -p $remoteDir" @remoteTarget

    $manifestFiles = @(
        'namespace.yaml',
        'rbac.yaml',
        'webhook-config.yaml',
        'deployment.yaml'
    )

    foreach ($file in $manifestFiles) {
        $localPath = Join-Path $manifestDir $file
        Write-Log "[ClusterIP-Webhook] Copying $file to master node"
        Copy-ToRemoteComputerViaSshKey -Source $localPath -Target "$remoteDir/$file" -UserName $UserName -IpAddress $IpAddress
    }

    Write-Log '[ClusterIP-Webhook] Waiting for node to be ready before deploying webhook'
    Invoke-ClusterIPWebhookRemoteCommand -Command 'kubectl wait --for=condition=Ready node --all --timeout=120s' -Retries 3 @remoteTarget

    Write-Log '[ClusterIP-Webhook] Applying namespace and RBAC'
    Invoke-ClusterIPWebhookRemoteCommand -Command "kubectl apply -f $remoteDir/namespace.yaml" -Retries 3 @remoteTarget
    Invoke-ClusterIPWebhookRemoteCommand -Command "kubectl apply -f $remoteDir/rbac.yaml" -Retries 3 @remoteTarget

    Write-Log '[ClusterIP-Webhook] Staging clusterip-webhook-auth.sh on the control-plane node'
    try {
        $stagedScript = Copy-ClusterIPWebhookAuthScript
    }
    catch {
        throw "[ClusterIP-Webhook] Cannot stage clusterip-webhook-auth.sh on the control-plane node: $($_.Exception.Message) Installation aborted; no automatic rollback is performed."
    }
    Write-Log "[ClusterIP-Webhook] Staged clusterip-webhook-auth.sh as '$($stagedScript.RemotePath)' (SHA-256 $($stagedScript.Sha256))"

    foreach ($command in @('provision', 'ensure-apiserver', 'publish')) {
        Write-Log "[ClusterIP-Webhook] Running clusterip-webhook-auth.sh $command"
        $result = Invoke-ClusterIPWebhookAuthCommand -Command $command
        Assert-ClusterIPWebhookAuthResult -Result $result -Command $command
    }

    # Only create the webhook configuration if it does not exist yet: re-applying it would reset the caBundle that the
    # init-cert container injects, causing TLS errors until init-cert patches it again.
    Write-Log '[ClusterIP-Webhook] Checking MutatingWebhookConfiguration'
    $configurationQuery = Invoke-ClusterIPWebhookRemoteCommand -Command 'kubectl get mutatingwebhookconfiguration k2s-webhook --ignore-not-found -o name' -Retries 3 -PassThru @remoteTarget
    if (Test-ClusterIPWebhookConfigurationListed -Output $configurationQuery.Output) {
        Write-Log '[ClusterIP-Webhook] MutatingWebhookConfiguration already exists — skipping to preserve caBundle'
    }
    else {
        Write-Log '[ClusterIP-Webhook] Creating MutatingWebhookConfiguration'
        Invoke-ClusterIPWebhookRemoteCommand -Command "kubectl apply -f $remoteDir/webhook-config.yaml" -Retries 3 @remoteTarget
    }

    Write-Log '[ClusterIP-Webhook] Applying Deployment and Service'
    Invoke-ClusterIPWebhookRemoteCommand -Command "kubectl apply -f $remoteDir/deployment.yaml" -Retries 3 @remoteTarget

    Write-Log '[ClusterIP-Webhook] Waiting for webhook deployment to be ready'
    Invoke-ClusterIPWebhookRemoteCommand -Command 'kubectl rollout status deployment/clusterip-webhook -n k2s-webhook --timeout=120s' -Retries 3 @remoteTarget

    Write-Log '[ClusterIP-Webhook] Verifying the webhook client authentication'
    $verification = Invoke-ClusterIPWebhookAuthCommand -Command 'verify'
    Assert-ClusterIPWebhookVerifyResult -Result $verification

    Invoke-ClusterIPWebhookRemoteCommand -Command "rm -rf $remoteDir" -IgnoreErrors @remoteTarget

    Write-Log '[ClusterIP-Webhook] kube-apiserver authenticates to the webhook with a client certificate'
    Write-Log '[ClusterIP-Webhook] ClusterIP webhook deployed successfully' -Console
}

<#
.SYNOPSIS
Runs a command of the clusterip-webhook deployment on the control-plane node and fails if the command fails.
.DESCRIPTION
Uses only the SSH key of the control-plane node. Invoke-CmdOnVmViaSSHKey does not throw but reports Success; every
result without Success = $true is a failure. With -IgnoreErrors a failure is only logged. -PassThru returns the result.
#>
function Invoke-ClusterIPWebhookRemoteCommand {
    param(
        [Parameter(Mandatory = $true)]
        [ValidateNotNullOrEmpty()]
        [string]$Command,
        [Parameter(Mandatory = $true)]
        [ValidateNotNullOrEmpty()]
        [string]$UserName,
        [Parameter(Mandatory = $true)]
        [ValidateNotNullOrEmpty()]
        [string]$IpAddress,
        [uint16]$Retries = 0,
        [switch]$IgnoreErrors,
        [switch]$PassThru
    )

    $result = Invoke-CmdOnVmViaSSHKey -CmdToExecute $Command -UserName $UserName -IpAddress $IpAddress -Retries $Retries -IgnoreErrors:$IgnoreErrors
    $output = @()
    if ($null -ne $result -and $null -ne $result.Output) {
        $output = @($result.Output | ForEach-Object { "$_" })
        $output | Write-Log
    }
    $succeeded = ($null -ne $result) -and ($result.Success -is [bool]) -and $result.Success
    if (-not $succeeded) {
        $exitCode = 'none'
        if ($null -ne $result -and $null -ne $result.ExitCode) {
            $exitCode = $result.ExitCode
        }
        $message = "[ClusterIP-Webhook] Remote command failed on '$UserName@$IpAddress' (exit code: $exitCode): $Command"
        $tail = @($output | Select-Object -Last 20)
        if ($tail.Count -gt 0) {
            $message += "`nOutput (last $($tail.Count) lines):`n$($tail -join "`n")"
        }
        if ($IgnoreErrors) {
            Write-Log "$message`nIgnored."
        }
        else {
            throw $message
        }
    }
    if ($PassThru) {
        return $result
    }
}

# Whether the output of 'kubectl get mutatingwebhookconfiguration k2s-webhook --ignore-not-found -o name' lists the
# configuration. stderr is merged into the output, so other lines (warnings) are allowed.
function Test-ClusterIPWebhookConfigurationListed {
    param(
        [Parameter(Mandatory = $false)]
        [AllowNull()]
        [AllowEmptyCollection()]
        [object[]]$Output
    )
    foreach ($entry in @($Output)) {
        foreach ($line in ("$entry" -split "`r?`n")) {
            if ($line.Trim() -ceq 'mutatingwebhookconfiguration.admissionregistration.k8s.io/k2s-webhook') {
                return $true
            }
        }
    }
    return $false
}

# Runs one command of clusterip-webhook-auth.sh. Invoke-ClusterIPWebhookAuth reports every outcome of a started run
# in its result; an exception means the outcome is unknown. -Operation names the K2s operation in error messages
# (installation, update, certificate renewal). -InstallationPath selects the K2s installation that provides the script.
function Invoke-ClusterIPWebhookAuthCommand {
    param(
        [Parameter(Mandatory = $true)]
        [ValidateSet('provision', 'ensure-apiserver', 'publish', 'verify', 'renew', IgnoreCase = $false)]
        [string]$Command,
        [switch]$Force,
        [string]$InstallationPath = '',
        [ValidateSet('Installation', 'Update', 'Certificate renewal', IgnoreCase = $false)]
        [string]$Operation = 'Installation'
    )
    $arguments = @{ Command = $Command }
    if ($Force) {
        $arguments.Force = $true
    }
    if (-not [string]::IsNullOrWhiteSpace($InstallationPath)) {
        $arguments.InstallationPath = $InstallationPath
    }
    try {
        return Invoke-ClusterIPWebhookAuth @arguments
    }
    catch {
        throw "[ClusterIP-Webhook] clusterip-webhook-auth.sh $Command could not be run to completion: $($_.Exception.Message) Its outcome is unknown. Do NOT rerun the $($Operation.ToLowerInvariant()) before the control-plane node has been inspected (/var/lib/k2s/webhook-auth/runs). $Operation aborted; no automatic rollback is performed."
    }
}

function Format-ClusterIPWebhookAuthValue {
    param([AllowNull()]$Value)
    if ($null -eq $Value -or "$Value" -eq '') {
        return '<none>'
    }
    return "$Value"
}

# Diagnostic details of a result of Invoke-ClusterIPWebhookAuth: never contains key material.
function Get-ClusterIPWebhookAuthResultDetail {
    param([Parameter(Mandatory = $true)]$Result)
    $lines = @(
        "  Status: $(Format-ClusterIPWebhookAuthValue $Result.Status) ($(Format-ClusterIPWebhookAuthValue $Result.Reason))",
        "  Exit code: $(Format-ClusterIPWebhookAuthValue $Result.ExitCode)",
        "  Attempt: $(Format-ClusterIPWebhookAuthValue $Result.Attempt)",
        "  RunId: $(Format-ClusterIPWebhookAuthValue $Result.RunId)",
        "  RemotePid: $(Format-ClusterIPWebhookAuthValue $Result.RemotePid)",
        "  RunDirectory: $(Format-ClusterIPWebhookAuthValue $Result.RunDirectory)",
        "  RemoteProcessState: $(Format-ClusterIPWebhookAuthValue $Result.RemoteProcessState)",
        "  Message: $(Format-ClusterIPWebhookAuthValue $Result.Message)"
    )
    $previous = $Result.PreviousAttempt
    if ($null -ne $previous) {
        $lines += "  Previous attempt: $(Format-ClusterIPWebhookAuthValue $previous.Status) ($(Format-ClusterIPWebhookAuthValue $previous.Reason)), exit code $(Format-ClusterIPWebhookAuthValue $previous.ExitCode), RunId $(Format-ClusterIPWebhookAuthValue $previous.RunId)"
    }
    $tail = @($Result.LogTail | Where-Object { -not [string]::IsNullOrEmpty("$_") })
    if ($tail.Count -gt 0) {
        $lines += '  Log tail:'
        $lines += @($tail | ForEach-Object { "    $_" })
    }
    else {
        $lines += '  Log tail: <none>'
    }
    return ($lines -join "`n")
}

<#
.SYNOPSIS
Accepts only a confirmed success of a clusterip-webhook-auth.sh command; every other outcome aborts the operation.
.DESCRIPTION
Succeeded requires Succeeded = $true and the success marker. Every other status throws with a status-specific message
and the run details. Nothing is retried or rolled back here. -Operation names the aborted K2s operation (installation,
update or certificate renewal).
#>
function Assert-ClusterIPWebhookAuthResult {
    param(
        [Parameter(Mandatory = $true)]
        [AllowNull()]
        $Result,
        [Parameter(Mandatory = $true)]
        [ValidateSet('provision', 'ensure-apiserver', 'publish', 'verify', 'renew', IgnoreCase = $false)]
        [string]$Command,
        [ValidateSet('Installation', 'Update', 'Certificate renewal', IgnoreCase = $false)]
        [string]$Operation = 'Installation'
    )

    $abort = "$Operation aborted; no automatic rollback is performed."
    $operationName = $Operation.ToLowerInvariant()
    if ($null -eq $Result -or @($Result).Count -ne 1) {
        throw "[ClusterIP-Webhook] clusterip-webhook-auth.sh $Command returned no single result; its outcome is unknown. Do NOT rerun the $operationName before the control-plane node has been inspected (/var/lib/k2s/webhook-auth/runs). $abort"
    }
    if ("$($Result.Command)" -cne $Command) {
        throw "[ClusterIP-Webhook] Expected the result of clusterip-webhook-auth.sh $Command, but got the result of '$($Result.Command)'. $abort"
    }

    $status = "$($Result.Status)"
    if ($status -ceq 'Succeeded') {
        if (($Result.Succeeded -is [bool]) -and $Result.Succeeded -and ($Result.MarkerFound -is [bool]) -and $Result.MarkerFound) {
            foreach ($warning in @($Result.Warnings | Where-Object { -not [string]::IsNullOrEmpty("$_") })) {
                Write-Log "[ClusterIP-Webhook] clusterip-webhook-auth.sh $Command reported: $warning"
            }
            $previous = $Result.PreviousAttempt
            if ($null -ne $previous) {
                Write-Log "[ClusterIP-Webhook] clusterip-webhook-auth.sh $Command succeeded only when repeated; the first attempt (run $(Format-ClusterIPWebhookAuthValue $previous.RunId)) ended with $(Format-ClusterIPWebhookAuthValue $previous.Status) ($(Format-ClusterIPWebhookAuthValue $previous.Reason)), exit code $(Format-ClusterIPWebhookAuthValue $previous.ExitCode)"
            }
            Write-Log "[ClusterIP-Webhook] clusterip-webhook-auth.sh $Command succeeded (run $(Format-ClusterIPWebhookAuthValue $Result.RunId))"
            return
        }
        $status = 'Unknown'
    }

    $doNotRerun = "Do NOT rerun the $operationName or the command: the remote run may still be running or may have changed the node. Inspect the run directory on the control-plane node first."
    switch -CaseSensitive ($status) {
        'Failed' {
            $message = "clusterip-webhook-auth.sh $Command failed."
        }
        'InvalidUsage' {
            $message = "clusterip-webhook-auth.sh rejected the command '$Command' as invalid usage; the staged script and the installer do not match."
        }
        'Refused' {
            $message = "clusterip-webhook-auth.sh $Command was refused: the kube-apiserver configuration on the control-plane node is custom or incomplete and was not changed."
        }
        'PrerequisiteMissing' {
            $message = "clusterip-webhook-auth.sh $Command did not run: root rights or a required tool (such as openssl or kubectl) are missing on the control-plane node. Use a control-plane base image that contains openssl (rebuild the base image if it predates this release) and run the $operationName again."
        }
        'NotStarted' {
            $message = "clusterip-webhook-auth.sh $Command did not start on the control-plane node."
        }
        'StagingFailed' {
            $message = "clusterip-webhook-auth.sh could not be staged for $Command (SSH transport, host key or checksum)."
        }
        'Busy' {
            $message = "clusterip-webhook-auth.sh $Command did not run: another run holds the lock on the control-plane node (run $(Format-ClusterIPWebhookAuthValue $Result.BusyRunId), PID $(Format-ClusterIPWebhookAuthValue $Result.BusyPid)). It is not retried; wait until that run has ended and inspect its result."
        }
        'Recovered' {
            if ($Command -ceq 'renew') {
                $message = "clusterip-webhook-auth.sh $Command failed (exit code 5): webhook client authentication did not work with the renewed client certificate. The previous client certificate was restored and verified; it stays in use until it expires."
            }
            else {
                $message = "clusterip-webhook-auth.sh $Command failed (exit code 5): kube-apiserver did not become ready with the admission configuration. The original kube-apiserver manifest was restored and the recovery of kube-apiserver was confirmed. Webhook client authentication is NOT active."
            }
        }
        'RecoveryUnconfirmed' {
            if ($Command -ceq 'renew') {
                $message = "clusterip-webhook-auth.sh $Command failed (exit code 6) and the restore of the previous client certificate could NOT be confirmed. Manual recovery is required: check webhook client authentication on the control-plane node now; the previous certificate is kept as /etc/kubernetes/k2s-webhook-auth-backup/client.crt."
            }
            else {
                $message = "clusterip-webhook-auth.sh $Command failed (exit code 6) and the recovery of kube-apiserver could NOT be confirmed. Manual recovery is required: check kube-apiserver on the control-plane node now; if it does not start, restore the previous manifest with 'sudo cp -p /etc/kubernetes/k2s-webhook-auth-backup/kube-apiserver.yaml /etc/kubernetes/manifests/kube-apiserver.yaml' and wait until kube-apiserver is ready."
            }
        }
        default {
            $message = "The outcome of clusterip-webhook-auth.sh $Command is unknown (status '$status'). $doNotRerun"
        }
    }
    throw "[ClusterIP-Webhook] $message $abort`n$(Get-ClusterIPWebhookAuthResultDetail -Result $Result)"
}

# Whether a verify result is an explicitly inconclusive verification whose run has exited: exit status 1, a complete
# log whose last line is the inconclusive result and whose verification error names the inconclusive category.
function Test-ClusterIPWebhookVerifyInconclusive {
    param([AllowNull()]$Result)
    if ($null -eq $Result -or @($Result).Count -ne 1) {
        return $false
    }
    if ("$($Result.Command)" -cne 'verify' -or "$($Result.Status)" -cne 'Failed' -or "$($Result.Reason)" -cne 'CommandFailed' -or
        "$($Result.RemoteProcessState)" -cne 'Exited' -or $null -eq $Result.ExitCode -or "$($Result.ExitCode)" -cne '1') {
        return $false
    }
    if (-not (($Result.LogComplete -is [bool]) -and $Result.LogComplete)) {
        return $false
    }
    $lines = @($Result.Log | ForEach-Object { "$_" } | Where-Object { $_ -ne '' })
    if ($lines.Count -eq 0 -or $lines[-1] -cne 'K2S-WEBHOOK-AUTH-VERIFY:inconclusive') {
        return $false
    }
    $prefix = '[ClusterIPWebhookAuth] ERROR: verification failed ('
    $errorLine = $lines | Where-Object { $_.StartsWith($prefix, [System.StringComparison]::Ordinal) } | Select-Object -Last 1
    return ($null -ne $errorLine) -and $errorLine.StartsWith("$($prefix)inconclusive): ", [System.StringComparison]::Ordinal)
}

<#
.SYNOPSIS
Accepts a verify result only if the verification succeeded, at most after one repetition of an inconclusive verification.
.DESCRIPTION
Invoke-ClusterIPWebhookAuth repeats a failed verify once by itself. The caller accepts that repetition only if the
first verification was explicitly inconclusive and its run had exited; any other repeated failure (for example
unauthenticated-accepted, admission-fail-open, webhook-unavailable or a TLS authentication failure) aborts the
operation even if the repetition succeeded. A second inconclusive verification aborts as well.
#>
function Assert-ClusterIPWebhookVerifyResult {
    param(
        [Parameter(Mandatory = $true)]
        [AllowNull()]
        $Result,
        [ValidateSet('Installation', 'Update', 'Certificate renewal', IgnoreCase = $false)]
        [string]$Operation = 'Installation'
    )

    $abort = "$Operation aborted; no automatic rollback is performed."
    if ($null -ne $Result -and @($Result).Count -eq 1 -and $null -ne $Result.PreviousAttempt) {
        $previous = $Result.PreviousAttempt
        $repeatable = ("$($Result.Attempt)" -ceq '2') -and ("$($previous.Attempt)" -ceq '1') -and ($null -eq $previous.PreviousAttempt) -and
            (Test-ClusterIPWebhookVerifyInconclusive -Result $previous)
        if (-not $repeatable) {
            throw ("[ClusterIP-Webhook] The webhook verification failed and was repeated, but only an explicitly inconclusive verification whose run has exited may be repeated; other verification failures are never retried. $abort`n" +
                "First attempt:`n$(Get-ClusterIPWebhookAuthResultDetail -Result $previous)`nRepeated attempt:`n$(Get-ClusterIPWebhookAuthResultDetail -Result $Result)")
        }
        Write-Log "[ClusterIP-Webhook] The first verification (run $(Format-ClusterIPWebhookAuthValue $previous.RunId)) was inconclusive and has exited; it was repeated once (run $(Format-ClusterIPWebhookAuthValue $Result.RunId))"
        if (Test-ClusterIPWebhookVerifyInconclusive -Result $Result) {
            throw "[ClusterIP-Webhook] The webhook verification was inconclusive twice; it is not repeated again. $abort`n$(Get-ClusterIPWebhookAuthResultDetail -Result $Result)"
        }
    }
    elseif (Test-ClusterIPWebhookVerifyInconclusive -Result $Result) {
        throw "[ClusterIP-Webhook] The webhook verification was inconclusive and was not repeated. $abort`n$(Get-ClusterIPWebhookAuthResultDetail -Result $Result)"
    }
    Assert-ClusterIPWebhookAuthResult -Result $Result -Command 'verify' -Operation $Operation
}

<#
.SYNOPSIS
Whether a clusterip-webhook-auth.sh run may still be active on the control-plane node after a failed command.
.DESCRIPTION
Only the remote process states Exited, NotStarted and Vanished show that the run has ended or never started. Running,
Undetermined, any other state and a missing result (Invoke-ClusterIPWebhookAuthCommand threw) mean that the run may
still change kube-apiserver or its client credentials. Busy means that another run holds the lock and is still active.
While this returns $true, the caller must not stop the control plane or roll back.
#>
function Test-ClusterIPWebhookAuthRunActive {
    param([AllowNull()]$Result)
    if ($null -eq $Result -or @($Result).Count -ne 1) {
        return $true
    }
    if ("$($Result.Status)" -ceq 'Busy') {
        return $true
    }
    return ("$($Result.RemoteProcessState)" -cnotin @('Exited', 'NotStarted', 'Vanished'))
}

function Set-K2sLinuxKubeletOverride {
    param(
        [Parameter(Mandatory = $true)]
        [string] $EffectiveInstallConfigPath,
        [Parameter(Mandatory = $true)]
        [string] $UserName,
        [string] $UserPwd = '',
        [Parameter(Mandatory = $true)]
        [string] $IpAddress
    )

    $content = Get-K2sKubeletOverrideContent -EffectiveInstallConfigPath $EffectiveInstallConfigPath -Role 'linuxControlPlane'
    $targetPath = '/etc/kubernetes/kubelet.conf.d/20-k2s-install-config.conf'
    $managedHeader = '# This file is managed by K2s. Do not edit.'
    $managedHeaderEncoded = [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($managedHeader))

    if ([string]::IsNullOrEmpty($content)) {
        $removeCommand = "set -e; sudo mkdir -p /etc/kubernetes/kubelet.conf.d; target='$targetPath'; if sudo test -e `$target || sudo test -L `$target; then if ! sudo test -f `$target || sudo test -L `$target; then echo 'Refusing to remove non-regular kubelet drop-in collision' >&2; exit 42; fi; firstLineEncoded=`$(sudo head -n 1 `$target | tr -d '\r\n' | base64 -w0); if [ x`$firstLineEncoded != x$managedHeaderEncoded ]; then echo 'Refusing to remove unmanaged kubelet drop-in' >&2; exit 42; fi; sudo rm -f -- `$target; if sudo systemctl is-active --quiet kubelet; then sudo systemctl restart kubelet; fi; fi"
        if ([string]::IsNullOrWhiteSpace($UserPwd)) {
            $removeResult = Invoke-CmdOnVmViaSSHKey -CmdToExecute $removeCommand -UserName $UserName -IpAddress $IpAddress -NoLog
        }
        else {
            $removeResult = Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $removeCommand -RemoteUser "$UserName@$IpAddress" -RemoteUserPwd $UserPwd -NoLog
        }
        if (-not $removeResult.Success) {
            throw "Failed to remove Linux control-plane kubelet override at '$targetPath': $($removeResult.Output)"
        }
        return
    }

    $localPath = Join-Path $env:TEMP ('20-k2s-install-config.' + [guid]::NewGuid().ToString('N') + '.conf')
    $remotePath = '/tmp/' + [System.IO.Path]::GetFileName($localPath)
    try {
        [System.IO.File]::WriteAllText($localPath, $content, [System.Text.UTF8Encoding]::new($false))
        if ([string]::IsNullOrWhiteSpace($UserPwd)) {
            Copy-ToRemoteComputerViaSshKey -Source $localPath -Target $remotePath -UserName $UserName -IpAddress $IpAddress
        }
        else {
            Copy-ToRemoteComputerViaUserAndPwd -Source $localPath -Target $remotePath -UserName $UserName -UserPwd $UserPwd -IpAddress $IpAddress
        }

        $applyCommand = "set -e; source='$remotePath'; target='$targetPath'; targetTemp='${targetPath}.tmp'; trap 'sudo rm -f -- `"`$source`" `"`$targetTemp`"' EXIT; if sudo test -e `$target || sudo test -L `$target; then if ! sudo test -f `$target || sudo test -L `$target; then echo 'Refusing to replace non-regular kubelet drop-in collision' >&2; exit 42; fi; firstLineEncoded=`$(sudo head -n 1 `$target | tr -d '\r\n' | base64 -w0); if [ x`$firstLineEncoded != x$managedHeaderEncoded ]; then echo 'Refusing to replace unmanaged kubelet drop-in' >&2; exit 42; fi; if sudo cmp -s `$source `$target; then exit 0; fi; fi; sudo mkdir -p /etc/kubernetes/kubelet.conf.d; sudo cp `$source `$targetTemp; sudo chmod 0644 `$targetTemp; sudo mv -f `$targetTemp `$target; if sudo systemctl is-active --quiet kubelet; then sudo systemctl restart kubelet; fi"
        if ([string]::IsNullOrWhiteSpace($UserPwd)) {
            $applyResult = Invoke-CmdOnVmViaSSHKey -CmdToExecute $applyCommand -UserName $UserName -IpAddress $IpAddress -NoLog
        }
        else {
            $applyResult = Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $applyCommand -RemoteUser "$UserName@$IpAddress" -RemoteUserPwd $UserPwd -NoLog
        }
        if (-not $applyResult.Success) {
            throw "Failed to apply Linux control-plane kubelet override at '$targetPath': $($applyResult.Output)"
        }
    }
    finally {
        Remove-Item -LiteralPath $localPath -Force -ErrorAction SilentlyContinue
    }
}

Function Set-UpMasterNode {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$NodeName = $(throw 'Argument missing: NodeName'),
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = '',
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress'),
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $K8sVersion = $(throw 'Argument missing: K8sVersion'),
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $ClusterCIDR = $(throw 'Argument missing: ClusterCIDR'),
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $ClusterCIDR_Services = $(throw 'Argument missing: ClusterCIDR_Services'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string] $KubeDnsServiceIP = $(throw 'Argument missing: KubeDnsServiceIP'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string] $IP_NextHop = $(throw 'Argument missing: IP_NextHop'),
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $NetworkInterfaceName = $(throw 'Argument missing: NetworkInterfaceName'),
        [ScriptBlock] $Hook = $(throw 'Argument missing: Hook'),
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $ClusterName = $(throw 'Argument missing: ClusterName'),
        [switch] $ForceOnlineInstallation = $false,
        [Parameter(Mandatory = $true)]
        [string] $EffectiveInstallConfigPath
    )

    $remoteUser = "$UserName@$IpAddress"
    $remoteUserPwd = $UserPwd

    $executeRemoteCommand = {
        param(
            $command = $(throw 'Argument missing: Command'),
            [uint16]$Retries = 0,
            [switch]$IgnoreErrors = $false
        )
        if ([string]::IsNullOrWhiteSpace($remoteUserPwd)) {
            (Invoke-CmdOnVmViaSSHKey -CmdToExecute $command -UserName $UserName -IpAddress $IpAddress -Retries $Retries -IgnoreErrors:$IgnoreErrors).Output | Write-Log
        }
        else {
            (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $command -RemoteUser "$remoteUser" -RemoteUserPwd "$remoteUserPwd" -Retries $Retries -IgnoreErrors:$IgnoreErrors).Output | Write-Log
        }
    }    

    Write-Log "Start setting up computer '$IpAddress' as master node"

    # the node carries both container runtimes, so each kubeadm call names the socket of the selected one
    $runtimeServiceName = Get-LinuxContainerRuntimeServiceName
    $criSocket = Get-LinuxContainerRuntimeCriSocket

    &$executeRemoteCommand "sudo systemctl start $runtimeServiceName" -IgnoreErrors

    $initConfig = @"
apiVersion: kubeadm.k8s.io/v1beta4
kind: InitConfiguration
localAPIEndpoint:
  advertiseAddress: "$IpAddress"
nodeRegistration:
  kubeletExtraArgs:
    - name: "config-dir"
      value: "/etc/kubernetes/kubelet.conf.d"
  criSocket: "$criSocket"
---
apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
networking:
  serviceSubnet: "$ClusterCIDR_Services"
  podSubnet: "$ClusterCIDR"
kubernetesVersion: "$K8sVersion"
clusterName: "$ClusterName"
controllerManager:
  extraArgs:
    - name: leader-elect-lease-duration
      value: "30s"
    - name: leader-elect-renew-deadline
      value: "20s"
scheduler:
  extraArgs:
    - name: leader-elect-lease-duration
      value: "30s"
    - name: leader-elect-renew-deadline
      value: "20s"
---
apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
failCgroupV1: false
"@

    # Pre-pull Kubernetes images with retries to isolate network issues from kubeadm init
    if ($ForceOnlineInstallation) {
        Write-Log "[KubeInit] Pre-pulling Kubernetes images for version $K8sVersion" -Console
        $prePullCmd = "sudo kubeadm config images pull --kubernetes-version $K8sVersion --cri-socket $criSocket"
        if ([string]::IsNullOrWhiteSpace($remoteUserPwd)) {
            $prePullResult = Invoke-CmdOnVmViaSSHKey -CmdToExecute $prePullCmd -UserName $UserName -IpAddress $IpAddress -Retries 3 -Timeout 30
        }
        else {
            $prePullResult = Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $prePullCmd -RemoteUser "$remoteUser" -RemoteUserPwd "$remoteUserPwd" -Retries 3 -Timeout 30
        }
        $prePullResult.Output | Write-Log
        if (-not $prePullResult.Success) {
            throw '[KubeInit] Pre-pulling Kubernetes images failed after retries. Check proxy settings and network connectivity to container registry (registry.k8s.io).'
        }
    }
    else {
        Write-Log "[KubeInit] Skipping image pre-pull (offline install - images already included in base image)" -Console
    }

    Set-K2sLinuxKubeletOverride -EffectiveInstallConfigPath $EffectiveInstallConfigPath -UserName $UserName -UserPwd $UserPwd -IpAddress $IpAddress

    &$executeRemoteCommand 'mkdir -p ~/tmp/kubeadm-init'
    &$executeRemoteCommand "echo '$initConfig' | sudo tee ~/tmp/kubeadm-init/kubeadm-init.yaml"    

    # Run kubeadm init with retry (kubeadm reset between attempts to clean up partial state)
    $initCmd = 'sudo kubeadm init --config ~/tmp/kubeadm-init/kubeadm-init.yaml --ignore-preflight-errors=SystemVerification'
    $resetCmd = "sudo kubeadm reset --force --cri-socket $criSocket"
    Write-Log '[KubeInit] Initializing Kubernetes control plane' -Console
    if ([string]::IsNullOrWhiteSpace($remoteUserPwd)) {
        $initResult = Invoke-CmdOnVmViaSSHKey -CmdToExecute $initCmd -UserName $UserName -IpAddress $IpAddress -Retries 1 -Timeout 30 -RepairCmd $resetCmd
    }
    else {
        $initResult = Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $initCmd -RemoteUser "$remoteUser" -RemoteUserPwd "$remoteUserPwd" -Retries 1 -Timeout 30
    }
    $initResult.Output | Write-Log
    if (-not $initResult.Success) {
        &$executeRemoteCommand 'rm -rf ~/tmp/kubeadm-init' -IgnoreErrors
        throw "[KubeInit] kubeadm init failed after retries. Check proxy settings and network connectivity to container registry (registry.k8s.io)."
    }

    &$executeRemoteCommand 'rm -rf ~/tmp/kubeadm-init'

    Write-Log 'Copy K8s config file to user profile'
    &$executeRemoteCommand 'mkdir -p ~/.kube'
    &$executeRemoteCommand 'chmod 755 ~/.kube'
    &$executeRemoteCommand 'sudo cp /etc/kubernetes/admin.conf ~/.kube/config'
    &$executeRemoteCommand "sudo chown $UserName ~/.kube/config"
    &$executeRemoteCommand 'kubectl get nodes'

    Write-Log 'Scale down coredns to 1 replicas'
    &$executeRemoteCommand 'kubectl scale deployment coredns -n kube-system --replicas=1'

    Write-Log 'Configure custom DNS server'
    # add more interfaces to listen on
    &$executeRemoteCommand "echo server=/cluster.local/$KubeDnsServiceIP | sudo tee -a /etc/dnsmasq.conf"
    &$executeRemoteCommand "echo server=$IP_NextHop@$NetworkInterfaceName | sudo tee -a /etc/dnsmasq.conf"
    &$executeRemoteCommand "echo interface=$NetworkInterfaceName | sudo tee -a /etc/dnsmasq.conf"
    &$executeRemoteCommand 'echo interface=cni0 | sudo tee -a /etc/dnsmasq.conf'
    &$executeRemoteCommand 'echo interface=lo | sudo tee -a /etc/dnsmasq.conf'

    Write-Log 'Restart custom DNS server'
    &$executeRemoteCommand 'sudo systemctl restart dnsmasq'

    # import etcd certificates as k8s secrets, so that coredns can access etcd
    &$executeRemoteCommand 'sudo mkdir etcd'
    &$executeRemoteCommand 'sudo cp /etc/kubernetes/pki/etcd/* etcd/'
    &$executeRemoteCommand 'sudo chmod 444 etcd/*'
    &$executeRemoteCommand 'kubectl create secret -n kube-system tls etcd-ca --cert=etcd/ca.crt --key=etcd/ca.key'
    &$executeRemoteCommand 'kubectl create secret -n kube-system tls etcd-client-for-core-dns --cert=etcd/healthcheck-client.crt --key=etcd/healthcheck-client.key'
    &$executeRemoteCommand 'sudo rm -r etcd'

    # update coredns configmap kubernetes plugin to fallthrough for all zones
    &$executeRemoteCommand "kubectl get configmap coredns -n kube-system -o yaml | sed 's/fallthrough\ in-addr.arpa\ ip6.arpa/fallthrough/1' | kubectl apply -f -" -IgnoreErrors

    # change core-dns to serve the cluster.local zone from the etcd plugin as fallback
    &$executeRemoteCommand "kubectl get configmap coredns -n kube-system -o yaml | sed '/^\s*prometheus :9153/i\        etcd cluster.local {\n            path /skydns\n            endpoint https://${IpAddress}:2379\n            tls /etc/kubernetes/pki/etcd-client/tls.crt /etc/kubernetes/pki/etcd-client/tls.key /etc/kubernetes/pki/etcd-ca/tls.crt\n        }' | kubectl apply -f -" -Retries 3

    # mount the certificate secrets in coredns, so it can read them
    &$executeRemoteCommand 'kubectl wait --for=condition=available deployment/coredns -n kube-system --timeout=60s' -IgnoreErrors
    &$executeRemoteCommand "kubectl get deployment coredns -n kube-system -o yaml | sed '/^\s*\- configMap:/i\      - name: etcd-ca-cert\n        secret:\n          secretName: etcd-ca\n      - name: etcd-client-cert\n        secret:\n          secretName: etcd-client-for-core-dns' | kubectl apply -f -" -Retries 3
    &$executeRemoteCommand 'kubectl scale deployment coredns -n kube-system --replicas=1' -Retries 3
    &$executeRemoteCommand 'kubectl wait --for=condition=available deployment/coredns -n kube-system --timeout=60s' -IgnoreErrors
    &$executeRemoteCommand "kubectl get deployment coredns -n kube-system -o yaml | sed '/^\s*\- mountPath: \/etc\/coredns/i\        - mountPath: /etc/kubernetes/pki/etcd-ca\n          name: etcd-ca-cert\n        - mountPath: /etc/kubernetes/pki/etcd-client\n          name: etcd-client-cert' | kubectl apply -f -" -Retries 3

    # change core-dns to have predefined host mapping for DNS resolution
    &$executeRemoteCommand "kubectl get configmap coredns -n kube-system -o yaml | sed '/^\s*cache 30/i\        hosts {\n         $IpAddress k2s.cluster.local\n         fallthrough\n        }' | kubectl apply -f -" -Retries 3

    Write-Log 'Initialize Flannel'
    Add-FlannelPluginToMasterNode -IpAddress $IpAddress -UserName $UserName -UserPwd $UserPwd -PodNetworkCIDR $ClusterCIDR

    $getPodCidrOutput = Get-AssignedPodNetworkCIDR -NodeName $NodeName -UserName $UserName -UserPwd $UserPwd -IpAddress $IpAddress
    if ($getPodCidrOutput.Success) {
        $fullPodCIDR = $getPodCidrOutput.PodNetworkCIDR
        Write-Log "Retrieved pod network CIDR: '$fullPodCIDR'"
        
        $slashIndex = $fullPodCIDR.IndexOf('/')
        if ($slashIndex -le 0) {
            throw "Invalid pod network CIDR format: '$fullPodCIDR'. Expected format with slash (e.g., 172.20.0.0/24)"
        }
        
        $assignedPodNetworkCIDR = $fullPodCIDR.Substring(0, $slashIndex)
        Write-Log "Extracted pod network IP: '$assignedPodNetworkCIDR'"
        
        $lastDotIndex = $assignedPodNetworkCIDR.lastIndexOf('.')
        if ($lastDotIndex -le 0) {
            throw "Invalid pod network IP format: '$assignedPodNetworkCIDR'. Expected dotted notation (e.g., 172.20.0.0)"
        }
        
        $networkInterfaceCni0IP = "$($assignedPodNetworkCIDR.Substring(0, $lastDotIndex)).1"
        Write-Log "Calculated cni0 interface IP: '$networkInterfaceCni0IP'"
    }
    else {
        throw "Cannot obtain pod network information from node '$NodeName'"
    }

    Write-Log 'Add DNS resolution rules to K8s DNS component'
    # change config map to forward all non cluster DNS request to proxy (dnsmasq) running on master
    &$executeRemoteCommand "kubectl get configmap/coredns -n kube-system -o yaml | sed -e 's|forward . /etc/resolv.conf|forward . $networkInterfaceCni0IP|' | kubectl apply -f -" -IgnoreErrors


    Write-Log 'Deploy ClusterIP mutating webhook'
    Deploy-ClusterIPWebhook -IpAddress $IpAddress -UserName $UserName -UserPwd $UserPwd

    Write-Log 'Run setup hook'
    &$Hook
    Write-Log 'Setup hook finished'

    Write-Log 'Redirect to localhost IP address for DNS resolution'
    &$executeRemoteCommand 'sudo chattr -i /etc/resolv.conf'
    &$executeRemoteCommand "echo 'nameserver 127.0.0.1' | sudo tee /etc/resolv.conf"

    Write-Log 'Finished setting up Linux computer as master'
}

Function Set-UpWorkerNode {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = $(throw 'Argument missing: UserPwd'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress'),
        [ScriptBlock] $Hook = $(throw 'Argument missing: Hook')
    )

    Write-Log "Start setting up computer '$IpAddress' as worker node"

    Write-Log 'Run setup hook'
    &$Hook
    Write-Log 'Setup hook finished'

    Write-Log 'Finished setting up Linux computer for being used as worker node'
}

Function Add-FlannelPluginToMasterNode {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = '',
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress'),
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $PodNetworkCIDR = $(throw 'Argument missing: PodNetworkCIDR')
    )

    $remoteUser = "$UserName@$IpAddress"
    $remoteUserPwd = $UserPwd

    $fileName = 'flannel.yml'

    $executeRemoteCommand = { param($command = $(throw 'Argument missing: Command'))
        if ([string]::IsNullOrWhiteSpace($remoteUserPwd)) {
            (Invoke-CmdOnVmViaSSHKey -CmdToExecute $command -UserName $UserName -IpAddress $IpAddress -IgnoreErrors:$IgnoreErrors).Output | Write-Log
        }
        else {
            (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $command -RemoteUser "$remoteUser" -RemoteUserPwd "$remoteUserPwd").Output | Write-Log
        }
    }

    $waitUntilContainerNetworkPluginIsRunning = {
        $iteration = 0
        while ($true) {
            $iteration++
            # try to apply the flannel resources
            $command = 'kubectl rollout status daemonset -n kube-flannel kube-flannel-ds --timeout 60s'
            if ([string]::IsNullOrWhiteSpace($remoteUserPwd)) {
                $result = (Invoke-CmdOnVmViaSSHKey -CmdToExecute $command -UserName $UserName -IpAddress $IpAddress -IgnoreErrors:$IgnoreErrors).Output
            }
            else {
                $result = (Invoke-CmdOnControlPlaneViaUserAndPwd $command -RemoteUser "$remoteUser" -RemoteUserPwd "$remoteUserPwd").Output
            }
            if ($result -match 'successfully') {
                break;
            }
            if ($iteration -eq 25) {
                Write-Log 'Flannel CNI could not be set up, aborting...'
                throw 'Unable to get the CNI plugin Flannel running !'
            }
            if ($iteration -ge 3 ) {
                Write-Log 'Flannel CNI not yet available, waiting for it...'
                $x3 = $iteration % 3 -eq 0
                if ( $x3 ) {
                    &$executeRemoteCommand 'sudo systemctl restart kubelet'
                }
                &$executeRemoteCommand "sudo kubectl apply -f ~/$fileName"
            }
            Start-Sleep 2
        }
        if ($iteration -eq 1) {
            Write-Log 'Flannel CNI running, no waiting needed'
        }
        else {
            Write-Log 'Flannel CNI now running correctly'
        }
    }

    Write-Log 'Change default forward policy'
    &$executeRemoteCommand 'sudo iptables --policy FORWARD ACCEPT'

    Write-Log 'Prepare Flannel configuration file'
    $NetworkAddress = "      ""Network"": ""$PodNetworkCIDR"","
    $NetworkName = '      "name": "cbr0",'
    $NetworkType = '        "Type": "host-gw"'

    $configurationFile = "$PSScriptRoot\containernetwork\masternode\$fileName"
    Copy-Item "$PSScriptRoot\containernetwork\masternode\flannel.template.yml" "$configurationFile" -Force
    $lineNetworkName = Get-Content "$configurationFile" | Select-String NETWORK.NAME | Select-Object -ExpandProperty Line
    if ( $lineNetworkName ) {
        $content = Get-Content "$configurationFile"
        $content | ForEach-Object { $_ -replace $lineNetworkName, $NetworkName } | Set-Content "$configurationFile"
    }
    $lineNetworkType = Get-Content "$configurationFile" | Select-String NETWORK.TYPE | Select-Object -ExpandProperty Line
    if ( $lineNetworkType ) {
        $content = Get-Content "$configurationFile"
        $content | ForEach-Object { $_ -replace $lineNetworkType, $NetworkType } | Set-Content "$configurationFile"
    }
    $lineNetworkAddress = Get-Content "$configurationFile" | Select-String NETWORK.ADDRESS | Select-Object -ExpandProperty Line
    if ( $lineNetworkAddress ) {
        $content = Get-Content "$configurationFile"
        $content | ForEach-Object { $_ -replace $lineNetworkAddress, $NetworkAddress } | Set-Content "$configurationFile"
    }
    Write-Log 'Copy Flannel configuration file to computer'
    $target = "/home/$UserName"
    if ([string]::IsNullOrWhiteSpace($remoteUserPwd)) {
        Copy-ToRemoteComputerViaSshKey -Source "$configurationFile" -Target $target -UserName $UserName -IpAddress $IpAddress
    }
    else {
        Copy-ToRemoteComputerViaUserAndPwd -Source "$configurationFile" -Target $target -UserName $UserName -UserPwd $remoteUserPwd -IpAddress $IpAddress
    }

    Write-Log 'Apply flannel configuration file on computer'
    &$executeRemoteCommand "kubectl apply -f ~/$fileName"

    &$waitUntilContainerNetworkPluginIsRunning

}

<#
.SYNOPSIS
Sets up a Linux VM to be used as a cluster node.
.DESCRIPTION
Provisions a Linux VM with the needed Kubernetes artifacts in order to be used as a cluster node.
.PARAMETER UserName
The user name to log in.
.PARAMETER UserPwd
The password to use to log in.
.PARAMETER IpAddress
The IP address of the VM.
.PARAMETER K8sVersion
The CRI-O version to use.
.PARAMETER Proxy
The proxy to use.
#>
Function New-KubernetesNode {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [string]$UserPwd = $(throw 'Argument missing: UserPwd'),
        [ValidateScript({ Get-IsValidIPv4Address($_) })]
        [string]$IpAddress = $(throw 'Argument missing: IpAddress'),
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $K8sVersion = $(throw 'Argument missing: K8sVersion'),
        [string]$Proxy = ''
    )

    Assert-GeneralComputerPrerequisites -IpAddress $IpAddress -UserName $userName -UserPwd $userPwd

    Write-Log "Prepare the computer $IpAddress for provisioning"
    Set-UpComputerBeforeProvisioning -IpAddress $IpAddress -UserName $userName -UserPwd $userPwd -Proxy $Proxy

    Set-UpComputerWithSpecificOsBeforeProvisioning -IpAddress $IpAddress -UserName $userName -UserPwd $userPwd
    Write-Log "Finished preparation of computer $IpAddress for provisioning"

    Write-Log "Start provisioning the computer $IpAddress"
    $debPackagesPath = Get-KubernetesDebPackagesPath -UserName $controlPlaneUserName
    Get-KubernetesArtifactsFromInternet -IpAddress $IpAddress -UserName $userName -UserPwd $userPwd -Proxy $Proxy -K8sVersion $K8sVersion -TargetPath $debPackagesPath -InstalledDistribution 'debian13'
    Install-KubernetesArtifacts -IpAddress $IpAddress -UserName $userName -UserPwd $userPwd -Proxy $Proxy -SourcePath $debPackagesPath -InstalledDistribution 'debian13'

    Write-Log "Finalize preparation of the computer $IpAddress after provisioning"
    Set-UpComputerWithSpecificOsAfterProvisioning -IpAddress $IpAddress -UserName $userName -UserPwd $userPwd
    Write-Log 'Linux VM is now prepared to be used as master node'

    Set-UpComputerAfterProvisioning -IpAddress $IpAddress -UserName $userName -UserPwd $userPwd
    Write-Log "Finished provisioning the computer $IpAddress"
}

function Get-KubenodeBaseFileName {
    return 'Kubenode-Base.vhdx'
}


# Installs the bundled Linux CLI tools (currently helm, yq and krew) into /usr/local/bin of the
# control-plane VM. Runs at base-image build time, so the tools are baked into the base image and
# offline installations require no downloads. Krew is deployed as 'kubectl-krew' so that
# 'kubectl krew' works. To add a further tool, extend scripts\install-cli-tools.sh - no change to
# this function is required.
function Install-CliToolsOnKubeMaster
{
    param (
        [Parameter(Mandatory = $true)]
        [string]$UserName,
        [Parameter(Mandatory = $true)]
        [string]$UserPwd,
        [Parameter(Mandatory = $true)]
        [string]$IpAddress
    )
    $scriptName = 'install-cli-tools.sh'
    $localScriptPath = "$PSScriptRoot\scripts\$scriptName"
    $remoteScriptPath = "/home/$UserName/$scriptName"
    if ( [string]::IsNullOrWhiteSpace($UserPwd))
    {
        Copy-ToRemoteComputerViaSshKey -Source $localScriptPath -Target $remoteScriptPath -UserName $UserName -IpAddress $IpAddress
    }
    else
    {
        Copy-ToRemoteComputerViaUserAndPwd -Source $localScriptPath -Target $remoteScriptPath -UserName $UserName -UserPwd $UserPwd -IpAddress $IpAddress
    }
    (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute "sudo chmod +x $remoteScriptPath" -RemoteUser "$UserName@$IpAddress" -RemoteUserPwd $UserPwd).Output | Write-Log
    (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute "sudo sed -i 's/\r$//' $remoteScriptPath" -RemoteUser "$UserName@$IpAddress" -RemoteUserPwd $UserPwd).Output | Write-Log
    $installResult = Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute "sudo $remoteScriptPath" -RemoteUser "$UserName@$IpAddress" -RemoteUserPwd $UserPwd
    $installResult.Output | Write-Log
    if (-not $installResult.Success) {
        Write-Log "[InstallCliTools] WARNING: $scriptName failed on $IpAddress. The Linux CLI tools (helm/yq/krew) may not be available. Check network connectivity and proxy settings." -Console
    }
    else {
        Write-Log "[InstallCliTools] $scriptName copied and executed successfully on $IpAddress"
    }
}

function Set-HypervDynamicMemory
{
    param (
        [Parameter(Mandatory = $true)]
        [string]$UserName,
        [Parameter(Mandatory = $false)]
        [string]$UserPwd = "",
        [Parameter(Mandatory = $true)]
        [string]$IpAddress,
        [Parameter(Mandatory = $false)]
        [bool]$EnableDynamicMemory = $false
    )

    if (-not $EnableDynamicMemory) {
        Write-Log "Dynamic memory not enabled, skipping Hyper-V dynamic memory configuration"
        return
    }

    Write-Log "Configuring Hyper-V Dynamic Memory support on control-plane node..."

    $localScriptPath = "$PSScriptRoot\..\..\..\..\..\scripts\windows\host\system\configure-hyperv-dynamic-memory.sh"
    $remoteScriptPath = "/home/$UserName/configure-hyperv-dynamic-memory.sh"

    if (-not (Test-Path $localScriptPath)) {
        Write-Log "Warning: Hyper-V dynamic memory configuration script not found at: $localScriptPath"
        Write-Log "Skipping dynamic memory configuration"
        return
    }

    try {
        if ([string]::IsNullOrWhiteSpace($UserPwd)) {
            Copy-ToRemoteComputerViaSshKey -Source $localScriptPath -Target $remoteScriptPath -UserName $UserName -IpAddress $IpAddress
        }
        else {
            Copy-ToRemoteComputerViaUserAndPwd -Source $localScriptPath -Target $remoteScriptPath -UserName $UserName -UserPwd $UserPwd -IpAddress $IpAddress
        }

        (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute "sudo chmod +x $remoteScriptPath" -RemoteUser "$UserName@$IpAddress" -RemoteUserPwd $UserPwd).Output | Write-Log
        (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute "sudo sed -i 's/\r$//' $remoteScriptPath" -RemoteUser "$UserName@$IpAddress" -RemoteUserPwd $UserPwd).Output | Write-Log

        Write-Log "Executing Hyper-V dynamic memory configuration script on VM..."
        (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute "sudo $remoteScriptPath" -RemoteUser "$UserName@$IpAddress" -RemoteUserPwd $UserPwd -Timeout 180).Output | Write-Log

        Write-Log "Hyper-V dynamic memory configuration completed successfully"
    }
    catch {
        Write-Log "Warning: Failed to configure Hyper-V dynamic memory: $_"
        Write-Log "VM will continue with static memory configuration"
    }
}

function New-VmImageForKubernetesNode {
    param (
        [parameter(Mandatory = $false, HelpMessage = 'The path to save the prepared base image.')]
        [string] $VmImageOutputPath = $(throw 'Argument missing: VmImageOutputPath'),
        [parameter(Mandatory = $false, HelpMessage = 'The HTTP proxy if available.')]
        [string]$Proxy = '',
        [string]$DnsIpAddresses = $(throw 'Argument missing: DnsIpAddresses'),
        [parameter(Mandatory = $false, HelpMessage = 'Startup Memory Size of VM')]
        [long]$VMMemoryStartupBytes,
        [parameter(Mandatory = $false, HelpMessage = 'Number of Virtual Processors for VM')]
        [long]$VMProcessorCount,
        [parameter(Mandatory = $false, HelpMessage = 'Virtual hard disk size of VM')]
        [uint64]$VMDiskSize
    )

    $vmIpAddress = Get-VmIpForProvisioningKubeNode
    $vmUserName = Get-DefaultUserNameKubeNode
    $vmUserPwd = Get-DefaultUserPwdKubeNode

    $setUpKubenode = {
        Invoke-Debian13NodeHardening -Stage prepare -InstalledDistribution 'debian13' -UserName $vmUserName -UserPwd $vmUserPwd -IpAddress $vmIpAddress

        $addToKubeNode = {
            # both runtimes end up in the image, so each pull names the store it fills
            $crioSocket = Get-LinuxContainerRuntimeCriSocket -Runtime 'crio'
            AddRegistryMirrors -IpAddress $vmIpAddress -UserName $vmUserName -UserPwd $vmUserPwd
            Get-KubernetesImages -IpAddress $vmIpAddress -UserName $vmUserName -UserPwd $vmUserPwd -K8sVersion $kubernetesVersion -CriSocket $crioSocket
            Install-DnsServer -IpAddress $vmIpAddress -UserName $vmUserName -UserPwd $vmUserPwd
            Install-Tools -IpAddress $vmIpAddress -UserName $vmUserName -UserPwd $vmUserPwd -Proxy $Proxy
            Get-FlannelImages -IpAddress $vmIpAddress -UserName $vmUserName -UserPwd $vmUserPwd -CriSocket $crioSocket
            Get-ClusterIPWebhookImages -IpAddress $vmIpAddress -UserName $vmUserName -UserPwd $vmUserPwd -CriSocket $crioSocket
            Add-SupportForWSL -IpAddress $vmIpAddress -UserName $vmUserName -UserPwd $vmUserPwd
            Add-ContainerdRuntimeToKubeNode -IpAddress $vmIpAddress -UserName $vmUserName -UserPwd $vmUserPwd -K8sVersion $kubernetesVersion -Proxy $Proxy
            Disable-LinuxContainerRuntimesOnKubenode -IpAddress $vmIpAddress -UserName $vmUserName -UserPwd $vmUserPwd
        }

        $kubeNodeParameters = @{
            IpAddress  = $vmIpAddress
            UserName   = $vmUserName
            UserPwd    = $vmUserPwd
            Proxy      = $Proxy
            K8sVersion = $kubernetesVersion
        }

        New-KubernetesNode @kubeNodeParameters

        &$addToKubeNode

        Invoke-Debian13NodeHardening -Stage cleanup -InstalledDistribution 'debian13' -UserName $vmUserName -UserPwd $vmUserPwd -IpAddress $vmIpAddress
    }

    $kubenodeBaseImageCreationParams = @{
        Proxy                = $Proxy
        DnsIpAddresses       = $DnsIpAddresses
        Hook                 = $setUpKubenode
        OutputPath           = $VmImageOutputPath
        VMMemoryStartupBytes = $VMMemoryStartupBytes
        VMProcessorCount     = $VMProcessorCount
        VMDiskSize           = $VMDiskSize
    }

    New-KubenodeBaseImage @kubenodeBaseImageCreationParams
}

function New-VmImageForControlPlaneNode {
    param (
        [string]$Hostname,
        [string]$IpAddress,
        [string]$GatewayIpAddress,
        [string]$DnsServers = $(throw 'Argument missing: DnsServers'),
        [parameter(Mandatory = $false, HelpMessage = 'The path to save the prepared base image.')]
        [string] $VmImageOutputPath = $(throw 'Argument missing: VmImageOutputPath'),
        [parameter(Mandatory = $false, HelpMessage = 'Startup Memory Size of VM')]
        [long]$VMMemoryStartupBytes,
        [parameter(Mandatory = $false, HelpMessage = 'Number of Virtual Processors for VM')]
        [long]$VMProcessorCount,
        [parameter(Mandatory = $false, HelpMessage = 'Virtual hard disk size of VM')]
        [uint64]$VMDiskSize,
        [string]$Proxy = '',
        [parameter(Mandatory = $false, HelpMessage = 'Enable Dynamic Memory')]
        [bool]$EnableDynamicMemory = $false,
        [parameter(Mandatory = $false, HelpMessage = 'Deletes the needed files to perform an offline installation')]
        [Boolean] $DeleteFilesForOfflineInstallation = $false,
        [parameter(Mandatory = $false, HelpMessage = 'Forces the installation online')]
        [Boolean] $ForceOnlineInstallation = $false
    )

    $kubenodeBaseImagePath = "$(Split-Path $VmImageOutputPath)\$(Get-KubenodeBaseFileName)"

    $isKubenodeBaseImageAlreadyAvailable = (Test-Path $kubenodeBaseImagePath)
    $isOnlineInstallation = (!$isKubenodeBaseImageAlreadyAvailable -or $ForceOnlineInstallation)

    if ($isOnlineInstallation -and $isKubenodeBaseImageAlreadyAvailable) {
        Remove-Item -Path $kubenodeBaseImagePath -Force
    }

    if (!(Test-Path -Path $kubenodeBaseImagePath)) {
        $vmImageForKubernetesNodeCreationParams = @{
            Proxy                = $Proxy
            DnsIpAddresses       = $DnsServers
            VmImageOutputPath    = $kubenodeBaseImagePath
            VMMemoryStartupBytes = $VMMemoryStartupBytes
            VMProcessorCount     = $VMProcessorCount
            VMDiskSize           = $VMDiskSize
        }
        New-VmImageForKubernetesNode @vmImageForKubernetesNodeCreationParams
    }

    $vmUserName = Get-DefaultUserNameKubeNode
    $vmUserPwd = Get-DefaultUserPwdKubeNode
    $vmNetworkInterfaceName = Get-NetworkInterfaceName

    $setUpAsMasterNode = {
        $supportForWSLParams = @{
            UserName             = $vmUserName
            UserPwd              = $vmUserPwd
            Hostname             = $Hostname
            IpAddress            = $IpAddress
            NetworkInterfaceName = $(Get-NetworkInterfaceName)
            NetworkMask          = '255.255.255.0'
            GatewayIpAddress     = $GatewayIpAddress
        }
        Edit-SupportForWSL @supportForWSLParams

        if ($EnableDynamicMemory) {
            $dynamicMemoryParams = @{
                UserName              = $vmUserName
                UserPwd               = $vmUserPwd
                IpAddress             = $IpAddress
                EnableDynamicMemory   = $EnableDynamicMemory
            }
            Set-HypervDynamicMemory @dynamicMemoryParams
        }
    }

    $kubemasterCreationParams = @{
        VMMemoryStartupBytes = $VMMemoryStartupBytes
        VMProcessorCount     = $VMProcessorCount
        VMDiskSize           = $VMDiskSize
        Hostname             = $Hostname
        IpAddress            = $IpAddress
        InterfaceName        = $vmNetworkInterfaceName
        DnsServers           = $DnsServers
        GatewayIpAddress     = $GatewayIpAddress
        InputPath            = $kubenodeBaseImagePath
        OutputPath           = $VmImageOutputPath
        Hook                 = $setUpAsMasterNode
    }
    New-KubemasterBaseImage @kubemasterCreationParams

    if ($DeleteFilesForOfflineInstallation) {
        Remove-Item -Path $kubenodeBaseImagePath -Force
    }
}

function New-LinuxVmImageForWorkerNode {
    param (
        [string]$Hostname,
        [string]$IpAddress,
        [string]$GatewayIpAddress,
        [string]$DnsServers,
        [parameter(Mandatory = $false, HelpMessage = 'The path to save the prepared base image.')]
        [string] $VmImageOutputPath = $(throw 'Argument missing: VmImageOutputPath'),
        [string]$Proxy = '',
        [parameter(Mandatory = $false, HelpMessage = 'Startup Memory Size of VM')]
        [long]$VMMemoryStartupBytes,
        [parameter(Mandatory = $false, HelpMessage = 'Number of Virtual Processors for VM')]
        [long]$VMProcessorCount,
        [parameter(Mandatory = $false, HelpMessage = 'Virtual hard disk size of VM')]
        [uint64]$VMDiskSize,
        [parameter(Mandatory = $false, HelpMessage = 'Deletes the needed files to perform an offline installation')]
        [Boolean] $DeleteFilesForOfflineInstallation = $false,
        [parameter(Mandatory = $false, HelpMessage = 'Forces the installation online')]
        [Boolean] $ForceOnlineInstallation = $false
    )

    $kubenodeBaseImagePath = "$(Split-Path $VmImageOutputPath)\$(Get-KubenodeBaseFileName)"

    $isKubenodeBaseImageAlreadyAvailable = (Test-Path $kubenodeBaseImagePath)
    $isOnlineInstallation = (!$isKubenodeBaseImageAlreadyAvailable -or $ForceOnlineInstallation)

    if ($isOnlineInstallation -and $isKubenodeBaseImageAlreadyAvailable) {
        Remove-Item -Path $kubenodeBaseImagePath -Force
    }

    if (!(Test-Path -Path $kubenodeBaseImagePath)) {
        $vmImageForKubernetesNodeCreationParams = @{
            Proxy                = $Proxy
            DnsIpAddresses       = $DnsServers
            VmImageOutputPath    = $kubenodeBaseImagePath
            VMMemoryStartupBytes = $VMMemoryStartupBytes
            VMProcessorCount     = $VMProcessorCount
            VMDiskSize           = $VMDiskSize
        }
        New-VmImageForKubernetesNode @vmImageForKubernetesNodeCreationParams
    }

    $vmUserName = Get-DefaultUserNameKubeNode
    $vmUserPwd = Get-DefaultUserPwdKubeNode
    $vmNetworkInterfaceName = Get-NetworkInterfaceName

    $remoteUser = "$vmUserName@$IpAddress"
    $remoteUserPwd = $vmUserPwd

    $setUpAsWorkerNode = {
        $executeInWorkerNode = {
            (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute 'sudo systemctl stop dnsmasq; sudo systemctl disable dnsmasq' -RemoteUser "$remoteUser" -RemoteUserPwd "$remoteUserPwd" -IgnoreErrors).Output | Write-Log
            (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute 'sudo chattr -i /etc/resolv.conf' -RemoteUser "$remoteUser" -RemoteUserPwd "$remoteUserPwd" -IgnoreErrors).Output | Write-Log
            (Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute "echo nameserver $(Get-ConfiguredIPControlPlane) | sudo tee /etc/resolv.conf" -RemoteUser "$remoteUser" -RemoteUserPwd "$remoteUserPwd" -IgnoreErrors).Output | Write-Log
        }

        $workerNodeParams = @{
            IpAddress = $IpAddress
            UserName  = $vmUserName
            UserPwd   = $vmUserPwd
            Hook      = $executeInWorkerNode
        }
        Set-UpWorkerNode @workerNodeParams
    }

    $kubeworkerCreationParams = @{
        VMMemoryStartupBytes = $VMMemoryStartupBytes
        VMProcessorCount     = $VMProcessorCount
        VMDiskSize           = $VMDiskSize
        Hostname             = $Hostname
        IpAddress            = $IpAddress
        InterfaceName        = $vmNetworkInterfaceName
        DnsServers           = $DnsServers
        GatewayIpAddress     = $GatewayIpAddress
        InputPath            = $kubenodeBaseImagePath
        OutputPath           = $VmImageOutputPath
        Hook                 = $setUpAsWorkerNode
    }
    New-KubeworkerBaseImage @kubeworkerCreationParams

    if ($DeleteFilesForOfflineInstallation) {
        Remove-Item -Path $kubenodeBaseImagePath -Force
    }

}

<#
.Description
CopyDotFile copy dot files for bash processing to master VM.
#>
function CopyDotFile($SourcePath, $DotFile,
    [Parameter(Mandatory = $false)]
    [string]$RemoteUser,
    [Parameter(Mandatory = $false)]
    [string]$RemoteUserPwd) {
    Write-Log "copying $SourcePath$DotFile to VM..."
    $source = "$SourcePath$DotFile"
    if (Test-Path($source)) {
        $target = "$DotFile.temp"
        $userName = $RemoteUser.Substring(0, $RemoteUser.IndexOf('@'))
        Copy-ToControlPlaneViaUserAndPwd -Source $source -Target $target
        (Invoke-CmdOnControlPlaneViaUserAndPwd "sed 's/\r//g' $DotFile.temp > ~/$DotFile" -RemoteUser "$RemoteUser" -RemoteUserPwd "$RemoteUserPwd").Output | Write-Log
        (Invoke-CmdOnControlPlaneViaUserAndPwd "sudo chown -R $userName ~/$DotFile" -RemoteUser "$RemoteUser" -RemoteUserPwd "$RemoteUserPwd").Output | Write-Log
        (Invoke-CmdOnControlPlaneViaUserAndPwd "rm $DotFile.temp" -RemoteUser "$RemoteUser" -RemoteUserPwd "$RemoteUserPwd").Output | Write-Log
    }
}

<#
.Description
InstallAptPackages install apt package to master VM.
#>
function InstallAptPackages {
    param (
        [Parameter(Mandatory)]
        [string] $FriendlyName,
        [Parameter(Mandatory)]
        [string] $Packages,
        [Parameter(Mandatory = $false)]
        [string] $TestExecutable = '',
        [string] $UserName = $(throw 'Argument missing: UserName'),
        [string] $UserPwd = '',
        [string] $IpAddress = $(throw 'Argument missing: IpAddress')
    )

    $remoteUser = "$UserName@$IpAddress"

    Write-Log "installing needed apt packages for $FriendlyName..."
    $installCmd = "sudo DEBIAN_FRONTEND=noninteractive apt-get install -qq --yes --allow-change-held-packages --fix-missing $Packages"
    $repairCmd = 'sudo apt --fix-broken install'
    if ([string]::IsNullOrWhiteSpace($UserPwd)) {
        (Invoke-CmdOnVmViaSSHKey $installCmd -Retries 2 -Timeout 2 -UserName $UserName -IpAddress $IpAddress -RepairCmd $repairCmd).Output | Write-Log
    }
    else {
        (Invoke-CmdOnControlPlaneViaUserAndPwd $installCmd -Retries 2 -Timeout 2 -RemoteUser "$remoteUser" -RemoteUserPwd "$UserPwd" -RepairCmd $repairCmd).Output | Write-Log
    }

    if ($TestExecutable -ne '') {
        $testCmd = "which $TestExecutable"
        if ([string]::IsNullOrWhiteSpace($UserPwd)) {
            $exeInstalled = (Invoke-CmdOnVmViaSSHKey $testCmd -UserName $UserName -IpAddress $IpAddress).Output
        }
        else {
            $exeInstalled = (Invoke-CmdOnControlPlaneViaUserAndPwd $testCmd -RemoteUser "$remoteUser" -RemoteUserPwd "$UserPwd").Output
        }
        if (!($exeInstalled -match "/bin/$TestExecutable")) {
            throw "'$FriendlyName' was not installed correctly"
        }
    }
}

<#
.Description
AddAptRepo add repository for apt in master VM.
#>
function AddAptRepo {
    param (
        [Parameter(Mandatory = $false)]
        [string]$RepoKeyUrl = '',
        [Parameter(Mandatory)]
        [string]$RepoDebString,
        [Parameter(Mandatory = $false)]
        [string]$ProxyApt = '',
        [Parameter(Mandatory = $false)]
        [string]$RemoteUser,
        [Parameter(Mandatory = $false)]
        [string]$RemoteUserPwd
    )
    Write-Log "adding apt-repository '$RepoDebString' with proxy '$ProxyApt' from '$RepoKeyUrl'"
    if ($RepoKeyUrl -ne '') {
        if ($ProxyApt -ne '') {
            (Invoke-CmdOnControlPlaneViaUserAndPwd "curl --retry 3 --retry-connrefused -s  $RepoKeyUrl --proxy $ProxyApt | sudo apt-key add - 2>&1" -RemoteUser "$RemoteUser" -RemoteUserPwd "$RemoteUserPwd").Output | Write-Log
        }
        else {
            (Invoke-CmdOnControlPlaneViaUserAndPwd "curl --retry 3 --retry-connrefused -fsSL $RepoKeyUrl | sudo apt-key add - 2>&1" -RemoteUser "$RemoteUser" -RemoteUserPwd "$RemoteUserPwd").Output | Write-Log
        }
        if ($LASTEXITCODE -ne 0) { throw "adding repo '$RepoDebString' failed. Aborting." }
    }
    (Invoke-CmdOnControlPlaneViaUserAndPwd "sudo add-apt-repository '$RepoDebString' 2>&1" -RemoteUser "$RemoteUser" -RemoteUserPwd "$RemoteUserPwd").Output | Write-Log
    if ($LASTEXITCODE -ne 0) { throw "adding repo '$RepoDebString' failed. Aborting." }
}

function Import-SpecificDistroSettingsModule {
    param (
        [string] $ModulePath = $(throw 'Argument missing: ModulePath')
    )
    Import-Module $ModulePath
}

function Remove-VmImageForControlPlaneNode {
    Clear-ProvisioningArtifacts
}

function New-WslRootfsForControlPlaneNode {
    param (
        [string] $VmImageInputPath = $(throw 'Argument missing: VmImageInputPath'),
        [parameter(Mandatory = $false, HelpMessage = 'The path to save the prepared rootfs file.')]
        [string] $RootfsFileOutputPath = $(throw 'Argument missing: RootfsFileOutputPath'),
        [string]$Proxy = '',
        [parameter(Mandatory = $false, HelpMessage = 'Startup Memory Size of VM')]
        [long]$VMMemoryStartupBytes,
        [parameter(Mandatory = $false, HelpMessage = 'Number of Virtual Processors for VM')]
        [long]$VMProcessorCount,
        [parameter(Mandatory = $false, HelpMessage = 'Virtual hard disk size of VM')]
        [uint64]$VMDiskSize
    )

    $kubenodeBaseImagePath = "$(Split-Path $VmImageInputPath)\$(Get-KubenodeBaseFileName)"

    if (!(Test-Path -Path $kubenodeBaseImagePath)) {
        $vmImageForKubernetesNodeCreationParams = @{
            VmImageOutputPath    = $kubenodeBaseImagePath
            Proxy                = $Proxy
            VMDiskSize           = $VMDiskSize
            VMMemoryStartupBytes = $VMMemoryStartupBytes
            VMProcessorCount     = $VMProcessorCount
        }
        New-VmImageForKubernetesNode @vmImageForKubernetesNodeCreationParams
    }

    $vhdxToRootfsCreationParams = @{
        KubenodeBaseImagePath = $kubenodeBaseImagePath
        SourceVhdxPath        = $VmImageInputPath
        TargetRootfsFilePath  = $RootfsFileOutputPath
        VMDiskSize            = $VMDiskSize
        VMMemoryStartupBytes  = $VMMemoryStartupBytes
        VMProcessorCount      = $VMProcessorCount
    }
    Convert-VhdxToRootfs @vhdxToRootfsCreationParams
}

function Invoke-CmdOnVmWithSSHPwd {
    param (
        [string]$Command = $(throw 'Argument missing: Command'),
        [string]$IpAddress = $(throw 'Argument missing: IpAddress'),
        [string]$UserName = $(throw 'Argument missing: UserName'),
        [Parameter(Mandatory = $false)]
        [string]$UserPwd,
        [Parameter(Mandatory = $false)]
        [uint16]$ExecutionTimeoutSeconds = 0,
        [Parameter(Mandatory = $false)]
        [switch]$IgnoreErrors = $false,
        [Parameter(Mandatory = $false)]
        [uint16]$Retries = 0
    )
    # Dispatches via password auth (plink.exe) when UserPwd is provided, SSH key auth (ssh.exe) otherwise.
    # ExecutionTimeoutSeconds only applies to the SSH key path.
    if (![string]::IsNullOrWhiteSpace($UserPwd)) {
        $remoteUser = "$UserName@$IpAddress"
        return Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $Command -RemoteUser $remoteUser -RemoteUserPwd $UserPwd -IgnoreErrors:$IgnoreErrors -Retries $Retries
    }
    else {
        return Invoke-CmdOnVmViaSSHKey -CmdToExecute $Command -UserName $UserName -IpAddress $IpAddress -ExecutionTimeoutSeconds $ExecutionTimeoutSeconds -IgnoreErrors:$IgnoreErrors -Retries $Retries
    }
}

function Set-ProxySettingsOnKubenode {
    param (
        [parameter(Mandatory = $true, HelpMessage = 'The HTTP proxy')]
        [AllowEmptyString()]
        [string] $ProxySettings,
        [Parameter(Mandatory = $false)]
        [string] $IpAddress = $(throw 'Argument missing: IpAddress'),
        [string] $UserName = $(throw 'Argument missing: UserName')

    )

    Set-ProxySettingsForApt -ProxySettings $ProxySettings -IpAddress $IpAddress -UserName $UserName
    Set-ProxySettingsForContainerRuntime -ProxySettings $ProxySettings -IpAddress $IpAddress -UserName $UserName
    Set-ProxySettingsForContainers -ProxySettings $ProxySettings -IpAddress $IpAddress -UserName $UserName

    (Invoke-CmdOnVmViaSSHKey 'sudo systemctl daemon-reload' -UserName $UserName -IpAddress $IpAddress).Output | Write-Log
    (Invoke-CmdOnVmViaSSHKey "sudo systemctl restart $(Get-LinuxContainerRuntimeServiceName)" -UserName $UserName -IpAddress $IpAddress).Output | Write-Log
}

function Remove-ProxySettingsOnKubenode {
    param (
        [string] $IpAddress = $(throw 'Argument missing: IpAddress'),
        [string] $UserName = $(throw 'Argument missing: UserName'),
        [Parameter(Mandatory = $false)]
        [string] $UserPwd,
        [Parameter(Mandatory = $false)]
        [uint16]$CommandExecutionTimeoutSeconds = 0
    )

    $proxySettings = ''
    Set-ProxySettingsForApt -ProxySettings $proxySettings -IpAddress $IpAddress -UserName $UserName -UserPwd $UserPwd -CommandExecutionTimeoutSeconds $CommandExecutionTimeoutSeconds
    Set-ProxySettingsForContainerRuntime -ProxySettings $proxySettings -IpAddress $IpAddress -UserName $UserName -UserPwd $UserPwd -CommandExecutionTimeoutSeconds $CommandExecutionTimeoutSeconds
    Set-ProxySettingsForContainers -ProxySettings $proxySettings -IpAddress $IpAddress -UserName $UserName -UserPwd $UserPwd -CommandExecutionTimeoutSeconds $CommandExecutionTimeoutSeconds

    (Invoke-CmdOnVmWithSSHPwd -Command 'sudo systemctl daemon-reload' -IpAddress $IpAddress -UserName $UserName -UserPwd $UserPwd -ExecutionTimeoutSeconds $CommandExecutionTimeoutSeconds).Output | Write-Log
    # also runs on a node image, where no runtime is selected: a runtime that is not running stays stopped
    $runtimeServiceNames = @(Get-SupportedLinuxContainerRuntimes | ForEach-Object { Get-LinuxContainerRuntimeServiceName -Runtime $_ }) -join ' '
    $restartRunningRuntimesCmd = "for service in $runtimeServiceNames; do if systemctl is-active --quiet `$service; then sudo systemctl restart `$service; fi; done"
    (Invoke-CmdOnVmWithSSHPwd -Command $restartRunningRuntimesCmd -IpAddress $IpAddress -UserName $UserName -UserPwd $UserPwd -ExecutionTimeoutSeconds $CommandExecutionTimeoutSeconds).Output | Write-Log
}

function Set-ProxySettingsForApt {
    param (
        [parameter(Mandatory = $true, HelpMessage = 'The HTTP proxy')]
        [AllowEmptyString()]
        [string] $ProxySettings,
        [Parameter(Mandatory = $false)]
        [string] $IpAddress = $(throw 'Argument missing: IpAddress'),
        [string] $UserName = $(throw 'Argument missing: UserName'),
        [Parameter(Mandatory = $false)]
        [string] $UserPwd,
        [Parameter(Mandatory = $false)]
        [uint16]$CommandExecutionTimeoutSeconds = 0

    )

    $removeProxySettings = [string]::IsNullOrWhiteSpace($ProxySettings)
    if ($removeProxySettings) {
        Write-Log 'The passed proxy settings are null, empty or contains only white spaces --> eventually set proxy settings will be removed'
    }

    # packages
    if ($removeProxySettings) {
        Write-Log 'Delete proxy settings for package tool'
        (Invoke-CmdOnVmWithSSHPwd -Command 'sudo rm -f /etc/apt/apt.conf.d/proxy.conf' -UserName $UserName -IpAddress $IpAddress -UserPwd $UserPwd -ExecutionTimeoutSeconds $CommandExecutionTimeoutSeconds).Output | Write-Log
    }
    else {
        Write-Log 'Set proxy settings for package tool'
        (Invoke-CmdOnVmViaSSHKey 'sudo touch /etc/apt/apt.conf.d/proxy.conf' -UserName $UserName -IpAddress $IpAddress).Output | Write-Log
        if ($PSVersionTable.PSVersion.Major -gt 5) {
            (Invoke-CmdOnVmViaSSHKey "echo Acquire::http::Proxy \""$ProxySettings\""\; | sudo tee -a /etc/apt/apt.conf.d/proxy.conf" -UserName $UserName -IpAddress $IpAddress).Output | Write-Log
        }
        else {
            (Invoke-CmdOnVmViaSSHKey "echo Acquire::http::Proxy \\\""$ProxySettings\\\""\; | sudo tee -a /etc/apt/apt.conf.d/proxy.conf" -UserName $UserName -IpAddress $IpAddress).Output | Write-Log
        }
    }
}

function Set-ProxySettingsForContainerRuntime {
    param (
        [parameter(Mandatory = $true, HelpMessage = 'The HTTP proxy')]
        [AllowEmptyString()]
        [string] $ProxySettings,
        [Parameter(Mandatory = $false)]
        [string] $IpAddress = $(throw 'Argument missing: IpAddress'),
        [string] $UserName = $(throw 'Argument missing: UserName'),
        [Parameter(Mandatory = $false)]
        [string] $UserPwd,
        [Parameter(Mandatory = $false)]
        [uint16]$CommandExecutionTimeoutSeconds = 0

    )

    $removeProxySettings = [string]::IsNullOrWhiteSpace($ProxySettings)
    if ($removeProxySettings) {
        Write-Log 'The passed proxy settings are null, empty or contains only white spaces --> eventually set proxy settings will be removed'
    }

    # Container runtime
    if ($removeProxySettings) {
        Write-Log 'Delete proxy settings for container runtime'
        # a node image carries both runtimes and must not keep the settings of either
        $proxyDropIns = @(foreach ($runtime in (Get-SupportedLinuxContainerRuntimes)) {
                foreach ($service in (Get-LinuxContainerRuntimeServiceNames -Runtime $runtime)) { "/etc/systemd/system/$service.service.d/http-proxy.conf" }
            }) -join ' '
        (Invoke-CmdOnVmWithSSHPwd -Command "sudo rm -f $proxyDropIns" -UserName $UserName -IpAddress $IpAddress -UserPwd $UserPwd -ExecutionTimeoutSeconds $CommandExecutionTimeoutSeconds).Output | Write-Log
    }
    else {
        Write-Log 'Set proxy settings for container runtime'
        foreach ($service in (Get-LinuxContainerRuntimeServiceNames)) {
            $proxyDropIn = "/etc/systemd/system/$service.service.d/http-proxy.conf"
            (Invoke-CmdOnVmViaSSHKey "sudo mkdir -p /etc/systemd/system/$service.service.d" -UserName $UserName -IpAddress $IpAddress).Output | Write-Log
            (Invoke-CmdOnVmViaSSHKey "sudo touch $proxyDropIn" -UserName $UserName -IpAddress $IpAddress).Output | Write-Log
            (Invoke-CmdOnVmViaSSHKey "echo [Service] | sudo tee $proxyDropIn" -UserName $UserName -IpAddress $IpAddress).Output | Write-Log
            (Invoke-CmdOnVmViaSSHKey "echo Environment=\'HTTP_PROXY=$ProxySettings\' | sudo tee -a $proxyDropIn" -UserName $UserName -IpAddress $IpAddress).Output | Write-Log
            (Invoke-CmdOnVmViaSSHKey "echo Environment=\'HTTPS_PROXY=$ProxySettings\' | sudo tee -a $proxyDropIn" -UserName $UserName -IpAddress $IpAddress).Output | Write-Log
            (Invoke-CmdOnVmViaSSHKey "echo Environment=\'http_proxy=$ProxySettings\' | sudo tee -a $proxyDropIn" -UserName $UserName -IpAddress $IpAddress).Output | Write-Log
            (Invoke-CmdOnVmViaSSHKey "echo Environment=\'https_proxy=$ProxySettings\' | sudo tee -a $proxyDropIn" -UserName $UserName -IpAddress $IpAddress).Output | Write-Log
            (Invoke-CmdOnVmViaSSHKey "echo Environment=\'no_proxy=.local\' | sudo tee -a $proxyDropIn" -UserName $UserName -IpAddress $IpAddress).Output | Write-Log
        }
    }
}

function Set-ProxySettingsForContainers {
    param (
        [parameter(Mandatory = $true, HelpMessage = 'The HTTP proxy')]
        [AllowEmptyString()]
        [string] $ProxySettings,
        [Parameter(Mandatory = $false)]
        [string] $IpAddress = $(throw 'Argument missing: IpAddress'),
        [string] $UserName = $(throw 'Argument missing: UserName'),
        [Parameter(Mandatory = $false)]
        [string] $UserPwd,
        [Parameter(Mandatory = $false)]
        [uint16]$CommandExecutionTimeoutSeconds = 0

    )

    $removeProxySettings = [string]::IsNullOrWhiteSpace($ProxySettings)
    if ($removeProxySettings) {
        Write-Log 'The passed proxy settings are null, empty or contains only white spaces --> eventually set proxy settings will be removed'
    }

    # Containers
    if ($removeProxySettings) {
        Write-Log 'Delete proxy settings for containers'
        (Invoke-CmdOnVmWithSSHPwd -Command 'sudo rm -f /etc/containers/containers.conf' -UserName $UserName -IpAddress $IpAddress -UserPwd $UserPwd -ExecutionTimeoutSeconds $CommandExecutionTimeoutSeconds).Output | Write-Log
    }
    else {
        Write-Log 'Set proxy settings for containers'
        (Invoke-CmdOnVmViaSSHKey 'echo [engine] | sudo tee /etc/containers/containers.conf' -UserName $UserName -IpAddress $IpAddress).Output | Write-Log
        if ($PSVersionTable.PSVersion.Major -gt 5) {
            (Invoke-CmdOnVmViaSSHKey "echo env = [\""https_proxy=$ProxySettings\""] | sudo tee -a /etc/containers/containers.conf" -UserName $UserName -IpAddress $IpAddress).Output | Write-Log
        }
        else {
            (Invoke-CmdOnVmViaSSHKey "echo env = [\\\""https_proxy=$ProxySettings\\\""] | sudo tee -a /etc/containers/containers.conf" -UserName $UserName -IpAddress $IpAddress).Output | Write-Log
        }
    }
}

function Get-BaseDirectoryOfKubenodeDebPackagesOnWindowsHost {
    return $baseDirectoryOfKubenodeDebPackagesOnWindowsHost
}

function Get-DirectoryOfKubenodeImagesOnWindowsHost {
    param([string] $Architecture = '')
    if ([string]::IsNullOrWhiteSpace($Architecture)) {
        return $directoryOfKubenodeImagesOnWindowsHost
    }
    return Join-Path $directoryOfKubenodeImagesOnWindowsHost $Architecture
}

function Get-DirectoryOfLinuxNodeArtifactsOnWindowsHost {
    return $directoryOfLinuxNodeArtifactsOnWindowsHost
}

function Get-PathOfLinuxNodeArtifactsPackageOnWindowsHost {
    return $pathOfLinuxNodeArtifactsPackageOnWindowsHost
}

function Update-CoreDNSConfigurationviaSSH {
    Write-Log 'Correct CoreDNS configuration on cluster'
    $UserName = Get-DefaultUserNameKubeNode
    $IpAddress = Get-ConfiguredIPControlPlane
    $executeRemoteCommand = {
        param(
            $command = $(throw 'Argument missing: Command'),
            [uint16]$Retries = 0,
            [switch]$IgnoreErrors = $false
        )
        (Invoke-CmdOnVmViaSSHKey -CmdToExecute $command -UserName $UserName -IpAddress $IpAddress -Retries $Retries -IgnoreErrors:$IgnoreErrors).Output | Write-Log
    }

    # exchange securitycontext for coredns to allow it to run on port 53
    &$executeRemoteCommand "kubectl get deployment coredns -n kube-system -o yaml | sed '/^\s*securityContext: {}/c\      securityContext:\n        sysctls:\n        - name: net.ipv4.ip_unprivileged_port_start\n          value: `"`"53`"`"' | kubectl apply -f -"

}

function Get-LinuxScriptPath {
    param (
        [string]$InstalledDistribution='debian13'
    )
    $installationPath = Get-KubePath
    # Map OS to script filename
    $osScriptMap = @{
        'debian12'   = "$installationPath\cfg\nodeextension\debian12\scripts"
        'debian13'   = "$installationPath\cfg\nodeextension\debian13\scripts"
    }
    # Get base script name from OS
    $scriptPath = $osScriptMap[$InstalledDistribution]
    if (!$scriptPath) {
        throw "Unsupported OS for proxy setup: $InstalledDistribution"
    }
    if (!(Test-Path $scriptPath)) {
        throw "Proxy setup script not found: $scriptPath"
    }
    return $scriptPath
}

function Invoke-Debian13NodeHardening {
    param (
        [Parameter(Mandatory = $true)]
        [ValidateSet('prepare', 'cleanup')]
        [string]$Stage,
        [Parameter(Mandatory = $true)]
        [string]$InstalledDistribution,
        [Parameter(Mandatory = $true)]
        [string]$UserName,
        [Parameter(Mandatory = $true)]
        [string]$IpAddress,
        [string]$UserPwd = ''
    )

    if ($InstalledDistribution -ne 'debian13') {
        return
    }

    $scriptPath = "$(Get-LinuxScriptPath -InstalledDistribution $InstalledDistribution)\harden-node.sh"
    Invoke-RemoteScript -LocalScriptPath $scriptPath -UserName $UserName -IpAddress $IpAddress `
        -UserPwd $UserPwd -Arguments @($Stage) -Retries 0 -CleanupAfterExecution -ErrorAction Stop
}

function Invoke-RemoteScript {
    param (
        [Parameter(Mandatory = $true)]
        [string]$LocalScriptPath,
        
        [Parameter(Mandatory = $true)]
        [string]$UserName,
        
        [Parameter(Mandatory = $true)]
        [string]$IpAddress,
        
        [string]$UserPwd = '',
        
        [string[]]$Arguments = @(),
        
        [switch]$CleanupAfterExecution,
        
        [uint16]$Retries = 3,

        # Opt-in flag (currently used by the Ceph storage addon) that adds a start marker,
        # per-line output logging and an execution-duration line. Left off by default so all
        # other callers keep their original single 'Script output:' log line behavior.
        [switch]$DetailedLogging,

        # Index of the argument in Arguments that holds a secret (e.g. a registry token). The secret is
        # written to a file in a private directory on the remote computer and the script receives the
        # path of that file instead, so the secret appears neither in logs nor in the remote process list.
        # The directory is removed after the script has run, also when it fails.
        [ValidateRange(-1, [int]::MaxValue)]
        [int]$SecretArgumentIndex = -1
    )
    
    # Generate remote script path (always /tmp), using the original script filename
    $RemoteScriptPath = "/tmp/$(Split-Path -Leaf $LocalScriptPath)"
    
    if (!(Test-Path $LocalScriptPath)) {
        throw "Local script not found: $LocalScriptPath"
    }

    if ($SecretArgumentIndex -ge $Arguments.Count) {
        throw "Secret argument index $SecretArgumentIndex is out of range for $($Arguments.Count) argument(s)"
    }
    
    Write-Log "Copying script to remote: $RemoteScriptPath"
    
    # Copy script to remote - use password auth if available (e.g. fresh VM not yet having the SSH key),
    # otherwise fall back to SSH key (e.g. control-plane or already-provisioned node).
    if (![string]::IsNullOrWhiteSpace($UserPwd)) {
        Copy-ToRemoteComputerViaUserAndPwd -Source $LocalScriptPath -Target $RemoteScriptPath -IpAddress $IpAddress -UserName $UserName -UserPwd $UserPwd
    } else {
        Copy-ToRemoteComputerViaSshKey -Source $LocalScriptPath -Target $RemoteScriptPath -UserName $UserName -IpAddress $IpAddress
    }
    
    # Make executable and run (supports both SSH key and password auth for command execution)
    $remoteUser = "$UserName@$IpAddress"
    $executeRemoteCommand = {
        param($Command)

        $execution = $null
        if ([string]::IsNullOrWhiteSpace($UserPwd)) {
            $execution = Invoke-CmdOnVmViaSSHKey -CmdToExecute $Command -UserName $UserName -IpAddress $IpAddress -Retries $Retries
        }
        else {
            $execution = Invoke-CmdOnControlPlaneViaUserAndPwd -CmdToExecute $Command -RemoteUser "$remoteUser" -RemoteUserPwd "$UserPwd" -Retries $Retries
        }

        if (-not $execution.Success) {
            $executionOutput = ($execution.Output | Out-String).Trim()
            if ([string]::IsNullOrWhiteSpace($executionOutput)) {
                throw "Remote command failed: $Command"
            }

            throw "Remote command failed: $Command`n$executionOutput"
        }

        return $execution.Output
    }
    
    # Strip Windows CRLF line endings (\r) before executing - scripts copied from Windows
    # may have \r\n endings which cause bash to fail finding the interpreter in the shebang line.
    &$executeRemoteCommand "sed -i 's/\r//' $RemoteScriptPath" | Out-Null

    $scriptArguments = @($Arguments)
    $remoteSecretDirectory = $null
    try {
        if ($SecretArgumentIndex -ge 0) {
            # The directory name is random and the directory is only accessible by the remote user.
            $remoteSecretDirectory = "/tmp/k2s-secret-$([guid]::NewGuid().ToString('N'))"
            $remoteSecretFile = "$remoteSecretDirectory/secret"
            &$executeRemoteCommand "mkdir -p -m 700 $remoteSecretDirectory" | Out-Null

            $localSecretFile = [System.IO.Path]::GetTempFileName()
            try {
                [System.IO.File]::WriteAllText($localSecretFile, $scriptArguments[$SecretArgumentIndex], [System.Text.UTF8Encoding]::new($false))
                if (![string]::IsNullOrWhiteSpace($UserPwd)) {
                    Copy-ToRemoteComputerViaUserAndPwd -Source $localSecretFile -Target $remoteSecretFile -IpAddress $IpAddress -UserName $UserName -UserPwd $UserPwd
                } else {
                    Copy-ToRemoteComputerViaSshKey -Source $localSecretFile -Target $remoteSecretFile -UserName $UserName -IpAddress $IpAddress
                }
            }
            finally {
                Remove-Item -Path $localSecretFile -Force -ErrorAction SilentlyContinue
            }

            $scriptArguments[$SecretArgumentIndex] = $remoteSecretFile
        }

        # Build command with arguments. Each argument is passed as a single-quoted shell word; embedded single
        # quotes are written as '\'' so that no argument can terminate its quoting and inject shell code.
        $argumentString = if ($scriptArguments.Count -gt 0) {
            ($scriptArguments | ForEach-Object { "'" + ([string]$_).Replace("'", "'\''") + "'" }) -join ' '
        } else {
            ""
        }

        Write-Log "Executing remote script: $RemoteScriptPath $argumentString"

        if ($DetailedLogging) {
            $scriptLeafName = Split-Path -Leaf $RemoteScriptPath
            Write-Log "[RemoteScript:$scriptLeafName] Execution started"
            $remoteExecStopwatch = [System.Diagnostics.Stopwatch]::StartNew()

            $result = &$executeRemoteCommand "chmod +x $RemoteScriptPath && $RemoteScriptPath $argumentString"

            $remoteExecStopwatch.Stop()

            # Log the captured remote output line-by-line so each line becomes its own timestamped log
            # entry (far easier to read and correlate than the single bulk 'Script output:' line).
            # NOTE: the remote command's stdout is only available after the script returns, so these
            # timestamps reflect log-write time on the Windows host, not the instant each line was produced
            # on the remote node. The '[RemoteScript:<name>] completed in <n>s' line below is therefore the
            # authoritative measure of how long the remote step actually took.
            $remoteOutputLines = ($result | Out-String) -split "`n" | ForEach-Object { $_.TrimEnd("`r") }
            $hasRemoteOutput = $false
            foreach ($remoteLine in $remoteOutputLines) {
                if (-not [string]::IsNullOrWhiteSpace($remoteLine)) {
                    Write-Log "[RemoteScript:$scriptLeafName] $remoteLine"
                    $hasRemoteOutput = $true
                }
            }
            if (-not $hasRemoteOutput) {
                Write-Log "[RemoteScript:$scriptLeafName] (no output)"
            }

            Write-Log "[RemoteScript:$scriptLeafName] completed in $([math]::Round($remoteExecStopwatch.Elapsed.TotalSeconds, 1))s"
        }
        else {
            $result = &$executeRemoteCommand "chmod +x $RemoteScriptPath && $RemoteScriptPath $argumentString"

            Write-Log "Script output: $result"
        }
    }
    finally {
        if ($null -ne $remoteSecretDirectory) {
            try {
                &$executeRemoteCommand "rm -rf $remoteSecretDirectory" | Out-Null
            }
            catch {
                Write-Log "[RemoteScript] Could not remove the secret directory '$remoteSecretDirectory' on '$IpAddress': $($_.Exception.Message)"
            }
        }
    }
    
    # Cleanup
    if ($CleanupAfterExecution) {
        Write-Log "Cleaning up remote script: $RemoteScriptPath"
        &$executeRemoteCommand "rm $RemoteScriptPath"
    }
    
    return $result
}

function Get-KubernetesPackageCachePath {
    <#
    .SYNOPSIS
    Returns the path where Kubernetes packages are cached on Windows.
    
    .DESCRIPTION
    This path is used to cache packages downloaded on Windows before they're
    copied to Linux VMs. If packages exist here, they are automatically used
    instead of downloading them on the Linux VM (offline scenario).
    
    .EXAMPLE
    $cachePath = Get-KubernetesPackageCachePath
    #>
    return $baseDirectoryOfKubenodeDebPackagesOnWindowsHost
}

function Get-BuildahPackageCachePath {
    <#
    .SYNOPSIS
    Returns the path where buildah packages are cached on Windows.
    #>
    return (Join-Path (Get-KubernetesPackageCachePath) $buildahDebPackagesDirectory)
}

Export-ModuleMember -Function New-VmImageForControlPlaneNode,
New-LinuxVmImageForWorkerNode,
Get-KubernetesArtifactsFromInternet,
Get-BuildahDebPackagesFromInternet,
Remove-VmImageForControlPlaneNode,
Import-SpecificDistroSettingsModule,
New-WslRootfsForControlPlaneNode,
Set-ProxySettingsOnKubenode,
Remove-ProxySettingsOnKubenode,
Get-KubenodeBaseFileName,
Install-KubernetesArtifacts,
Remove-KubernetesArtifacts,
Copy-KubernetesImagesFromControlPlaneToRemoteComputer,
Add-KubernetesArtifactsToRemoteComputer,
Get-KubernetesImages,
Get-FlannelImages,
Get-NvidiaGpuDebPackagesFromInternet,
Get-GpuContainerImages,
Get-KubernetesDebPackagesPath,
Get-BuildahDebPackagesPath,
Add-BuildahArtifactsToRemoteComputer,
Install-BuildahDebPackages,
Set-UpComputerBeforeProvisioning,
Copy-DebPackagesFromControlPlaneToWindowsHost,
Get-InstalledDistribution,
Get-RemoteArchitecture,
Get-BaseDirectoryOfKubenodeDebPackagesOnWindowsHost,
Get-DirectoryOfKubenodeImagesOnWindowsHost,
Get-DirectoryOfLinuxNodeArtifactsOnWindowsHost,
Get-PathOfLinuxNodeArtifactsPackageOnWindowsHost,
Copy-KubernetesImagesFromControlPlaneNodeToWindowsHost,
Update-CoreDNSConfigurationviaSSH,
Set-K2sLinuxKubeletOverride,
Set-UpMasterNode,
Set-HypervDynamicMemory,
Get-LinuxScriptPath,
Invoke-Debian13NodeHardening,
Invoke-RemoteScript,
Get-KubernetesPackageCachePath,
Get-BuildahPackageCachePath,
Get-CrioOfflineImageRetentionCommands,
Set-CrioOfflineImageRetention,
Export-SystemImageArchivesToWindowsHost,
Get-ContainerdArtifactsPath,
Add-ContainerdArtifactsToRemoteComputer,
Install-ContainerdArtifacts,
Add-ContainerdRegistryMirrors,
Set-LinuxContainerRuntimeOnKubenode,
Assert-NoForeignContainerdOnLinuxNode,
Invoke-ClusterIPWebhookAuthCommand,
Assert-ClusterIPWebhookAuthResult,
Assert-ClusterIPWebhookVerifyResult,
Test-ClusterIPWebhookAuthRunActive
