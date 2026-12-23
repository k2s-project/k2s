# SPDX-FileCopyrightText: © 2024 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

#Requires -RunAsAdministrator

$configModule = "$PSScriptRoot\..\..\..\..\infra\k2s.infra.module\config\config.module.psm1"
$pathModule = "$PSScriptRoot\..\..\..\..\infra\k2s.infra.module\path\path.module.psm1"
$logModule = "$PSScriptRoot\..\..\..\..\infra\k2s.infra.module\log\log.module.psm1"
$registryModule = "$PSScriptRoot\..\..\..\..\cluster\k2s.cluster.module\image\registry\registry.module.psm1"
$ctrModule = "$PSScriptRoot\..\..\..\..\infra\k2s.infra.module\ctr\ctr.module.psm1"
Import-Module $logModule, $pathModule, $configModule, $registryModule, $ctrModule

#Import all modules under artifacts for downloading
Get-ChildItem -Path "$PSScriptRoot\artifacts\" -Filter '*.psm1' -Recurse | Where-Object { $_.FullName -ne "$PSCommandPath" } | Foreach-Object { Import-Module $_.FullName }

$kubePath = Get-KubePath
$kubeBinPath = Get-KubeBinPath

# download
$downloadsDirectory = "$kubeBinPath\downloads" #e.g. c:\k\bin\downloads

# windows node artifacts
$windowsNodeArtifactsDownloadsDirectory = "$downloadsDirectory\windowsnode" #e.g. c:\k\bin\downloads\windowsnode

# used for install
$windowsNodeArtifactsDirectory = "$kubeBinPath\windowsnode" #e.g. c:\k\bin\windowsnode

# windows node artifacts zip file
$windowsNodeArtifactsZipFileName = 'WindowsNodeArtifacts.zip'
$windowsNodeArtifactsZipFilePath = "$kubeBinPath\$windowsNodeArtifactsZipFileName"

# Windows images
$windowsNode_ImagesDirectory = 'images'


$ErrorActionPreference = 'Stop'

function Get-StringFromText([string]$text, [string]$searchPattern) {
    [regex]$rx = $searchPattern
    $foundValue = ''
    $result = $rx.match($text)
    if ($result.Success -and $result.Groups.Count -gt 1) {
        $foundValue = $result.Groups[1].Value
    }
    return $foundValue
}

function Get-ContainerdHostsDir {
    return "$(Get-SystemDriveLetter):\etc\containerd\certs.d"
}

function Initialize-ContainerdMirrorRegistries {
    $mirrorRegistries = Get-MirrorRegistries
    if ($null -eq $mirrorRegistries -or @($mirrorRegistries).Count -eq 0) {
        return
    }

    Write-Log '[RegistryMirror] Configuring containerd mirror registries before Windows image download'
    foreach ($registry in $mirrorRegistries) {
        Set-ContainerdRegistry -Name $registry.registry -Https -SkipVerify -Mirror $registry.mirror -Server $registry.server
    }
}

function Invoke-NerdctlImagePull {
    param(
        [Parameter(Mandatory = $true)]
        [string] $NerdctlExe,
        [Parameter(Mandatory = $true)]
        [string] $ImageName,
        [Parameter(Mandatory = $false)]
        [string] $HostsDir = '',
        [Parameter(Mandatory = $false)]
        [int] $TimeoutSeconds = 600
    )

    $pullJob = Start-Job -ScriptBlock {
        param($Exe, $Image, $CertsDir)
        $nerdctlArgs = @('-n=k8s.io')
        if ($CertsDir) {
            $nerdctlArgs += @('--hosts-dir', $CertsDir)
        }
        $nerdctlArgs += @('pull', $Image, '--all-platforms')
        & $Exe @nerdctlArgs 2>&1
    } -ArgumentList $NerdctlExe, $ImageName, $HostsDir

    if (-not (Wait-Job -Job $pullJob -Timeout $TimeoutSeconds)) {
        Write-Log "Pulling '$ImageName' did not finish within $TimeoutSeconds seconds; stopping it."
        Stop-Job -Job $pullJob
    }
    $pullOutput = Receive-Job -Job $pullJob
    Remove-Job -Job $pullJob -Force
    if ($pullOutput) {
        $pullOutput |
            ForEach-Object { "$_" -split "`r?`n|`r" } |
            Where-Object { -not [string]::IsNullOrWhiteSpace($_) } |
            Select-Object -Last 50 |
            ForEach-Object {
                $line = $_.Trim()
                if ($line.Length -gt 1000) {
                    $line = $line.Substring(0, 1000) + '...'
                }
                Write-Log $line
            }
    }
}

