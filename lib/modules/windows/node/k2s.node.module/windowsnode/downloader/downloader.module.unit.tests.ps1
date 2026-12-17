# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

BeforeAll {
    $module = "$PSScriptRoot\downloader.module.psm1"
    Remove-Module downloader.module -Force -ErrorAction SilentlyContinue
    $moduleName = (Import-Module $module -PassThru -Force).Name
}

Describe 'Invoke-PackageWindowsImageDownload' -Tag 'unit', 'ci', 'package' {
    BeforeEach {
        $script:operations = @()

        Mock -ModuleName $moduleName Write-Log { }
        Mock -ModuleName $moduleName Install-WinContainerd { $script:operations += 'install-containerd' }
        Mock -ModuleName $moduleName Set-DirectProxyForPackageContainerd { $script:operations += 'set-direct-proxy' }
        Mock -ModuleName $moduleName Invoke-DownloadWindowsImages { $script:operations += 'download-images' }
        Mock -ModuleName $moduleName Uninstall-WinContainerd { $script:operations += 'uninstall-containerd' }
    }

    It 'installs temporary containerd without transparent proxy and configures direct proxy when proxy is configured' {
        InModuleScope $moduleName {
            Invoke-PackageWindowsImageDownload -DownloadsBaseDirectory 'C:\downloads' -Proxy 'http://proxy.example.com:8080' -WindowsNodeArtifactsDirectory 'C:\windowsnode'
        }

        Should -Invoke Install-WinContainerd -ModuleName $moduleName -Exactly 1 -ParameterFilter {
            $Proxy -eq '' -and
            $SkipNetworkingSetup -eq $true -and
            $WindowsNodeArtifactsDirectory -eq 'C:\windowsnode'
        }
        Should -Invoke Set-DirectProxyForPackageContainerd -ModuleName $moduleName -Exactly 1 -ParameterFilter { $Proxy -eq 'http://proxy.example.com:8080' }
        $script:operations | Should -Be @('install-containerd', 'set-direct-proxy', 'download-images', 'uninstall-containerd')
    }

    It 'keeps temporary containerd without proxy when no proxy is configured' {
        InModuleScope $moduleName {
            Invoke-PackageWindowsImageDownload -DownloadsBaseDirectory 'C:\downloads' -Proxy '' -WindowsNodeArtifactsDirectory 'C:\windowsnode'
        }

        Should -Invoke Install-WinContainerd -ModuleName $moduleName -Exactly 1 -ParameterFilter {
            $Proxy -eq '' -and
            $SkipNetworkingSetup -eq $true -and
            $WindowsNodeArtifactsDirectory -eq 'C:\windowsnode'
        }
        Should -Invoke Set-DirectProxyForPackageContainerd -ModuleName $moduleName -Exactly 1 -ParameterFilter { $Proxy -eq '' }
        $script:operations | Should -Be @('install-containerd', 'set-direct-proxy', 'download-images', 'uninstall-containerd')
    }

    It 'cleans up containerd when image download fails' {
        Mock -ModuleName $moduleName Invoke-DownloadWindowsImages {
            $script:operations += 'download-images'
            throw 'image pull failed'
        }

        InModuleScope $moduleName {
            { Invoke-PackageWindowsImageDownload -DownloadsBaseDirectory 'C:\downloads' -Proxy 'http://proxy.example.com:8080' -WindowsNodeArtifactsDirectory 'C:\windowsnode' } | Should -Throw '*image pull failed*'
        }

        Should -Invoke Uninstall-WinContainerd -ModuleName $moduleName -Exactly 1 -ParameterFilter { $ShallowUninstallation -eq $true }
        $script:operations | Should -Be @('install-containerd', 'set-direct-proxy', 'download-images', 'uninstall-containerd')
    }
}

