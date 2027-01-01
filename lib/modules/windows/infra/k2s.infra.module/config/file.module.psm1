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

<#
.SYNOPSIS
Runs a script block while holding the cross-process lock '<FilePath>.lock'.
.DESCRIPTION
The lock file is created exclusively and removed afterwards. The same convention is used by the Go
(internal/os.WithFileLock) and Bash (k2s_node_with_config_lock) writers, so read-modify-write
transactions on shared files such as cluster.json and vfprules.json cannot lose updates.
A lock file older than StaleAfterSeconds is treated as left behind by a crashed writer.
The script block's output is returned.
#>
function Invoke-WithFileLock {
    param (
        [Parameter(Mandatory = $true)]
        [string]$FilePath,
        [Parameter(Mandatory = $true)]
        [scriptblock]$ScriptBlock,
        [int]$TimeoutSeconds = 30,
        [int]$StaleAfterSeconds = 60
    )
    $k2sLockPath = "$FilePath.lock"
    $k2sLockDir = Split-Path -Path $k2sLockPath -Parent
    if (-not [string]::IsNullOrWhiteSpace($k2sLockDir) -and -not (Test-Path -LiteralPath $k2sLockDir)) {
        New-Item -Path $k2sLockDir -ItemType Directory -Force | Out-Null
    }

    $k2sLockDeadline = [DateTime]::UtcNow.AddSeconds($TimeoutSeconds)
    $k2sLockStream = $null
    while ($null -eq $k2sLockStream) {
        try {
            $k2sLockStream = [System.IO.File]::Open($k2sLockPath, [System.IO.FileMode]::CreateNew, [System.IO.FileAccess]::Write, [System.IO.FileShare]::None)
        }
        catch {
            $k2sLockItem = Get-Item -LiteralPath $k2sLockPath -ErrorAction SilentlyContinue
            if ($null -ne $k2sLockItem -and ([DateTime]::UtcNow - $k2sLockItem.LastWriteTimeUtc).TotalSeconds -gt $StaleAfterSeconds) {
                Write-Log "[FileLock] Removing stale lock file '$k2sLockPath'"
                Remove-Item -LiteralPath $k2sLockPath -Force -ErrorAction SilentlyContinue
                if (-not (Test-Path -LiteralPath $k2sLockPath)) {
                    continue
                }
            }
            if ([DateTime]::UtcNow -gt $k2sLockDeadline) {
                throw "[FileLock] Timed out waiting for lock file '$k2sLockPath'"
            }
            Start-Sleep -Milliseconds 100
        }
    }

    try {
        & $ScriptBlock
    }
    finally {
        $k2sLockStream.Dispose()
        Remove-Item -LiteralPath $k2sLockPath -Force -ErrorAction SilentlyContinue
    }
}

Export-ModuleMember -Function Get-JsonContent,
Save-JsonContent,
Invoke-WithFileLock