function Invoke-DownloadWindowsImages($downloadsBaseDirectory, $Proxy) {
    $windowsImagesDownloadsDirectory = "$downloadsBaseDirectory\$windowsNode_ImagesDirectory"
    $tomlFilePath = "$kubePath\cfg\containerd\config.toml"
    if (!(Test-Path -Path $tomlFilePath)) {
        throw "The expected file '$tomlFilePath' is not available"
    }

    $tomlContent = Get-Content -Path "$tomlFilePath"

    $sandboxImageName = Get-StringFromText $tomlContent 'sandbox_image = "([^"]*)"'

    if ($sandboxImageName -eq '') {
        throw "The sandbox image name and/or the username and/or the password gathered from the file '$tomlFilePath' is empty"
    }

    $nerdctlExe = "$kubeBinPath\nerdctl.exe"
    $ctrExe = Get-CtrExePath

    Write-Log "Create folder '$windowsImagesDownloadsDirectory'"
    mkdir $windowsImagesDownloadsDirectory | Out-Null
    Write-Log "Pull image '$sandboxImageName' from repository using proxy:$Proxy"

    $initialized = $false
    $imagePulledSuccessfully = $false

    $HttpProxyVariableOriginalValue = $env:HTTP_PROXY
    $HttpsProxyVariableOriginalValue = $env:HTTPS_PROXY
    try {
        $env:HTTP_PROXY = $Proxy
        $env:HTTPS_PROXY = $Proxy

        $retryNumber = 0
        $maxAmountOfRetries = 3
        $waitTimeInSeconds = 2

        # check whether containerd is initialized and connection works
        while ($retryNumber -lt $maxAmountOfRetries) {
            try {
                &$nerdctlExe -n="k8s.io" image ls | Out-Null
                if (!$?) {
                    throw
                }
                $initialized = $true
                break;
            }
            catch {
                Write-Log "Containerd is not initialized yet. Waiting $waitTimeInSeconds seconds to try again"
                $retryNumber++
                Start-Sleep -Seconds $waitTimeInSeconds
            }
        }
        if (!$initialized) {
            Write-Log "Containerd is not initialized yet after $maxAmountOfRetries tries."
        }

        # Ensure containerd hosts.toml mirrors are written before nerdctl pulls, and pass
        # --hosts-dir explicitly because nerdctl on Windows defaults to %ProgramData%\containerd\certs.d.
        Initialize-ContainerdMirrorRegistries
        $hostsDir = Get-ContainerdHostsDir
        $effectiveHostsDir = if (Test-Path -Path $hostsDir) { $hostsDir } else { '' }

        # Now really pull image and ignore errors from ctr. --all-platforms is needed here:
        # this artifact bundle can be built on one Windows build and reused (see
        # ReuseDailyPackage) to install nodes on a different one, and Windows container
        # images are matched by exact OS build, not just CPU architecture. Bounded with a
        # timeout because multi-arch Windows image pulls have no built-in timeout in nerdctl
        # and can otherwise hang indefinitely.
        $ErrorActionPreference = 'Continue'
        Invoke-NerdctlImagePull -NerdctlExe $nerdctlExe -ImageName $sandboxImageName -HostsDir $effectiveHostsDir -TimeoutSeconds 600
        $images = &$ctrExe -n="k8s.io" image ls 2>&1 | Out-String

        if ($images.Contains($sandboxImageName)) {
            $imagePulledSuccessfully = $true
        }
    }
    finally {
        $env:HTTP_PROXY = $HttpProxyVariableOriginalValue
        $env:HTTPS_PROXY = $HttpsProxyVariableOriginalValue
    }

    $ErrorActionPreference = 'Stop'

    if ($imagePulledSuccessfully) {
        $tarFileName = $sandboxImageName.Replace(':', '_').Replace('/', '__') + '.tar'
        $tarFilePath = "$windowsImagesDownloadsDirectory\$tarFileName"

        if (Test-Path -Path $tarFilePath -PathType 'Leaf' -ErrorAction Stop) {
            Write-Log "File '$tarFilePath' already exists. Deleting it"
            Remove-Item -Path $tarFilePath -Force -ErrorAction Stop
            Write-Log '  done'
        }

        Write-Log "Export image '$sandboxImageName' to '$tarFilePath'"
        $exportSuccess = Invoke-Ctr -Arguments '-n', 'k8s.io', 'images', 'export', '--all-platforms', $tarFilePath, $sandboxImageName
        if (-not $exportSuccess) {
            throw "The image '$sandboxImageName' could not be exported"
        }
        Write-Log "Image '$sandboxImageName' available as '$tarFilePath'"
    }
    else {
        $filePath = "$windowsImagesDownloadsDirectory\TheImageCouldNotBePulled.txt"
        Write-Log "The image '$sandboxImageName' could not be pulled. The placeholder file '$filePath' will be written instead."
        New-Item -Path $filePath | Out-Null
    }
}

