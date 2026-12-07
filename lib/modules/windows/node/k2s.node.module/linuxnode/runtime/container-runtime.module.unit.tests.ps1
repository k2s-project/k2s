# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

BeforeAll {
    $moduleName = (Import-Module "$PSScriptRoot\container-runtime.module.psm1" -PassThru -Force).Name
    # The generated node commands run in the Bash of Git for Windows. Without it the tests fail instead of
    # being skipped, so that these checks cannot drop out unnoticed.
    $bashPath = $null
    foreach ($gitCommand in @(Get-Command git.exe -CommandType Application -ErrorAction Stop)) {
        $gitDirectory = Split-Path $gitCommand.Source -Parent
        while ($gitDirectory -and -not $bashPath) {
            $candidate = Join-Path $gitDirectory 'bin\bash.exe'
            if (Test-Path -LiteralPath $candidate -PathType Leaf) {
                $bashPath = $candidate
            }
            $gitDirectory = Split-Path $gitDirectory -Parent
        }
        if ($bashPath) { break }
    }
    if (-not $bashPath) {
        throw 'Git for Windows Bash is required to run the generated node commands.'
    }
    # sudo as a shell function for stand-ins that are shell functions: environment assignments apply to the called function only
    $sudoStandIn = 'sudo() { ( while case $1 in *=*) true;; *) false;; esac; do export $1; shift; done; $@ ); }'

    # Runs a generated node command in Git Bash, with stand-ins for sudo, systemctl, crictl and sleep
    # that record their calls. Returns the exit code and the recorded calls.
    function Invoke-NodeCommandWithStandIns {
        param (
            [string] $Command,
            [string] $ActiveUnits = '',
            [string] $MissingUnits = '',
            [string] $Containers = '',
            [string] $Pods = '',
            [int] $CriFailures = 0,
            [string] $ExistingPaths = '',
            [switch] $ContainerdInstalledByK2s
        )
        $standIns = @{
            sudo      = @'
#!/bin/sh
exec "$@"
'@
            systemctl = @'
#!/bin/sh
echo "systemctl $*" >> "$K2S_TEST_LOG"
case "$1" in
  is-active)
    for unit in $K2S_TEST_ACTIVE; do
      case " $* " in *" $unit "*) exit 0 ;; esac
    done
    exit 3 ;;
  disable)
    for unit in $K2S_TEST_MISSING; do
      case " $* " in *" $unit "*) echo "Unit file $unit.service does not exist." >&2; exit 1 ;; esac
    done ;;
esac
exit 0
'@
            crictl    = @'
#!/bin/sh
echo "crictl $*" >> "$K2S_TEST_LOG"
case " $* " in
  *" ps -q "*) for container in $K2S_TEST_CONTAINERS; do echo "$container"; done ;;
  *" pods -q "*) for pod in $K2S_TEST_PODS; do echo "$pod"; done ;;
  *" version "*)
    attempts=$(grep -c ' version$' "$K2S_TEST_LOG")
    [ "$attempts" -gt "$K2S_TEST_CRI_FAILURES" ] || exit 1
    echo 'RuntimeName: stand-in' ;;
esac
exit 0
'@
            grep      = @'
#!/bin/sh
# only the ownership probe of containerd is answered here
case "$*" in
  *"Managed by K2s"*) [ "$K2S_TEST_CONTAINERD_OWNED" = yes ]; exit $? ;;
esac
exec /usr/bin/grep "$@"
'@
            sleep     = @'
#!/bin/sh
exit 0
'@
            test      = @'
#!/bin/sh
# only the existence checks of the containerd probe are answered here
if [ "$1" = -e ]; then
  for path in $K2S_TEST_EXISTING_PATHS; do [ "$2" = "$path" ] && exit 0; done
  exit 1
fi
exec /usr/bin/test "$@"
'@
        }
        $binPath = Join-Path $TestDrive 'standins'
        New-Item -Path $binPath -ItemType Directory -Force | Out-Null
        foreach ($name in $standIns.Keys) {
            [System.IO.File]::WriteAllText((Join-Path $binPath $name), ($standIns[$name] -replace "`r`n", "`n") + "`n")
        }
        $logPath = Join-Path $TestDrive 'calls.log'
        Set-Content -Path $logPath -Value $null
        $shellBinPath = (& $bashPath -c 'cygpath -u "$1"' -- $binPath).Trim()

        $env:K2S_TEST_LOG = $logPath.Replace('\', '/')
        $env:K2S_TEST_ACTIVE = $ActiveUnits
        $env:K2S_TEST_MISSING = $MissingUnits
        $env:K2S_TEST_CONTAINERS = $Containers
        $env:K2S_TEST_PODS = $Pods
        $env:K2S_TEST_CRI_FAILURES = "$CriFailures"
        $env:K2S_TEST_CONTAINERD_OWNED = if ($ContainerdInstalledByK2s) { 'yes' } else { 'no' }
        $env:K2S_TEST_EXISTING_PATHS = $ExistingPaths
        try {
            $output = @(& $bashPath -c "export PATH=${shellBinPath}:`$PATH; $Command" 2>&1)
            $exitCode = $LASTEXITCODE
        }
        finally {
            Remove-Item Env:K2S_TEST_LOG, Env:K2S_TEST_ACTIVE, Env:K2S_TEST_MISSING, Env:K2S_TEST_CONTAINERS, Env:K2S_TEST_PODS, Env:K2S_TEST_CRI_FAILURES, Env:K2S_TEST_CONTAINERD_OWNED, Env:K2S_TEST_EXISTING_PATHS -ErrorAction SilentlyContinue
        }
        return [pscustomobject]@{ ExitCode = $exitCode; Calls = @(Get-Content -Path $logPath | Where-Object { $_ }); Output = $output }
    }
}

Describe 'Linux container runtime of the cluster' -Tag 'unit', 'ci', 'container-runtime' {
    It 'resolves socket and service of <Configured> when no runtime is named' -ForEach @(
        @{ Configured = 'containerd'; Socket = 'unix:///run/containerd/containerd.sock'; Service = 'containerd' }
        @{ Configured = 'crio'; Socket = 'unix:///run/crio/crio.sock'; Service = 'crio' }
    ) {
        Mock -ModuleName $moduleName Get-ConfigLinuxContainerRuntime { $Configured }

        Get-LinuxContainerRuntimeCriSocket | Should -BeExactly $Socket
        Get-LinuxContainerRuntimeServiceName | Should -BeExactly $Service
    }

    It 'prefers the named runtime over the one of the cluster' {
        Mock -ModuleName $moduleName Get-ConfigLinuxContainerRuntime { 'crio' }

        Get-LinuxContainerRuntimeCriSocket -Runtime 'containerd' | Should -BeExactly 'unix:///run/containerd/containerd.sock'
        Get-LinuxContainerRuntimeServiceName -Runtime 'containerd' | Should -BeExactly 'containerd'
    }

    It 'rejects an unsupported runtime' {
        { Get-LinuxContainerRuntimeCriSocket -Runtime 'docker' } | Should -Throw
        { Get-LinuxContainerRuntimeServiceName -Runtime 'docker' } | Should -Throw
    }
}

