# SPDX-FileCopyrightText: © 2024 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

function Get-JsonContent {
    param (
        [string]$FilePath
    )
    if (-Not (Test-Path $FilePath)) {
        Write-Log "The file '$FilePath' does not exist."
        return $null
    }
    return Get-Content -Path $FilePath | ConvertFrom-Json
}

function Save-JsonContent {
    param (
        [object]$JsonObject,
        [string]$FilePath
    )
    $parentDir = Split-Path -Path $FilePath -Parent
    if (-not [string]::IsNullOrWhiteSpace($parentDir) -and -not (Test-Path -LiteralPath $parentDir)) {
        New-Item -Path $parentDir -ItemType Directory -Force | Out-Null
    }
    $tmpPath = "$FilePath.$([guid]::NewGuid().ToString('N')).tmp"
    try {
        $content = $JsonObject | ConvertTo-Json -Depth 32
        [System.IO.File]::WriteAllText($tmpPath, $content, [System.Text.UTF8Encoding]::new($false))
        Move-Item -LiteralPath $tmpPath -Destination $FilePath -Force
    }
    catch {
        if (Test-Path -LiteralPath $tmpPath) {
            Remove-Item -LiteralPath $tmpPath -Force -ErrorAction SilentlyContinue
        }
        throw
    }
}

Export-ModuleMember -Function Get-JsonContent,
Save-JsonContent