function Invoke-PackageWindowsImageDownload {
    Param(
        [parameter(Mandatory = $true, HelpMessage = 'The base directory used for downloaded artifacts')]
        [string] $DownloadsBaseDirectory,
        [parameter(Mandatory = $false, HelpMessage = 'HTTP proxy if available')]
        [string] $Proxy = '',
        [parameter(Mandatory = $true, HelpMessage = 'The directory containing Windows node artifacts')]
        [string] $WindowsNodeArtifactsDirectory
    )

    try {
        Install-WinContainerd -Proxy '' -SkipNetworkingSetup:$true -WindowsNodeArtifactsDirectory $WindowsNodeArtifactsDirectory
        Set-DirectProxyForPackageContainerd -Proxy $Proxy
        Invoke-DownloadWindowsImages $DownloadsBaseDirectory $Proxy
    }
    finally {
        Uninstall-WinContainerd -ShallowUninstallation $true
    }
}

function Set-DirectProxyForPackageContainerd {
    Param(
        [parameter(Mandatory = $false, HelpMessage = 'HTTP proxy if available')]
        [string] $Proxy = ''
    )

    if ($Proxy -eq '') {
        return
    }

    Write-Log "[Containerd] Configuring temporary containerd service to use direct HTTP proxy: $Proxy"
    $envVars = "HTTP_PROXY=$Proxy`r`nHTTPS_PROXY=$Proxy"
    &$kubeBinPath\nssm set containerd AppEnvironmentExtra $envVars | Out-Null

    Restart-Service containerd -WarningAction SilentlyContinue
}

function Invoke-DeployWindowsImages($windowsNodeArtifactsDirectory) {
    $windowsImagesArtifactsDirectory = "$windowsNodeArtifactsDirectory\$windowsNode_ImagesDirectory"
    if (!(Test-Path "$windowsImagesArtifactsDirectory")) {
        throw "Directory '$windowsImagesArtifactsDirectory' does not exist"
    }

    $fileSearchPattern = "$windowsImagesArtifactsDirectory\*.tar"
    $files = Get-ChildItem -Path "$fileSearchPattern"
    $amountOfFiles = $files.Count
    Write-Log "Amount of images found that matches the search pattern '$fileSearchPattern': $amountOfFiles"
    $fileIndex = 1

    foreach ($file in $files) {
        $fileFullName = $file.FullName
        Write-Log "Import image from file '$fileFullName'... ($fileIndex of $amountOfFiles)"
        
        # Retry mechanism for sporadic pipe connectivity issues
        $maxRetries = 3
        $retryDelay = 2
        $success = $false
        
        for ($attempt = 1; $attempt -le $maxRetries; $attempt++) {
            $importSuccess = Invoke-Ctr -Arguments '-n', 'k8s.io', 'images', 'import', "$file"
            if ($importSuccess) {
                $success = $true
                break
            }
            
            if ($attempt -lt $maxRetries) {
                Write-Log "  Attempt $attempt failed, retrying after $retryDelay seconds..." -Console
                Start-Sleep -Seconds $retryDelay
            }
        }
        
        if (!$success) {
            throw "The file '$fileFullName' could not be imported after $maxRetries attempts"
        }
        Write-Log '  done'
        $fileIndex++
    }
}