Describe 'Get-LinuxContainerRuntimeSelectionCommands' -Tag 'unit', 'ci', 'container-runtime' {
    It 'stops <Other> before <Runtime> is enabled, and points crictl to <Runtime>' -ForEach @(
        @{ Runtime = 'containerd'; Other = 'crio'; Disabled = @('crio'); Guard = ''; Socket = 'unix:///run/containerd/containerd.sock' }
        @{ Runtime = 'crio'; Other = 'containerd'; Disabled = @('buildkit', 'containerd'); Guard = "sudo grep -qs '^# Managed by K2s' /etc/containerd/config.toml || exit 0; "; Socket = 'unix:///run/crio/crio.sock' }
    ) {
        $commands = @(Get-LinuxContainerRuntimeSelectionCommands -Runtime $Runtime)

        $disableCommands = @($commands | Where-Object { $_ -match 'systemctl disable' })
        $disableCommands | Should -Be @($Disabled | ForEach-Object { "${Guard}sudo systemctl disable --now $_ 2>/dev/null || true" })
        $enableIndex = [array]::FindIndex([string[]]$commands, [Predicate[string]] { param($c) $c -match "systemctl enable --now $Runtime;" })
        $enableIndex | Should -BeGreaterThan ([array]::IndexOf($commands, $disableCommands[-1]))
        $commands[$enableIndex - 3] | Should -BeLike "${Guard}if systemctl is-active --quiet $Other; then*exit 1; fi"
        @($commands | Where-Object { $_ -match 'systemctl enable' }).Count | Should -Be 1

        $crictlCommand = $commands | Where-Object { $_ -match '/etc/crictl\.yaml' }
        $crictlCommand -match "^echo '([A-Za-z0-9+/=]+)' \| base64 -d \| sudo tee /etc/crictl\.yaml > /dev/null$" | Should -BeTrue
        [System.Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($Matches[1])) |
            Should -BeExactly "runtime-endpoint: $Socket`nimage-endpoint: $Socket`ntimeout: 30`n"

        $commands[-1] | Should -BeExactly (Get-LinuxContainerRuntimeReadinessCommand -Runtime $Runtime)
        $commands[-1] | Should -BeLike "*crictl --runtime-endpoint $Socket version"
    }

    It 'selects the runtime of the cluster when no runtime is named' {
        Mock -ModuleName $moduleName Get-ConfigLinuxContainerRuntime { 'crio' }

        Get-LinuxContainerRuntimeSelectionCommands | Should -Be (Get-LinuxContainerRuntimeSelectionCommands -Runtime 'crio')
    }
}

Describe 'Generated node commands in a shell' -Tag 'unit', 'ci', 'container-runtime' {
    It 'disables a runtime that is not installed without failing' {
        foreach ($command in (Get-LinuxContainerRuntimeDisableCommands -Runtime 'crio')) {
            (Invoke-NodeCommandWithStandIns -Command $command -MissingUnits 'crio').ExitCode | Should -Be 0
        }
    }

    It 'disables the containerd that K2s installed' {
        $commands = @(Get-LinuxContainerRuntimeDisableCommands -Runtime 'containerd')

        (Invoke-NodeCommandWithStandIns -Command $commands[0] -ContainerdInstalledByK2s).Calls | Should -Be 'systemctl disable --now buildkit'
        (Invoke-NodeCommandWithStandIns -Command $commands[1] -ContainerdInstalledByK2s).Calls | Should -Be 'systemctl disable --now containerd'
        (Invoke-NodeCommandWithStandIns -Command $commands[-1] -ContainerdInstalledByK2s -ActiveUnits 'containerd').ExitCode | Should -Be 1
    }

    It 'leaves a containerd alone that came with the machine' {
        foreach ($command in (Get-LinuxContainerRuntimeDisableCommands -Runtime 'containerd')) {
            $result = Invoke-NodeCommandWithStandIns -Command $command -ActiveUnits 'containerd'

            $result.ExitCode | Should -Be 0
            $result.Calls.Count | Should -Be 0
        }
    }

    It 'tells a containerd that came with the machine from the containerd of K2s and from none' {
        $command = Get-ContainerdForeignProbeCommand

        (Invoke-NodeCommandWithStandIns -Command $command -ContainerdInstalledByK2s -ExistingPaths '/usr/bin/containerd').Output | Should -Be 'managed'
        (Invoke-NodeCommandWithStandIns -Command $command -ExistingPaths '/usr/bin/containerd').Output | Should -Be 'foreign /usr/bin/containerd'
        (Invoke-NodeCommandWithStandIns -Command $command).Output | Should -Be 'none'
    }

    It 'fails when the runtime is still active after it was disabled' {
        $commands = @(Get-LinuxContainerRuntimeDisableCommands -Runtime 'crio')

        (Invoke-NodeCommandWithStandIns -Command $commands[-1] -ActiveUnits 'crio').ExitCode | Should -Be 1
        (Invoke-NodeCommandWithStandIns -Command $commands[-1]).ExitCode | Should -Be 0
    }

    It 'waits until the runtime answers CRI requests' {
        $result = Invoke-NodeCommandWithStandIns -Command (Get-LinuxContainerRuntimeReadinessCommand -Runtime 'containerd') -CriFailures 3

        $result.ExitCode | Should -Be 0
        $result.Calls.Count | Should -Be 5
        $result.Calls | Select-Object -Unique | Should -Be 'crictl --runtime-endpoint unix:///run/containerd/containerd.sock version'
    }

    It 'fails when the runtime never answers CRI requests' {
        $result = Invoke-NodeCommandWithStandIns -Command (Get-LinuxContainerRuntimeReadinessCommand -Runtime 'containerd') -CriFailures 100

        $result.ExitCode | Should -Not -Be 0
        $result.Calls.Count | Should -Be 11
    }

    It 'stops kubelet, gives the containers time to end, then stops the pods, BuildKit and containerd' {
        $result = Invoke-NodeCommandWithStandIns -Command (Get-LinuxNodeServicesStopCommand -Runtime 'containerd') -Containers 'container-a' -Pods 'pod-a pod-b'

        $result.ExitCode | Should -Be 0
        $result.Calls | Should -Be @(
            'systemctl stop kubelet',
            'crictl --runtime-endpoint unix:///run/containerd/containerd.sock ps -q',
            'crictl --runtime-endpoint unix:///run/containerd/containerd.sock stop --timeout 30 container-a',
            'crictl --runtime-endpoint unix:///run/containerd/containerd.sock pods -q',
            'crictl --runtime-endpoint unix:///run/containerd/containerd.sock stopp pod-a',
            'crictl --runtime-endpoint unix:///run/containerd/containerd.sock stopp pod-b',
            'systemctl stop buildkit',
            'systemctl stop containerd'
        )
    }
}

