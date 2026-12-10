# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

BeforeAll {
    $modulePath = Join-Path $PSScriptRoot 'gpu-worker.module.psm1'
    $tokens = $null
    $parseErrors = $null
    $ast = [System.Management.Automation.Language.Parser]::ParseFile($modulePath, [ref]$tokens, [ref]$parseErrors)
    if ($parseErrors.Count -gt 0) {
        throw "Failed to parse '$modulePath': $($parseErrors[0].Message)"
    }

    # The module imports modules that need an installed K2s. Only the functions under test are loaded, next to
    # stand-ins for everything they call, so that Pester can mock those.
    $functionNames = 'Set-GpuNodeLabels', 'Set-CrioGpuConfiguration', 'Initialize-GpuWorkerNode'
    $functionSource = foreach ($name in $functionNames) {
        $functionAst = $ast.Find({
                param($node)
                $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -eq $name
            }, $true)
        if ($null -eq $functionAst) {
            throw "$name was not found in '$modulePath'"
        }
        $functionAst.Extent.Text
    }
    $moduleSource = @"
`$script:GpuLabelKey = 'gpu'
`$script:AcceleratorLabel = 'accelerator'
`$script:GpuPlatformLabel = 'gpu-platform'
function Write-Log { param([Parameter(ValueFromPipeline)]`$Message, [Parameter(ValueFromRemainingArguments)]`$Rest) process { } }
function Get-KubeToolsPath { }
function Get-GpuCrioConfigurationScriptPath { }
function Invoke-CmdOnVmViaSSHKey { param(`$CmdToExecute, `$UserName, `$IpAddress, [switch]`$NoLog, [switch]`$IgnoreErrors) }
function Install-NvidiaContainerToolkit { param([Parameter(ValueFromRemainingArguments)]`$Rest) }
function Install-GpuDevicePluginImages { param([Parameter(ValueFromRemainingArguments)]`$Rest) }
$($functionSource -join "`n")
"@

    $script:moduleName = 'K2sGpuWorkerTestModule_' + [guid]::NewGuid().ToString('N')
    New-Module -Name $script:moduleName -ScriptBlock ([scriptblock]::Create($moduleSource)) | Import-Module -Force
    $script:repositoryRoot = (Get-Item -Path $PSScriptRoot).Parent.Parent.Parent.Parent.Parent.Parent.Parent.FullName
}

AfterAll {
    Remove-Module -Name $script:moduleName -Force -ErrorAction SilentlyContinue
}