function Invoke-DownloadWindowsNodeArtifacts {
    Param(
        [parameter(Mandatory = $true, HelpMessage = 'Kubernetes version to use')]
        [string] $KubernetesVersion,
        [parameter(Mandatory = $false, HelpMessage = 'HTTP proxy if available')]
        [string] $Proxy = '',
        [parameter(Mandatory = $false, HelpMessage = 'The path to local builds of Kubernetes binaries')]
        [string] $K8sBinsPath = '',
        [parameter(Mandatory = $false, HelpMessage = 'Leave the downloaded artifacts in the downloads folder instead of packing them into the artifacts zip file. The caller is responsible for moving them.')]
        [boolean] $SkipArchive = $false
    )

    if (Test-Path($windowsNodeArtifactsDownloadsDirectory)) {
        Write-Log "Remove content of folder '$windowsNodeArtifactsDownloadsDirectory'"
        Remove-Item "$windowsNodeArtifactsDownloadsDirectory\*" -Recurse -Force
    }
    else {
        Write-Log "Create folder '$windowsNodeArtifactsDownloadsDirectory'"
        mkdir $windowsNodeArtifactsDownloadsDirectory | Out-Null
    }

    Write-Log 'Start downloading artifacts for the Windows node'

    $downloadsBaseDirectory = "$windowsNodeArtifactsDownloadsDirectory"
    if (!(Test-Path $downloadsBaseDirectory)) {
        Write-Log "Create folder '$downloadsBaseDirectory'"
        New-Item -Force -Path $downloadsBaseDirectory -ItemType Directory
    }

    if (!(Test-Path($windowsNodeArtifactsDirectory))) {
        mkdir $windowsNodeArtifactsDirectory | Out-Null
    }

    # NSSM
    Invoke-DownloadNssmArtifacts $downloadsBaseDirectory $Proxy $windowsNodeArtifactsDirectory

    # DOCKER
    Invoke-DownloadDockerArtifacts $downloadsBaseDirectory $Proxy $windowsNodeArtifactsDirectory

    # CONTAINERD
    Invoke-DownloadContainerdArtifacts $downloadsBaseDirectory $Proxy $windowsNodeArtifactsDirectory
    Invoke-DownloadCrictlArtifacts $downloadsBaseDirectory $Proxy $windowsNodeArtifactsDirectory
    Invoke-DownloadNerdctlArtifacts $downloadsBaseDirectory $Proxy $windowsNodeArtifactsDirectory

    # DNSPROXY
    Invoke-DownloadDnsProxyArtifacts $downloadsBaseDirectory $Proxy

    # FLANNEL
    Invoke-DownloadFlannelArtifacts $downloadsBaseDirectory $Proxy
    Invoke-DownloadCniPlugins $downloadsBaseDirectory $Proxy
    Invoke-DownloadCniFlannelArtifacts $downloadsBaseDirectory $Proxy

    # KUBETOOLS
    Invoke-DownloadKubetoolsArtifacts $downloadsBaseDirectory $KubernetesVersion $Proxy $K8sBinsPath

    #YAML TOOLS
    Invoke-DownloadYamlArtifacts $downloadsBaseDirectory $Proxy $windowsNodeArtifactsDirectory

    #PUTTY TOOLS
    Invoke-DownloadPuttyArtifacts $downloadsBaseDirectory $Proxy

    #HELM TOOLS
    Invoke-DownloadHelmArtifacts $downloadsBaseDirectory $Proxy $windowsNodeArtifactsDirectory

    #KREW TOOLS
    Invoke-DownloadKrewArtifacts $downloadsBaseDirectory $Proxy $windowsNodeArtifactsDirectory

    # ORAS
    Invoke-DownloadOrasArtifacts $downloadsBaseDirectory $Proxy $windowsNodeArtifactsDirectory

    #START OF DEPLOYMENT OF DOWNLOADED ARTIFACTS
    # NSSM
    Invoke-DeployNssmArtifacts $windowsNodeArtifactsDirectory

    # HELM
    Invoke-DeployHelmArtifacts $windowsNodeArtifactsDirectory

    # KREW
    Invoke-DeployKrewArtifacts $windowsNodeArtifactsDirectory

    # ORAS
    Invoke-DeployOrasArtifacts $windowsNodeArtifactsDirectory
    # CONTAINERD
    Invoke-DeployContainerdArtifacts $windowsNodeArtifactsDirectory
    Invoke-DeployCrictlArtifacts $windowsNodeArtifactsDirectory
    Invoke-DeployNerdctlArtifacts $windowsNodeArtifactsDirectory

    # YAML TOOLS
    Invoke-DeployYamlArtifacts $windowsNodeArtifactsDirectory

    Invoke-PackageWindowsImageDownload -DownloadsBaseDirectory $downloadsBaseDirectory -Proxy $Proxy -WindowsNodeArtifactsDirectory $windowsNodeArtifactsDirectory

    Write-Log 'Finished downloading artifacts for the Windows node'

    if ($SkipArchive) {
        Write-Log "Skip creating the compressed file '$windowsNodeArtifactsZipFilePath'; the artifacts stay in '$windowsNodeArtifactsDownloadsDirectory'"
        return
    }

    if (Test-Path($windowsNodeArtifactsZipFilePath)) {
        Write-Log "Remove already existing file '$windowsNodeArtifactsZipFilePath'"
        Remove-Item $windowsNodeArtifactsZipFilePath -Force
    }

    Write-Log 'Create compressed file with artifacts for the Windows node'
    Compress-Archive -Path "$windowsNodeArtifactsDownloadsDirectory\*" -DestinationPath "$windowsNodeArtifactsZipFilePath" -Force

    if (!(Test-Path($windowsNodeArtifactsZipFilePath))) {
        throw "The file '$windowsNodeArtifactsZipFilePath' that shall contain the artifacts for the Windows host could not be created."
    }

    Write-Log "Artifacts for the Windows host are available as '$windowsNodeArtifactsZipFilePath'"

    if (Test-Path($windowsNodeArtifactsDownloadsDirectory)) {
        Write-Log "Remove folder '$windowsNodeArtifactsDownloadsDirectory'"
        Remove-Item $windowsNodeArtifactsDownloadsDirectory -Force -Recurse
    }
}