Describe 'Linux node services' -Tag 'unit', 'ci', 'container-runtime' {
    It 'starts only containerd on a containerd node' {
        Get-LinuxNodeServicesStartCommand -Runtime 'containerd' | Should -BeExactly 'sudo systemctl start containerd && sudo systemctl start kubelet'
    }

    It 'keeps the CRI-O commands as they were before the runtime selection' {
        Get-LinuxNodeServicesStartCommand -Runtime 'crio' |
            Should -BeExactly 'sudo systemctl start crio 2>/dev/null || true; sudo systemctl start containerd 2>/dev/null || true; sudo systemctl start kubelet'
        Get-LinuxNodeServicesStopCommand -Runtime 'crio' |
            Should -BeExactly 'sudo systemctl stop kubelet; sudo systemctl stop crio || true; sudo systemctl stop containerd || true'
    }
}

Describe 'Image archives of a Linux node' -Tag 'unit', 'ci', 'container-runtime' {
    BeforeAll {
        # Stand-ins for a containerd node. ctr reports the image INCOMPLETE_IMAGE as incomplete until nerdctl
        # fetched its content, which fails when FETCH_RESULT is not 0. The calls are recorded through
        # descriptor 3, because the commands under test discard the output of the tools.
        $contentStandIns = 'exec 3>&1; marker=$(mktemp -u); cleanup() { rm -f $marker; }; trap cleanup EXIT; dpkg() { echo amd64; }; ' +
        'ctr() { case $* in ' +
        '*check*) if [ -e $marker ] || [ ${5#name==} != $INCOMPLETE_IMAGE ]; then echo ref type digest complete 3/3; else echo ref type digest incomplete 1/3; fi;; ' +
        '*ls\ -q*) echo registry.example/app:1; echo registry.example/app@sha256:abc; echo sha256:def; echo registry.example/base:2;; ' +
        '*ls*) echo REF TYPE DIGEST; echo ref type sha256:abc;; ' +
        '*export*) echo ctr $* >&3; return ${EXPORT_RESULT:-0};; esac; }; ' +
        'nerdctl() { echo nerdctl $* ${HTTPS_PROXY:+via $HTTPS_PROXY} >&3; [ $FETCH_RESULT = 0 ] && touch $marker; return $FETCH_RESULT; }; ' + $sudoStandIn
    }

    BeforeEach {
        Mock -ModuleName $moduleName Get-ConfiguredKubeSwitchIP { '172.19.1.1' }
    }

    It 'uses the image store of containerd that the kubelet reads' {
        Get-LinuxContainerRuntimeImageExportCommand -Runtime 'containerd' -Image 'registry.k8s.io/pause:3.10' -ArchivePath '/tmp/pause.tar' |
            Should -BeLikeExactly '*; sudo ctr -n k8s.io images export --platform linux/$(dpkg --print-architecture) /tmp/pause.tar registry.k8s.io/pause:3.10 2>&1'
        Get-LinuxContainerRuntimeImageImportCommand -Runtime 'containerd' -ArchivePath '/tmp/import.tar' |
            Should -BeExactly 'sudo ctr -n k8s.io images import --local --sync-fs /tmp/import.tar 2>&1 && sudo sync'
    }

    It 'exports a complete containerd image without contacting its registry' {
        $command = Get-LinuxContainerRuntimeImageExportCommand -Runtime 'containerd' -Image 'registry.example/app:1' -ArchivePath '/tmp/app.tar'

        $calls = @(& $bashPath -c "INCOMPLETE_IMAGE=none; FETCH_RESULT=1; $contentStandIns; $command")

        $LASTEXITCODE | Should -Be 0
        $calls | Should -Be @('ctr -n k8s.io images export --platform linux/amd64 /tmp/app.tar registry.example/app:1')
    }

    It 'fetches the content that a containerd image lacks before the export, by the digest of the image' {
        $command = Get-LinuxContainerRuntimeImageExportCommand -Runtime 'containerd' -Image 'registry.example/app:1' -ArchivePath '/tmp/app.tar'

        $calls = @(& $bashPath -c "INCOMPLETE_IMAGE=registry.example/app:1; FETCH_RESULT=0; $contentStandIns; $command")

        $LASTEXITCODE | Should -Be 0
        $calls | Should -Be @(
            'nerdctl -n k8s.io pull --unpack=false -q registry.example/app@sha256:abc via http://172.19.1.1:8181',
            'ctr -n k8s.io images export --platform linux/amd64 /tmp/app.tar registry.example/app:1'
        )
    }

    It 'names the containerd image whose content cannot be fetched and reports the failure of the export' {
        $command = Get-LinuxContainerRuntimeImageExportCommand -Runtime 'containerd' -Image 'registry.example/app:1' -ArchivePath '/tmp/app.tar'

        $calls = @(& $bashPath -c "INCOMPLETE_IMAGE=registry.example/app:1; FETCH_RESULT=1; EXPORT_RESULT=7; $contentStandIns; $command")

        $LASTEXITCODE | Should -Be 7
        $calls[1] | Should -BeExactly '[ImageContent] The content of registry.example/app:1 is not complete on this node and could not be fetched from its registry'
        $calls[2] | Should -BeLike 'ctr * export *'
    }

    It 'completes every named image of a containerd node and fails at the first image that stays incomplete' {
        $command = Get-ContainerdImageContentCompletionCommand -EnvironmentPrefix 'HTTPS_PROXY=http://proxy:8181 '

        # the names by digest and by ID of the image store are not fetched: they address the content of a named image
        & $bashPath -c "INCOMPLETE_IMAGE=registry.example/base:2; FETCH_RESULT=0; $contentStandIns; $command" |
            Should -Be 'nerdctl -n k8s.io pull --unpack=false -q registry.example/base@sha256:abc via http://proxy:8181'
        $LASTEXITCODE | Should -Be 0

        $calls = @(& $bashPath -c "INCOMPLETE_IMAGE=registry.example/app:1; FETCH_RESULT=1; $contentStandIns; $command")
        $LASTEXITCODE | Should -Be 1
        $calls.Count | Should -Be 2
        $calls[1] | Should -BeExactly '[ImageContent] The content of registry.example/app:1 is not complete'
    }

    It 'keeps the Buildah commands for CRI-O' {
        Get-LinuxContainerRuntimeImageExportCommand -Runtime 'crio' -Image 'registry.k8s.io/pause:3.10' -ArchivePath '/tmp/pause.tar' |
            Should -BeExactly 'sudo buildah push registry.k8s.io/pause:3.10 oci-archive:/tmp/pause.tar:registry.k8s.io/pause:3.10 2>&1'
        Get-LinuxContainerRuntimeImageImportCommand -Runtime 'crio' -ArchivePath '/tmp/import.tar' |
            Should -BeExactly 'sudo buildah pull oci-archive:/tmp/import.tar 2>&1'
        Get-LinuxContainerRuntimeImageStoreSyncCommand -Runtime 'crio' | Should -BeExactly ''
    }

    It 'exports a CRI-O image by its ID in the requested archive format' {
        Get-LinuxContainerRuntimeImageExportCommand -Runtime 'crio' -Image 'docker.io/library/nginx:1.29' -ImageId '0123456789ab' -ArchivePath '/tmp/0123456789ab.tar' -DockerArchive |
            Should -BeExactly 'sudo buildah push 0123456789ab docker-archive:/tmp/0123456789ab.tar:docker.io/library/nginx:1.29 2>&1'
    }

    It 'exports a containerd image by its name, in one archive for both formats' {
        Get-LinuxContainerRuntimeImageExportCommand -Runtime 'containerd' -Image 'docker.io/library/nginx:1.29' -ImageId '0123456789ab' -ArchivePath '/tmp/0123456789ab.tar' -DockerArchive |
            Should -BeLikeExactly '*; sudo ctr -n k8s.io images export --platform linux/$(dpkg --print-architecture) /tmp/0123456789ab.tar docker.io/library/nginx:1.29 2>&1'
    }
}