Describe 'GPU worker node (Windows host)' -Tag 'unit', 'ci', 'gpu' {
    It 'finds the CRI-O configuration script that the module sends to the node' {
        # Get-GpuCrioConfigurationScriptPath derives the repository root from the module's location.
        Join-Path $script:repositoryRoot 'cfg\nodeextension\debian13\scripts\configure-nvidia-crio.sh' | Should -Exist
    }

    Context 'Set-GpuNodeLabels' {
        It 'rejects an unknown platform' {
            InModuleScope $script:moduleName {
                { Set-GpuNodeLabels -NodeName 'worker' -Platform 'somewhere-else' } | Should -Throw
            }
        }

        It 'knows exactly the platforms bare-metal and wsl' {
            InModuleScope $script:moduleName {
                (Get-Command Set-GpuNodeLabels).Parameters['Platform'].Attributes |
                    Where-Object { $_ -is [System.Management.Automation.ValidateSetAttribute] } |
                    ForEach-Object { $_.ValidValues } | Should -Be @('bare-metal', 'wsl')
            }
        }
    }

    Context 'Set-CrioGpuConfiguration' {
        BeforeEach {
            $scriptFile = Join-Path $TestDrive 'configure-nvidia-crio.sh'
            [System.IO.File]::WriteAllText($scriptFile, "#!/bin/bash`r`necho configured`r`n")
            Mock -ModuleName $script:moduleName Get-GpuCrioConfigurationScriptPath { $scriptFile }.GetNewClosure()
        }

        It 'sends the script with LF line endings to the node and succeeds when it succeeds' {
            Mock -ModuleName $script:moduleName Invoke-CmdOnVmViaSSHKey { [pscustomobject]@{ Success = $true; Output = @('configured', 'K2S_GPU_CRIO_CONFIGURED') } }

            InModuleScope $script:moduleName { Set-CrioGpuConfiguration -UserName 'remote' -IpAddress '10.0.0.2' }

            Should -Invoke -ModuleName $script:moduleName Invoke-CmdOnVmViaSSHKey -Exactly 1 -ParameterFilter {
                $UserName -eq 'remote' -and $IpAddress -eq '10.0.0.2' -and $NoLog -and $IgnoreErrors -and
                $CmdToExecute -match "^echo '([A-Za-z0-9+/=]+)' \| base64 -d \| bash && echo K2S_GPU_CRIO_CONFIGURED$" -and
                ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($Matches[1])) -ceq "#!/bin/bash`necho configured`n")
            }
        }

        It 'fails when the script fails on the node, so that the node is added without GPU support' {
            Mock -ModuleName $script:moduleName Invoke-CmdOnVmViaSSHKey { [pscustomobject]@{ Success = $false; Output = '[GpuCrio] ERROR: conmon was not found' } }

            { InModuleScope $script:moduleName { Set-CrioGpuConfiguration -UserName 'remote' -IpAddress '10.0.0.2' } } |
                Should -Throw '*conmon was not found*'
        }

        It 'fails when the node reports success without the success marker' {
            Mock -ModuleName $script:moduleName Invoke-CmdOnVmViaSSHKey { [pscustomobject]@{ Success = $true; Output = '[GpuCrio] ERROR: CRI-O did not start' } }

            { InModuleScope $script:moduleName { Set-CrioGpuConfiguration -UserName 'remote' -IpAddress '10.0.0.2' } } |
                Should -Throw '*CRI-O did not start*'
        }

        It 'fails without contacting the node when the script is missing' {
            Mock -ModuleName $script:moduleName Get-GpuCrioConfigurationScriptPath { 'TestDrive:\missing\configure-nvidia-crio.sh' }
            Mock -ModuleName $script:moduleName Invoke-CmdOnVmViaSSHKey { throw 'must not be called' }

            { InModuleScope $script:moduleName { Set-CrioGpuConfiguration -UserName 'remote' -IpAddress '10.0.0.2' } } |
                Should -Throw '*script not found*'
            Should -Invoke -ModuleName $script:moduleName Invoke-CmdOnVmViaSSHKey -Exactly 0
        }
    }

    Context 'Initialize-GpuWorkerNode' {
        BeforeEach {
            Mock -ModuleName $script:moduleName Install-NvidiaContainerToolkit {}
            Mock -ModuleName $script:moduleName Set-CrioGpuConfiguration {}
            Mock -ModuleName $script:moduleName Install-GpuDevicePluginImages {}
            Mock -ModuleName $script:moduleName Set-GpuNodeLabels {}
        }

        It 'labels a node that has /dev/dxg as wsl' {
            Mock -ModuleName $script:moduleName Invoke-CmdOnVmViaSSHKey { [pscustomobject]@{ Success = $true; Output = 'wsl' } }

            InModuleScope $script:moduleName { Initialize-GpuWorkerNode -UserName 'remote' -IpAddress '10.0.0.2' -NodeName 'gpu-worker' -Offline }

            Should -Invoke -ModuleName $script:moduleName Set-GpuNodeLabels -Exactly 1 -ParameterFilter {
                $NodeName -eq 'gpu-worker' -and $Platform -eq 'wsl'
            }
        }

        It 'labels a node without /dev/dxg (native NVIDIA driver) as bare-metal' {
            Mock -ModuleName $script:moduleName Invoke-CmdOnVmViaSSHKey { [pscustomobject]@{ Success = $true; Output = 'bare-metal' } }

            InModuleScope $script:moduleName { Initialize-GpuWorkerNode -UserName 'remote' -IpAddress '10.0.0.2' -NodeName 'gpu-worker' -Offline }

            Should -Invoke -ModuleName $script:moduleName Set-GpuNodeLabels -Exactly 1 -ParameterFilter {
                $NodeName -eq 'gpu-worker' -and $Platform -eq 'bare-metal'
            }
        }

        It 'does not label the node when the CRI-O configuration fails' {
            Mock -ModuleName $script:moduleName Set-CrioGpuConfiguration { throw 'CRI-O configuration failed' }
            Mock -ModuleName $script:moduleName Invoke-CmdOnVmViaSSHKey { [pscustomobject]@{ Success = $true; Output = 'bare-metal' } }

            { InModuleScope $script:moduleName { Initialize-GpuWorkerNode -UserName 'remote' -IpAddress '10.0.0.2' -NodeName 'gpu-worker' -Offline } } |
                Should -Throw '*CRI-O configuration failed*'
            Should -Invoke -ModuleName $script:moduleName Set-GpuNodeLabels -Exactly 0
        }

        It 'pulls the device plugin images only online' {
            Mock -ModuleName $script:moduleName Invoke-CmdOnVmViaSSHKey { [pscustomobject]@{ Success = $true; Output = 'bare-metal' } }

            InModuleScope $script:moduleName { Initialize-GpuWorkerNode -UserName 'remote' -IpAddress '10.0.0.2' -NodeName 'gpu-worker' -Offline }
            Should -Invoke -ModuleName $script:moduleName Install-GpuDevicePluginImages -Exactly 0

            InModuleScope $script:moduleName { Initialize-GpuWorkerNode -UserName 'remote' -IpAddress '10.0.0.2' -NodeName 'gpu-worker' }
            Should -Invoke -ModuleName $script:moduleName Install-GpuDevicePluginImages -Exactly 1
        }
    }
}