function Invoke-DeployWinArtifacts {
    Param(
        [parameter(Mandatory = $true, HelpMessage = 'Kubernetes version to use')]
        [string] $KubernetesVersion,
        [parameter(Mandatory = $false, HelpMessage = 'HTTP proxy if available')]
        [string] $Proxy = '',
        [parameter(Mandatory = $false, HelpMessage = 'Deletes the needed files to perform an offline installation')]
        [boolean] $DeleteFilesForOfflineInstallation = $false,
        [parameter(Mandatory = $false, HelpMessage = 'Force the installation online. This option is needed if the files for an offline installation are available but you want to recreate them.')]
        [boolean] $ForceOnlineInstallation = $false,
        [parameter(Mandatory = $false, HelpMessage = 'The path to local builds of Kubernetes binaries')]
        [string] $K8sBinsPath = '',
        [parameter(Mandatory = $false, HelpMessage = 'Move the downloaded artifacts straight into the artifacts folder instead of compressing them into a zip file and expanding it again. Always downloads online and leaves no zip file, so it cannot be used to prepare an offline installation.')]
        [boolean] $SkipArchive = $false
    )

    if ($SkipArchive -and $DeleteFilesForOfflineInstallation) {
        throw "The parameters 'SkipArchive' and 'DeleteFilesForOfflineInstallation' cannot be combined: SkipArchive leaves no zip file for an offline installation."
    }

    $isZipFileAlreadyAvailable = Test-Path -Path "$windowsNodeArtifactsZipFilePath"
    # Without an archive there is nothing that could be reused, so always download.
    $downloadArtifacts = ($SkipArchive -or $ForceOnlineInstallation -or !$isZipFileAlreadyAvailable)

    Write-Log "Download Windows node artifacts?: $downloadArtifacts"
    Write-Log " - force online installation?: $ForceOnlineInstallation"
    Write-Log " - is file '$windowsNodeArtifactsZipFilePath' already available?: $isZipFileAlreadyAvailable"
    Write-Log " - Delete the file '$windowsNodeArtifactsZipFilePath' for offline installation? $DeleteFilesForOfflineInstallation"


    if ($downloadArtifacts) {
        if ($isZipFileAlreadyAvailable) {
            Write-Log "Remove already existing file '$windowsNodeArtifactsZipFilePath'"
            Remove-Item "$windowsNodeArtifactsZipFilePath" -Force
        }
        Write-Log "Create folder '$downloadsDirectory'"
        New-Item -Path "$downloadsDirectory" -ItemType Directory -Force -ErrorAction SilentlyContinue
        Invoke-DownloadWindowsNodeArtifacts -KubernetesVersion $KubernetesVersion -Proxy $Proxy -K8sBinsPath $K8sBinsPath -SkipArchive $SkipArchive

        if ($SkipArchive) {
            # Compressing and expanding ~1 GB is pure overhead when the artifacts are consumed right
            # away (it took over 20 minutes on a nested-virtualization Windows worker). Both folders
            # are below the same bin folder, so moving the content is a rename, not a copy.
            if (Test-Path($windowsNodeArtifactsDirectory)) {
                Write-Log "Remove content of folder '$windowsNodeArtifactsDirectory'"
                Remove-Item "$windowsNodeArtifactsDirectory\*" -Recurse -Force
            }
            else {
                Write-Log "Create folder '$windowsNodeArtifactsDirectory'"
                mkdir $windowsNodeArtifactsDirectory -ErrorAction SilentlyContinue | Out-Null
            }
            Write-Log "Move the artifacts from '$windowsNodeArtifactsDownloadsDirectory' to '$windowsNodeArtifactsDirectory'"
            Move-Item -Path "$windowsNodeArtifactsDownloadsDirectory\*" -Destination $windowsNodeArtifactsDirectory -Force
        }

        Write-Log "Remove folder '$downloadsDirectory'"
        Remove-Item -Path "$downloadsDirectory" -Recurse -Force -ErrorAction SilentlyContinue

        if ($SkipArchive) {
            Write-Log '  done'
            return
        }
    }

    # expand zip file with windows node artifacts
    if (!(Test-Path($windowsNodeArtifactsZipFilePath))) {
        throw "The file '$windowsNodeArtifactsZipFilePath' that shall contain the artifacts for the Windows host does not exist."
    }

    if (Test-Path($windowsNodeArtifactsDirectory)) {
        Write-Log "Remove content of folder '$windowsNodeArtifactsDirectory'"
        Remove-Item "$windowsNodeArtifactsDirectory\*" -Recurse -Force
    }
    else {
        Write-Log "Create folder '$windowsNodeArtifactsDirectory'"
        mkdir $windowsNodeArtifactsDirectory -ErrorAction SilentlyContinue | Out-Null
    }

    Write-Log "Extract the artifacts from the file '$windowsNodeArtifactsZipFilePath' to the directory '$windowsNodeArtifactsDirectory'..."
    Expand-Archive -LiteralPath $windowsNodeArtifactsZipFilePath -DestinationPath $windowsNodeArtifactsDirectory
    Write-Log '  done'

    if ($DeleteFilesForOfflineInstallation) {
        Write-Log "Remove file '$windowsNodeArtifactsZipFilePath'"
        Remove-Item "$windowsNodeArtifactsZipFilePath" -Force
    }
    else {
        Write-Log "Leave file '$windowsNodeArtifactsZipFilePath' on file system for offline installation"
    }

    if (!$downloadArtifacts) {
        # Deploy NSSM when the artifacts are already present
        Invoke-DeployNssmArtifacts $windowsNodeArtifactsDirectory
        # Deploy Helm when the artifacts are already present
        Invoke-DeployHelmArtifacts $windowsNodeArtifactsDirectory
        # Deploy Krew when the artifacts are already present
        Invoke-DeployKrewArtifacts $windowsNodeArtifactsDirectory
        # Deploy jq/yq when the artifacts are already present. Without this, an offline
        # installation would never publish jq.exe/yq.exe to bin (they are only deployed in
        # the online branch above), unlike helm/krew which are handled on both paths.
        Invoke-DeployYamlArtifacts $windowsNodeArtifactsDirectory
    }
}