Describe 'Image commands of a Linux node' -Tag 'unit', 'ci', 'container-runtime' {
    It 'keeps the Buildah commands of a CRI-O node as they were' {
        Get-LinuxContainerRuntimeImageListCommand -Runtime 'crio' | Should -BeExactly 'sudo buildah images'
        Get-LinuxContainerRuntimeImagePullCommand -Runtime 'crio' -Image 'nginx:1.29' -EnvironmentPrefix 'HTTPS_PROXY=http://172.19.1.1:8181 HTTP_PROXY=http://172.19.1.1:8181 ' |
            Should -BeExactly 'sudo HTTPS_PROXY=http://172.19.1.1:8181 HTTP_PROXY=http://172.19.1.1:8181 buildah pull nginx:1.29 2>&1'
        Get-LinuxContainerRuntimeImagePullCommand -Runtime 'crio' -Image 'k2s.registry.local/app:1' -Insecure |
            Should -BeExactly 'sudo buildah pull --tls-verify=false k2s.registry.local/app:1 2>&1'
        Get-LinuxContainerRuntimeImagePushCommand -Runtime 'crio' -Image 'registry.example/app:1' | Should -BeExactly 'sudo buildah push registry.example/app:1 2>&1'
        Get-LinuxContainerRuntimeImagePushCommand -Runtime 'crio' -Image 'k2s.registry.local/app:1' -Insecure |
            Should -BeExactly 'sudo buildah push --tls-verify=false k2s.registry.local/app:1 2>&1'
        Get-LinuxContainerRuntimeImagePushCommand -Runtime 'crio' -Image 'k2s.registry.local/app:1' -Destination 'docker://172.19.1.100:30500/app:1' -Insecure |
            Should -BeExactly 'sudo buildah push --tls-verify=false k2s.registry.local/app:1 docker://172.19.1.100:30500/app:1 2>&1'
        Get-LinuxContainerRuntimeImageTagCommand -Runtime 'crio' -SourceImage 'app:1' -TargetImage 'k2s.registry.local/app:1' |
            Should -BeExactly 'sudo buildah tag app:1 k2s.registry.local/app:1 2>&1'
    }

    It 'addresses the image store of containerd that the kubelet reads' {
        Get-LinuxContainerRuntimeImageListCommand -Runtime 'containerd' | Should -BeExactly 'sudo crictl images 2>/dev/null'
        Get-LinuxContainerRuntimeImagePullCommand -Runtime 'containerd' -Image 'nginx:1.29' -EnvironmentPrefix 'HTTPS_PROXY=http://172.19.1.1:8181 ' |
            Should -BeExactly 'sudo HTTPS_PROXY=http://172.19.1.1:8181 DOCKER_CONFIG=/root/.config/containers nerdctl -n k8s.io pull -q nginx:1.29 2>&1 && sudo sync'
        Get-LinuxContainerRuntimeImagePullCommand -Runtime 'containerd' -Image 'k2s.registry.local/app:1' -Insecure |
            Should -BeExactly 'sudo DOCKER_CONFIG=/root/.config/containers nerdctl -n k8s.io --insecure-registry pull -q k2s.registry.local/app:1 2>&1 && sudo sync'
        Get-LinuxContainerRuntimeImagePushCommand -Runtime 'containerd' -Image 'k2s.registry.local/app:1' -Insecure |
            Should -BeExactly 'sudo DOCKER_CONFIG=/root/.config/containers nerdctl -n k8s.io --insecure-registry push -q k2s.registry.local/app:1 2>&1'
        Get-LinuxContainerRuntimeImageTagCommand -Runtime 'containerd' -SourceImage 'app:1' -TargetImage 'k2s.registry.local/app:1' |
            Should -BeExactly 'sudo nerdctl -n k8s.io tag app:1 k2s.registry.local/app:1 2>&1'
    }

    It 'pushes a containerd image to another destination under a temporary name' {
        $command = Get-LinuxContainerRuntimeImagePushCommand -Runtime 'containerd' -Image 'k2s.registry.local/app:1' -Destination 'docker://172.19.1.100:30500/app:1' -Insecure
        $command | Should -Not -Match 'docker://'

        # stand-ins: nerdctl records its arguments and whether it got the credentials of the node; the push fails when PUSH_RESULT is not 0
        $standIns = 'nerdctl() { echo nerdctl $* ${DOCKER_CONFIG:+with credentials}; case $* in *push*) return $PUSH_RESULT;; esac; }; ' + $sudoStandIn
        $calls = @(& $bashPath -c "PUSH_RESULT=0; $standIns; $command")
        $LASTEXITCODE | Should -Be 0
        $calls | Should -Be @(
            'nerdctl -n k8s.io tag k2s.registry.local/app:1 172.19.1.100:30500/app:1',
            'nerdctl -n k8s.io --insecure-registry push -q 172.19.1.100:30500/app:1 with credentials'
        )

        & $bashPath -c "PUSH_RESULT=7; $standIns; $command" | Out-Null
        $LASTEXITCODE | Should -Be 7
    }

    It 'keeps the Buildah build of a CRI-O node as it was' {
        Get-LinuxContainerRuntimeImageBuildCommand -Runtime 'crio' -Image 'app:1' -Dockerfile 'Dockerfile.ForBuild.tmp' -Context 'app' -SecretArguments ' ' |
            Should -BeExactly 'sudo buildah bud -f Dockerfile.ForBuild.tmp --force-rm --no-cache   -t app:1 app'
        Get-LinuxContainerRuntimeImageBuildCommand -Runtime 'crio' -Image 'app:1' -Dockerfile 'Dockerfile.ForBuild.tmp' -Context 'app' -BuildArguments '--build-arg A=1 --build-arg B=2' -SecretArguments '--secret id=gitconfig,src=gitconfig --secret id=npmrc,src=.npmrc' |
            Should -BeExactly 'sudo buildah bud --build-arg A=1 --build-arg B=2 -f Dockerfile.ForBuild.tmp --force-rm --no-cache --secret id=gitconfig,src=gitconfig --secret id=npmrc,src=.npmrc -t app:1 app'
    }

    It 'builds on a containerd node with nerdctl into the image store that the kubelet reads' {
        $command = Get-LinuxContainerRuntimeImageBuildCommand -Runtime 'containerd' -Image 'app:1' -Dockerfile 'Dockerfile.ForBuild.tmp' -Context 'app' -BuildArguments '--build-arg A=1' -SecretArguments '--secret id=npmrc,src=.npmrc'
        $command | Should -BeExactly 'sudo systemctl start buildkit && sudo DOCKER_CONFIG=/root/.config/containers nerdctl -n k8s.io build --build-arg A=1 -f Dockerfile.ForBuild.tmp --no-cache --secret id=npmrc,src=.npmrc -t app:1 app'
    }

    It 'does not build on a containerd node when BuildKit cannot be started' {
        $command = Get-LinuxContainerRuntimeImageBuildCommand -Runtime 'containerd' -Image 'app:1' -Dockerfile 'Dockerfile.ForBuild.tmp' -Context 'app'

        # stand-ins: both tools record their arguments; BuildKit does not start when BUILDKIT_RESULT is not 0
        $standIns = 'systemctl() { echo systemctl $*; return $BUILDKIT_RESULT; }; nerdctl() { echo nerdctl $*; }; ' + $sudoStandIn
        $calls = @(& $bashPath -c "BUILDKIT_RESULT=0; $standIns; $command")
        $LASTEXITCODE | Should -Be 0
        $calls | Should -Be @('systemctl start buildkit', 'nerdctl -n k8s.io build -f Dockerfile.ForBuild.tmp --no-cache -t app:1 app')

        $calls = @(& $bashPath -c "BUILDKIT_RESULT=5; $standIns; $command")
        $LASTEXITCODE | Should -Be 5
        $calls | Should -Be @('systemctl start buildkit')
    }

    It 'sends nerdctl through the proxy of the Windows host, except for the registry of the cluster' {
        Mock -ModuleName $moduleName Get-ConfiguredKubeSwitchIP { '172.19.1.1' }
        $prefix = Get-LinuxContainerRuntimeProxyEnvironmentPrefix -Runtime 'containerd' -Reference 'registry.example/app:1'

        # stand-in: nerdctl records its arguments and the proxy that it got; the image store is not written to a disk here
        $standIns = 'nerdctl() { echo nerdctl $* via ${HTTPS_PROXY:-no proxy} except ${NO_PROXY:-nothing}; }; sync() { :; }; ' + $sudoStandIn
        $viaProxy = 'via http://172.19.1.1:8181 except k2s.registry.local,localhost,127.0.0.1'
        & $bashPath -c "$standIns; $(Get-LinuxContainerRuntimeImagePullCommand -Runtime 'containerd' -Image 'registry.example/app:1' -EnvironmentPrefix $prefix)" |
            Should -Be "nerdctl -n k8s.io pull -q registry.example/app:1 $viaProxy"
        & $bashPath -c "$standIns; $(Get-LinuxContainerRuntimeImagePushCommand -Runtime 'containerd' -Image 'registry.example/app:1' -EnvironmentPrefix $prefix)" |
            Should -Be "nerdctl -n k8s.io push -q registry.example/app:1 $viaProxy"

        Get-LinuxContainerRuntimeProxyEnvironmentPrefix -Runtime 'containerd' -Reference 'k2s.registry.local/app:1' | Should -BeExactly ''
        Get-LinuxContainerRuntimeProxyEnvironmentPrefix -Runtime 'containerd' -Reference 'k2s.registry.local:30500' | Should -BeExactly ''
        Get-LinuxContainerRuntimeProxyEnvironmentPrefix -Runtime 'crio' -Reference 'registry.example/app:1' | Should -BeExactly ''
    }

    It 'gives the steps of a containerd build the proxy as build arguments, before the arguments of the caller' {
        $proxy = 'http://172.19.1.1:8181'
        $command = Get-LinuxContainerRuntimeImageBuildCommand -Runtime 'containerd' -Image 'app:1' -Dockerfile 'Dockerfile' -Context 'app' -BuildArguments '--build-arg HTTP_PROXY=http://own.example:3128' -Proxy $proxy

        $excluded = 'k2s.registry.local,localhost,127.0.0.1'
        $command | Should -BeLikeExactly "* build --build-arg HTTP_PROXY=$proxy --build-arg HTTPS_PROXY=$proxy --build-arg http_proxy=$proxy --build-arg https_proxy=$proxy --build-arg NO_PROXY=$excluded --build-arg no_proxy=$excluded --build-arg HTTP_PROXY=http://own.example:3128 -f Dockerfile *"
        Get-LinuxContainerRuntimeImageBuildCommand -Runtime 'crio' -Image 'app:1' -Dockerfile 'Dockerfile' -Context 'app' -Proxy $proxy | Should -Not -Match 'proxy'
    }

    It 'gives nerdctl the proxy for a containerd build, because nerdctl fetches the access token of a registry' {
        $proxy = 'http://172.19.1.1:8181'
        $command = Get-LinuxContainerRuntimeImageBuildCommand -Runtime 'containerd' -Image 'app:1' -Dockerfile 'Dockerfile' -Context 'app' -Proxy $proxy

        # stand-ins: nerdctl prints the proxy settings that it runs with; sudo takes the assignments as sudo does
        $standIns = 'systemctl() { :; }; nerdctl() { echo nerdctl: $HTTP_PROXY $HTTPS_PROXY $NO_PROXY $DOCKER_CONFIG; }; ' + $sudoStandIn
        $output = & $bashPath -c "$standIns; $command"

        $LASTEXITCODE | Should -Be 0
        $output | Should -Be "nerdctl: $proxy $proxy k2s.registry.local,localhost,127.0.0.1 /root/.config/containers"
        Get-LinuxContainerRuntimeImageBuildCommand -Runtime 'containerd' -Image 'app:1' -Dockerfile 'Dockerfile' -Context 'app' |
            Should -BeLikeExactly '* && sudo DOCKER_CONFIG=/root/.config/containers nerdctl -n k8s.io build *'
    }

    It 'pulls an image of a containerd node only if it is not in the image store, when asked to' {
        $command = Get-LinuxContainerRuntimeImagePullCommand -Runtime 'containerd' -Image 'nginx:1.29' -OnlyIfMissing

        # stand-in: nerdctl records a pull; the image is in the store when IMAGE_PRESENT is 0
        $standIns = 'nerdctl() { case $* in *inspect*) return $IMAGE_PRESENT;; esac; echo nerdctl $*; }; sync() { :; }; ' + $sudoStandIn
        @(& $bashPath -c "IMAGE_PRESENT=0; $standIns; $command").Count | Should -Be 0
        & $bashPath -c "IMAGE_PRESENT=1; $standIns; $command" | Should -Be 'nerdctl -n k8s.io pull -q nginx:1.29'
        Get-LinuxContainerRuntimeImagePullCommand -Runtime 'crio' -Image 'nginx:1.29' -OnlyIfMissing | Should -BeExactly 'sudo buildah pull nginx:1.29 2>&1'
    }

    It 'writes a pulled image of a containerd node to the disk, but not after a failed pull' {
        $command = Get-LinuxContainerRuntimeImagePullCommand -Runtime 'containerd' -Image 'nginx:1.29'

        # stand-ins: both tools record their call; the pull fails when PULL_RESULT is not 0
        $standIns = 'nerdctl() { echo nerdctl $*; return $PULL_RESULT; }; sync() { echo sync; }; ' + $sudoStandIn
        & $bashPath -c "PULL_RESULT=0; $standIns; $command" | Should -Be @('nerdctl -n k8s.io pull -q nginx:1.29', 'sync')
        & $bashPath -c "PULL_RESULT=4; $standIns; $command" | Should -Be 'nerdctl -n k8s.io pull -q nginx:1.29'
        $LASTEXITCODE | Should -Be 4
    }

    It 'removes a name of a containerd image with nerdctl only while the image has another name' {
        $command = Get-ContainerdImageRemovalCommand -ImageId '0123456789abc' -Image 'docker.io/library/nginx:1.29'

        # stand-ins: the image list has one line for each of the IMAGE_NAMES names of the image; removals are recorded
        $standIns = 'crictl() { case $* in images*) for name in $(seq $IMAGE_NAMES); do echo name tag 0123456789abc 10MB; done;; *) echo crictl $*;; esac; }; nerdctl() { echo nerdctl $*; }; ' + $sudoStandIn
        & $bashPath -c "IMAGE_NAMES=2; $standIns; $command" | Should -Be 'nerdctl -n k8s.io rmi docker.io/library/nginx:1.29'
        # nerdctl would leave the image on the node without a name
        & $bashPath -c "IMAGE_NAMES=1; $standIns; $command" | Should -Be 'crictl rmi 0123456789abc'

        $forced = Get-ContainerdImageRemovalCommand -ImageId '0123456789abc' -Image 'docker.io/library/nginx:1.29' -Force
        & $bashPath -c "IMAGE_NAMES=2; $standIns; $forced" | Should -Be 'nerdctl -n k8s.io rmi -f docker.io/library/nginx:1.29'
    }

    It 'removes a containerd image with all its names when only its ID is given' {
        Get-ContainerdImageRemovalCommand -ImageId '0123456789abc' | Should -BeExactly "sudo crictl rmi '0123456789abc' 2>&1"
    }
}

