# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

BeforeDiscovery {
    $installScripts = @(
        'lib\scripts\windows\host\install\Install.ps1',
        'lib\scripts\windows\linuxonly\install\Install.ps1',
        'lib\scripts\windows\buildonly\install\Install.ps1',
        'lib\scripts\control-plane\Install.ps1'
    )
}

BeforeAll {
    $repositoryRoot = (Resolve-Path "$PSScriptRoot\..\..\..\..\..").Path
}

# The k2s CLI passes '-LinuxContainerRuntime <runtime>' to the install scripts, which hand it on to the
# control-plane installation. The scripts are parsed, not run: they need an elevated session.
Describe 'Linux container runtime parameter of the install scripts' -Tag 'unit', 'ci', 'container-runtime' {
    It '<_> accepts containerd and crio only' -ForEach $installScripts {
        $parseErrors = $null
        $ast = [System.Management.Automation.Language.Parser]::ParseFile((Join-Path $repositoryRoot $_), [ref]$null, [ref]$parseErrors)
        $parseErrors.Count | Should -Be 0

        $parameter = $ast.ParamBlock.Parameters | Where-Object { $_.Name.VariablePath.UserPath -eq 'LinuxContainerRuntime' }
        $parameter | Should -Not -BeNullOrEmpty
        $validateSet = $parameter.Attributes | Where-Object { $_.TypeName.Name -eq 'ValidateSet' }
        @($validateSet.PositionalArguments.Value | Sort-Object) | Should -Be @('containerd', 'crio')
    }
}