function Install-WinNodeArtifacts {
    Param(
        [parameter(Mandatory = $false, HelpMessage = 'HTTP proxy if available')]
        [string] $Proxy = '',
        [parameter(Mandatory = $true, HelpMessage = 'Host machine is a VM: true, Host machine is not a VM')]
        [bool] $HostVM,
        [parameter(Mandatory = $false, HelpMessage = 'Skips installation of cluster dependent tools')]
        [bool] $SkipClusterSetup = $false,
        [string] $PodSubnetworkNumber = $(throw 'Argument missing: PodSubnetworkNumber'),
        [parameter(Mandatory = $false, HelpMessage = 'The path to local builds of Kubernetes binaries')]
        [string] $K8sBinsPath = ''
    )

    Invoke-DeployDockerArtifacts $windowsNodeArtifactsDirectory

    Install-WinContainerd -Proxy "$Proxy" -SkipNetworkingSetup:$SkipClusterSetup -WindowsNodeArtifactsDirectory $windowsNodeArtifactsDirectory -PodSubnetworkNumber $PodSubnetworkNumber

    if (!($SkipClusterSetup)) {
        Invoke-DeployWindowsImages $windowsNodeArtifactsDirectory

        Invoke-DeployKubetoolsArtifacts $windowsNodeArtifactsDirectory
        if ($K8sBinsPath -ne '') {
            Copy-LocalBuildsOfKubeTools -K8sBinsPath $K8sBinsPath -Destination $(Get-KubeToolsPath)
        }

        Install-WinKubelet

        Invoke-DeployFlannelArtifacts $windowsNodeArtifactsDirectory
        Invoke-DeployCniPlugins $windowsNodeArtifactsDirectory
        Invoke-DeployCniFlannelArtifacts $windowsNodeArtifactsDirectory

        Install-WinFlannel
        Install-WinKubeProxy

    }

}