Describe 'Get-ContainerdMirrorHostsToml' -Tag 'unit', 'ci', 'container-runtime' {
    It 'tries the mirror first and falls back to the registry server' {
        $content = Get-ContainerdMirrorHostsToml -Mirror 'mirror.example' -Server 'registry-1.docker.io'

        $content | Should -Not -Match "`r"
        $lines = $content -split "`n"
        $lines[0] | Should -BeExactly 'server = "https://registry-1.docker.io"'
        $mirrorIndex = [array]::IndexOf($lines, '[host."https://mirror.example"]')
        $serverIndex = [array]::IndexOf($lines, '[host."https://registry-1.docker.io"]')
        $mirrorIndex | Should -BeGreaterThan 0
        $serverIndex | Should -BeGreaterThan $mirrorIndex
        $lines[$mirrorIndex + 1] | Should -BeExactly '  capabilities = ["pull", "resolve"]'
        $lines[$mirrorIndex + 2] | Should -BeExactly '  skip_verify = true'
    }
}

Describe 'Get-ContainerdRegistryConfigCommands' -Tag 'unit', 'ci', 'container-runtime' {
    It 'writes the hosts.toml into the directory of the registry' {
        $commands = Get-ContainerdRegistryConfigCommands -Registry 'registry.example:5000' -HostsToml 'server = "https://registry.example:5000"'

        $commands.Count | Should -Be 2
        $commands[0] | Should -BeExactly 'sudo mkdir -p /etc/containerd/certs.d/registry.example:5000'
        $commands[1] | Should -BeLike "echo '*' | base64 -d | sudo tee /etc/containerd/certs.d/registry.example:5000/hosts.toml > /dev/null"
    }

    It 'keeps the TOML quotes through Windows native argument parsing and Bash' {
        $hostsToml = Get-ContainerdMirrorHostsToml -Mirror 'mirror.example' -Server 'registry-1.docker.io'
        $commands = Get-ContainerdRegistryConfigCommands -Registry 'docker.io' -HostsToml $hostsToml
        $commands[1] | Should -Not -Match '"'

        $targetPath = Join-Path $TestDrive 'hosts.toml'
        $shellPath = (& $bashPath -c 'cygpath -u "$1"' -- $targetPath).Trim()
        $LASTEXITCODE | Should -Be 0
        $command = $commands[1].Replace('sudo tee /etc/containerd/certs.d/docker.io/hosts.toml', "tee '$shellPath'")
        & $bashPath -c $command | Out-Null
        $LASTEXITCODE | Should -Be 0

        [System.IO.File]::ReadAllText($targetPath) | Should -BeExactly ($hostsToml + "`n")
    }

    It 'rejects the registry name <Registry>' -ForEach @(
        @{ Registry = 'registry.example; reboot' }
        @{ Registry = "registry.example'" }
        @{ Registry = '../etc' }
        @{ Registry = '' }
    ) {
        { Get-ContainerdRegistryConfigCommands -Registry $Registry -HostsToml 'server = "https://registry.example"' } |
            Should -Throw '*Invalid registry name*'
    }
}

