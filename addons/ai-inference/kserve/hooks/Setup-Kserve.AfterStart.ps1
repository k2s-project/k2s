# SPDX-FileCopyrightText: (c) 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

Import-Module "$PSScriptRoot\..\addons.module.psm1",
    "$PSScriptRoot\..\..\lib\modules\windows\cluster\k2s.cluster.module\k2s.cluster.module.psm1",
    "$PSScriptRoot\..\..\lib\modules\windows\infra\k2s.infra.module\k2s.infra.module.psm1"
. "$PSScriptRoot\..\ai-inference\kserve\Kserve.Helpers.ps1"

$ErrorActionPreference = 'Stop'
if (Test-IsAddonEnabled -Addon ([pscustomobject]@{ Name = 'ai-inference'; Implementation = 'kserve' })) {
    # A rotation failure must not abort cluster start or later addon hooks; the next start or enable retries it.
    try {
        $null = Update-KserveWebhookCertificate
    }
    catch {
        Write-Log "[KServe] Webhook certificate maintenance failed after start; continuing. Retry with 'k2s addons enable ai-inference kserve'." -Console
        Write-Log "[KServe] Update-KserveWebhookCertificate failed: $_"
    }
}