function Invoke-DownloadsCleanup {
    Param(
        [parameter(Mandatory = $false, HelpMessage = 'Deletes the needed files to perform an offline installation')]
        [boolean] $DeleteFilesForOfflineInstallation = $false
    )

    if (Test-Path $windowsNodeArtifactsDownloadsDirectory) {
        Write-Log "Deleting folder '$windowsNodeArtifactsDownloadsDirectory'"
        Remove-Item $windowsNodeArtifactsDownloadsDirectory -Recurse -Force
    }

    if (Test-Path $windowsNodeArtifactsDirectory) {
        Write-Log "Deleting folder '$windowsNodeArtifactsDirectory'"
        Remove-Item $windowsNodeArtifactsDirectory -Recurse -Force
    }

    if ($DeleteFilesForOfflineInstallation) {
        Write-Log "Deleting file '$windowsNodeArtifactsZipFilePath' if existing"
        if (Test-Path $windowsNodeArtifactsZipFilePath) {
            Remove-Item $windowsNodeArtifactsZipFilePath -Force
        }
    }
}

function Get-WindowsNodeArtifactsZipFilePath {
    return $windowsNodeArtifactsZipFilePath
}

function Install-PuttyTools {
    if (!(Test-Path -Path $windowsNodeArtifactsDirectory)) {
        throw "Cannot install the putty tools. The directory '$windowsNodeArtifactsDirectory' does not exist."
    }
    Invoke-DeployPuttytoolsArtifacts $windowsNodeArtifactsDirectory
}

function Install-KubectlTool {
    if (!(Test-Path -Path $windowsNodeArtifactsDirectory)) {
        throw "Cannot install the tool 'kubectl'. The directory '$windowsNodeArtifactsDirectory' does not exist."
    }
    Invoke-DeployKubetoolKubectl $windowsNodeArtifactsDirectory
}

function Get-WindowsArtifactsDirectory {
    return $windowsNodeArtifactsDirectory
}

Export-ModuleMember Invoke-DeployWinArtifacts,
Invoke-DownloadsCleanup,
Install-WinNodeArtifacts,
Get-WindowsNodeArtifactsZipFilePath,
Install-PuttyTools,
Install-KubectlTool,
Get-WindowsArtifactsDirectory