Describe 'Registry of a Linux node with containerd' -Tag 'unit', 'ci', 'container-runtime' {
    BeforeAll {
        $installedConfig = @(
            '# Managed by K2s', 'version = 2', '',
            '[plugins."io.containerd.grpc.v1.cri".registry]', '  config_path = "/etc/containerd/certs.d"', '',
            '  [plugins."io.containerd.grpc.v1.cri".registry.configs."shsk2s.azurecr.io".auth]', '    auth = "installed"'
        )
        $installedBuildKitConfig = @('# Managed by K2s', '[worker.containerd]', '  enabled = true')

        # Runs the commands against copies of the configuration files of a node; returns the systemctl calls
        function Invoke-RegistryCommands {
            param ([string[]] $Commands)
            $command = ($Commands -join ' && ').Replace('/etc/containerd/config.toml', $script:containerdConfig).Replace('/etc/buildkit/buildkitd.toml', $script:buildKitConfig).Replace('/etc/containerd/certs.d', $script:registryDirectory)
            $result = Invoke-NodeCommandWithStandIns -Command $command
            $result.ExitCode | Should -Be 0
            return @($result.Calls)
        }

        function Initialize-NodeConfiguration {
            $nodePath = Join-Path $TestDrive 'node'
            Remove-Item -Path $nodePath -Recurse -Force -ErrorAction SilentlyContinue
            New-Item -Path (Join-Path $nodePath 'certs.d') -ItemType Directory -Force | Out-Null
            [System.IO.File]::WriteAllText((Join-Path $nodePath 'config.toml'), ($installedConfig -join "`n") + "`n")
            [System.IO.File]::WriteAllText((Join-Path $nodePath 'buildkitd.toml'), ($installedBuildKitConfig -join "`n") + "`n")
            $shellNodePath = (& $bashPath -c 'cygpath -u "$1"' -- $nodePath).Trim()
            $script:containerdConfig = "$shellNodePath/config.toml"
            $script:buildKitConfig = "$shellNodePath/buildkitd.toml"
            $script:registryDirectory = "$shellNodePath/certs.d"
            return $nodePath
        }

        function Get-ConfigurationLines {
            param ([string] $Path)
            return @([System.IO.File]::ReadAllText($Path) -split "`n" | Where-Object { $_ -ne '' })
        }
    }

    It 'describes a directly accessed registry as on the Windows node' {
        (Get-ContainerdRegistryHostsToml -Registry 'registry.example:5000' -PlainHttp -SkipVerify) -split "`n" | Should -Be @(
            '[host."http://registry.example:5000"]', '  capabilities = ["pull", "resolve", "push"]', '  skip_verify = true', '  plain_http = true'
        )
        (Get-ContainerdRegistryHostsToml -Registry 'registry.example') -split "`n" | Should -Be @(
            '[host."https://registry.example"]', '  capabilities = ["pull", "resolve", "push"]', '  skip_verify = false', '  plain_http = false'
        )
    }

    It 'logs in with the credentials file of the node and the password on standard input' {
        $password = 'p@ss ''w"ord$1 %s'
        $command = Get-ContainerdRegistryLoginCommand -Registry 'registry.example:5000' -UserName "o'brien" -Password $password -EnvironmentPrefix 'HTTPS_PROXY=http://172.19.1.1:8181 ' -Insecure
        $command | Should -Not -Match '"'
        $command | Should -Not -Match 'p@ss'

        # stand-in: nerdctl records its arguments, whether it got the credentials file and the proxy, and its standard input
        $standIns = 'nerdctl() { echo nerdctl $* ${DOCKER_CONFIG:+with credentials} ${HTTPS_PROXY:+through proxy}; cat; }; ' + $sudoStandIn
        $output = @(& $bashPath -c "$standIns; $command")

        $LASTEXITCODE | Should -Be 0
        $output | Should -Be @(
            "nerdctl -n k8s.io --insecure-registry login -u o'brien --password-stdin registry.example:5000 with credentials through proxy",
            $password
        )
    }

    It 'gives containerd the credentials of a registry once, and takes them away again' {
        $configPath = Join-Path (Initialize-NodeConfiguration) 'config.toml'
        $table = '[plugins."io.containerd.grpc.v1.cri".registry.configs."registry.example:5000".auth]'
        $auth = { param($Credentials) "  auth = `"$([Convert]::ToBase64String([System.Text.Encoding]::UTF8.GetBytes($Credentials)))`"" }

        Invoke-RegistryCommands (Get-ContainerdRegistryAuthCommands -Registry 'registry.example:5000' -UserName 'user' -Password 'first') | Should -Be @('systemctl restart containerd')
        Invoke-RegistryCommands (Get-ContainerdRegistryAuthCommands -Registry 'registry.example:5000' -UserName 'user' -Password 'second') | Should -Be @('systemctl restart containerd')

        Get-ConfigurationLines $configPath | Should -Be ($installedConfig + @(
                '# K2s registry auth registry.example:5000 begin', $table, (& $auth 'user:second'), '# K2s registry auth registry.example:5000 end'
            ) | Where-Object { $_ -ne '' })

        # a registry with credentials from the installation keeps them: a second table would stop containerd
        Invoke-RegistryCommands (Get-ContainerdRegistryAuthCommands -Registry 'shsk2s.azurecr.io' -UserName 'user' -Password 'other') | Should -BeNullOrEmpty
        @(Get-ConfigurationLines $configPath | Where-Object { $_ -like '*"shsk2s.azurecr.io".auth]' }).Count | Should -Be 1

        Invoke-RegistryCommands (Get-ContainerdRegistryRemovalCommands -Registry 'registry.example:5000') | Should -Be @('systemctl try-restart buildkit', 'systemctl restart containerd')
        Get-ConfigurationLines $configPath | Should -Be ($installedConfig | Where-Object { $_ -ne '' })
        Invoke-RegistryCommands (Get-ContainerdRegistryRemovalCommands -Registry 'registry.example:5000') | Should -Be @('systemctl try-restart buildkit')
    }

    It 'keeps one BuildKit entry per registry and removes the entries and directories of all registries that match' {
        $nodePath = Initialize-NodeConfiguration
        $buildKitPath = Join-Path $nodePath 'buildkitd.toml'
        foreach ($registry in @('k2s.registry.local', 'k2s.registry.local:30500', 'other.example')) {
            Invoke-RegistryCommands (Get-ContainerdRegistryConfigCommands -Registry $registry -HostsToml (Get-ContainerdRegistryHostsToml -Registry $registry)) | Should -BeNullOrEmpty
        }

        Invoke-RegistryCommands (Get-BuildKitRegistryConfigCommands -Registry 'k2s.registry.local') | Should -Be @('systemctl try-restart buildkit')
        Invoke-RegistryCommands (Get-BuildKitRegistryConfigCommands -Registry 'k2s.registry.local:30500' -PlainHttp) | Out-Null
        Invoke-RegistryCommands (Get-BuildKitRegistryConfigCommands -Registry 'other.example' -SkipVerify) | Out-Null
        Invoke-RegistryCommands (Get-BuildKitRegistryConfigCommands -Registry 'k2s.registry.local' -SkipVerify) | Out-Null
        Invoke-RegistryCommands (Get-BuildKitRegistryConfigCommands -Registry 'docker.io' -Mirror 'mirror.example/proxy' -SkipVerify) | Out-Null

        $otherEntry = @('# K2s registry other.example begin', '[registry."other.example"]', '  http = false', '  insecure = true', '# K2s registry other.example end')
        $mirrorEntries = @(
            '# K2s registry docker.io begin', '[registry."docker.io"]', '  mirrors = ["mirror.example/proxy"]', '# K2s registry docker.io end',
            '# K2s registry mirror.example begin', '[registry."mirror.example"]', '  insecure = true', '# K2s registry mirror.example end'
        )
        Get-ConfigurationLines $buildKitPath | Should -Be ($installedBuildKitConfig + @(
                '# K2s registry k2s.registry.local:30500 begin', '[registry."k2s.registry.local:30500"]', '  http = true', '  insecure = false', '# K2s registry k2s.registry.local:30500 end'
            ) + $otherEntry + @(
                '# K2s registry k2s.registry.local begin', '[registry."k2s.registry.local"]', '  http = false', '  insecure = true', '# K2s registry k2s.registry.local end'
            ) + $mirrorEntries)

        Invoke-RegistryCommands (Get-ContainerdRegistryRemovalCommands -Registry 'k2s.registry.local*') | Should -Be @('systemctl try-restart buildkit')

        Get-ConfigurationLines $buildKitPath | Should -Be ($installedBuildKitConfig + $otherEntry + $mirrorEntries)
        @(Get-ChildItem -Path (Join-Path $nodePath 'certs.d') -Name) | Should -Be @('other.example')
    }

    It 'rejects the registry name <Registry> for a removal' -ForEach @(
        @{ Registry = '*' }
        @{ Registry = 'registry*.example' }
        @{ Registry = 'registry.example/*' }
    ) {
        { Get-ContainerdRegistryRemovalCommands -Registry $Registry } | Should -Throw '*Invalid registry name*'
    }
}

Describe 'containerd stack of a Linux node' -Tag 'unit', 'ci', 'container-runtime' {
    BeforeAll {
        $versionOutputs = @{
            containerd = 'containerd github.com/containerd/containerd/v2 v2.4.3 0aa5fd3c3d4a'
            runc       = "runc version 1.5.3`ncommit: v1.5.3-0-g4ad2f5ad`nspec: 1.2.1`ngo: go1.24.4"
            nerdctl    = 'nerdctl version 2.4.2'
            buildkitd  = 'buildkitd github.com/moby/buildkit v0.35.1 2a7c5b1f'
        }

        # Runs the probe command in Git Bash with the binaries of the stack replaced by scripts in a test
        # directory. Binaries maps a binary name to its version output; ExitCodes to a non-zero exit code.
        function Invoke-StackProbe {
            param (
                [hashtable] $Binaries = @{},
                [hashtable] $ExitCodes = @{}
            )
            $binPath = Join-Path $TestDrive ([guid]::NewGuid().ToString('N'))
            New-Item -Path $binPath -ItemType Directory -Force | Out-Null
            foreach ($name in $Binaries.Keys) {
                $exitCode = if ($ExitCodes.ContainsKey($name)) { $ExitCodes[$name] } else { 0 }
                $script = "#!/bin/sh`n[ `"`$1`" = --version ] || exit 99`necho 'diagnostic on stderr' >&2`ncat <<'EOF'`n$($Binaries[$name])`nEOF`nexit $exitCode`n"
                [System.IO.File]::WriteAllText((Join-Path $binPath $name), $script)
            }
            $shellBinPath = (& $bashPath -c 'cygpath -u "$1"' -- $binPath).Trim()
            $command = (Get-ContainerdStackProbeCommand) -replace '/usr/local/s?bin/', "$shellBinPath/"
            $output = @(& $bashPath -c $command 2>&1)
            return [pscustomobject]@{ ExitCode = $LASTEXITCODE; Output = $output }
        }
    }

    It 'calls the binaries of the stack by their absolute paths' {
        $command = Get-ContainerdStackProbeCommand

        $command | Should -Match 'containerd=/usr/local/bin/containerd runc=/usr/local/sbin/runc nerdctl=/usr/local/bin/nerdctl buildkit=/usr/local/bin/buildkitd'
        $command | Should -Not -Match '"'
    }

    It 'reports the version of each component of an installed stack' {
        $probe = Invoke-StackProbe -Binaries $versionOutputs

        $probe.ExitCode | Should -Be 0
        $stack = ConvertFrom-ContainerdStackProbeOutput -Output $probe.Output
        $stack.State | Should -Be 'Present'
        $stack.Versions.Keys | Should -Be @('containerd', 'runc', 'nerdctl', 'buildkit')
        $stack.Versions.Values | Should -Be @('2.4.3', '1.5.3', '2.4.2', '0.35.1')
        $stack.Errors | Should -BeNullOrEmpty
    }

    It 'reports a node without the stack as absent' {
        $probe = Invoke-StackProbe

        $stack = ConvertFrom-ContainerdStackProbeOutput -Output $probe.Output
        $stack.State | Should -Be 'Absent'
        $stack.Versions | Should -BeNullOrEmpty
        $stack.Errors | Should -BeNullOrEmpty
    }

    It 'tells a failing binary apart from a missing one' {
        $binaries = $versionOutputs.Clone()
        $binaries.Remove('nerdctl')

        $probe = Invoke-StackProbe -Binaries $binaries -ExitCodes @{ runc = 3 }

        $stack = ConvertFrom-ContainerdStackProbeOutput -Output $probe.Output
        $stack.State | Should -Be 'Invalid'
        $stack.Versions | Should -BeNullOrEmpty
        $stack.Errors | Should -Be @(
            "runc: '/usr/local/sbin/runc --version' failed with exit code 3",
            "nerdctl: '/usr/local/bin/nerdctl' is not installed"
        )
    }

    It 'reads the output as one text with Windows line ends and other lines in between' {
        $output = "Warning: Permanently added '172.19.1.100'`r`nK2S_STACK containerd ok containerd github.com/containerd/containerd/v2 v2.4.3 0aa5fd3`r`nK2S_STACK runc ok runc version 1.5.3`r`nK2S_STACK nerdctl ok nerdctl version 2.4.2-rc.1`r`nK2S_STACK buildkit ok buildkitd github.com/moby/buildkit v0.35.1+unknown abc`r`n"

        $stack = ConvertFrom-ContainerdStackProbeOutput -Output $output

        $stack.State | Should -Be 'Present'
        $stack.Versions.Values | Should -Be @('2.4.3', '1.5.3', '2.4.2-rc.1', '0.35.1')
    }

    It 'rejects <Case>' -ForEach @(
        @{ Case = 'an output without a version'; Output = @('K2S_STACK containerd ok containerd dev', 'K2S_STACK runc ok runc version 1.5.3', 'K2S_STACK nerdctl ok nerdctl version 2.4.2', 'K2S_STACK buildkit ok buildkitd v0.35.1'); ExpectedError = "containerd: no version in 'containerd dev'" }
        @{ Case = 'a missing component line'; Output = @('K2S_STACK containerd ok containerd v2.4.3', 'K2S_STACK runc ok runc version 1.5.3', 'K2S_STACK nerdctl ok nerdctl version 2.4.2'); ExpectedError = 'buildkit: no probe result' }
        @{ Case = 'a stack with only some components'; Output = @('K2S_STACK containerd ok containerd v2.4.3', 'K2S_STACK runc absent', 'K2S_STACK nerdctl absent', 'K2S_STACK buildkit absent'); ExpectedError = "runc: '/usr/local/sbin/runc' is not installed" }
    ) {
        $stack = ConvertFrom-ContainerdStackProbeOutput -Output $Output

        $stack.State | Should -Be 'Invalid'
        $stack.Versions | Should -BeNullOrEmpty
        $stack.Errors | Should -Contain $ExpectedError
    }

    It 'rejects an empty output' {
        $stack = ConvertFrom-ContainerdStackProbeOutput -Output $null

        $stack.State | Should -Be 'Invalid'
        $stack.Errors.Count | Should -Be 4
    }
}