Describe 'Invoke-DeployWinArtifacts' -Tag 'unit', 'ci', 'package' {
    BeforeEach {
        $script:testRoot = Join-Path $TestDrive ([guid]::NewGuid().ToString('N'))
        $script:binDir = Join-Path $script:testRoot 'bin'
        $script:downloadsDir = Join-Path $script:binDir 'downloads'
        $script:downloadsNodeDir = Join-Path $script:downloadsDir 'windowsnode'
        $script:artifactsDir = Join-Path $script:binDir 'windowsnode'
        $script:zipPath = Join-Path $script:binDir 'WindowsNodeArtifacts.zip'
        $global:K2sTestDownloadsNodeDir = $script:downloadsNodeDir
        New-Item -ItemType Directory -Path $script:binDir -Force | Out-Null

        # The module resolves its folders once at import time, so point them at the test folders.
        InModuleScope $moduleName -Parameters @{ Downloads = $script:downloadsDir; DownloadsNode = $script:downloadsNodeDir; Artifacts = $script:artifactsDir; Zip = $script:zipPath } {
            $script:downloadsDirectory = $Downloads
            $script:windowsNodeArtifactsDownloadsDirectory = $DownloadsNode
            $script:windowsNodeArtifactsDirectory = $Artifacts
            $script:windowsNodeArtifactsZipFilePath = $Zip
        }

        Mock -ModuleName $moduleName Write-Log { }
        Mock -ModuleName $moduleName Compress-Archive { }
        Mock -ModuleName $moduleName Expand-Archive { }
        Mock -ModuleName $moduleName Invoke-DeployNssmArtifacts { }
        Mock -ModuleName $moduleName Invoke-DeployHelmArtifacts { }
        Mock -ModuleName $moduleName Invoke-DeployKrewArtifacts { }
        Mock -ModuleName $moduleName Invoke-DeployYamlArtifacts { }
        Mock -ModuleName $moduleName Invoke-DownloadWindowsNodeArtifacts {
            # What the real function leaves behind when it does not archive.
            New-Item -ItemType Directory -Path (Join-Path $global:K2sTestDownloadsNodeDir 'images') -Force | Out-Null
            Set-Content -Path (Join-Path $global:K2sTestDownloadsNodeDir 'nssm.exe') -Value 'nssm'
            Set-Content -Path (Join-Path $global:K2sTestDownloadsNodeDir 'images\pause.tar') -Value 'pause'
        }
    }

    AfterEach {
        Remove-Variable -Name K2sTestDownloadsNodeDir -Scope Global -ErrorAction SilentlyContinue
    }

    It 'moves the downloaded artifacts without creating or expanding an archive when SkipArchive is set' {
        New-Item -ItemType Directory -Path $script:artifactsDir -Force | Out-Null
        Set-Content -Path (Join-Path $script:artifactsDir 'stale.txt') -Value 'stale'

        InModuleScope $moduleName {
            Invoke-DeployWinArtifacts -KubernetesVersion 'v1.0.0' -SkipArchive $true
        }

        Should -Invoke Invoke-DownloadWindowsNodeArtifacts -ModuleName $moduleName -Exactly 1 -ParameterFilter { $SkipArchive -eq $true }
        Should -Invoke Compress-Archive -ModuleName $moduleName -Exactly 0
        Should -Invoke Expand-Archive -ModuleName $moduleName -Exactly 0
        Test-Path $script:zipPath | Should -BeFalse
        Test-Path (Join-Path $script:artifactsDir 'nssm.exe') | Should -BeTrue
        Test-Path (Join-Path $script:artifactsDir 'images\pause.tar') | Should -BeTrue
        Test-Path (Join-Path $script:artifactsDir 'stale.txt') | Should -BeFalse
        Test-Path $script:downloadsDir | Should -BeFalse
    }

    It 'downloads even if an archive from an earlier run exists when SkipArchive is set' {
        Set-Content -Path $script:zipPath -Value 'old archive'

        InModuleScope $moduleName {
            Invoke-DeployWinArtifacts -KubernetesVersion 'v1.0.0' -SkipArchive $true
        }

        Should -Invoke Invoke-DownloadWindowsNodeArtifacts -ModuleName $moduleName -Exactly 1
        Should -Invoke Expand-Archive -ModuleName $moduleName -Exactly 0
        Test-Path (Join-Path $script:artifactsDir 'nssm.exe') | Should -BeTrue
    }

    It 'refuses to combine SkipArchive with DeleteFilesForOfflineInstallation' {
        InModuleScope $moduleName {
            { Invoke-DeployWinArtifacts -KubernetesVersion 'v1.0.0' -SkipArchive $true -DeleteFilesForOfflineInstallation $true } | Should -Throw '*cannot be combined*'
        }

        Should -Invoke Invoke-DownloadWindowsNodeArtifacts -ModuleName $moduleName -Exactly 0
    }

    It 'still expands the archive when SkipArchive is not set' {
        Set-Content -Path $script:zipPath -Value 'archive'

        InModuleScope $moduleName {
            Invoke-DeployWinArtifacts -KubernetesVersion 'v1.0.0'
        }

        Should -Invoke Invoke-DownloadWindowsNodeArtifacts -ModuleName $moduleName -Exactly 0
        Should -Invoke Expand-Archive -ModuleName $moduleName -Exactly 1
    }
}
