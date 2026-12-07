# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

$infraModule = "$PSScriptRoot\..\..\..\..\infra\k2s.infra.module\k2s.infra.module.psm1"
Import-Module $infraModule

# Services lists every service of a runtime in start order: BuildKit builds into the image store of containerd
$linuxContainerRuntimes = @{
    containerd = @{ ServiceName = 'containerd'; CriSocket = 'unix:///run/containerd/containerd.sock'; Services = @('containerd', 'buildkit') }
    crio       = @{ ServiceName = 'crio'; CriSocket = 'unix:///run/crio/crio.sock'; Services = @('crio') }
}
$containerdRegistryConfigDirectory = '/etc/containerd/certs.d'
# namespace of the images and containers that the kubelet uses
$containerdKubernetesNamespace = 'k8s.io'
# install-containerd-artifacts.sh marks the configuration of the containerd that K2s installed
$containerdOwnershipProbe = "sudo grep -qs '^# Managed by K2s' /etc/containerd/config.toml"
$containerdConfigFile = '/etc/containerd/config.toml'
$buildKitConfigFile = '/etc/buildkit/buildkitd.toml'
# binaries of the containerd stack that install-containerd-artifacts.sh installs, by component name
$containerdStackBinaries = [ordered]@{
    containerd = '/usr/local/bin/containerd'
    runc       = '/usr/local/sbin/runc'
    nerdctl    = '/usr/local/bin/nerdctl'
    buildkit   = '/usr/local/bin/buildkitd'
}
$containerdStackProbeMarker = 'K2S_STACK'
# first words of the marker lines around the settings that K2s adds for a registry to these files
$containerdRegistryAuthMarker = 'K2s registry auth'
$buildKitRegistryMarker = 'K2s registry'
$nerdctlCommand = "nerdctl -n $containerdKubernetesNamespace"
# The registry credentials of a node are in one file, the auth file of Buildah. nerdctl reads and writes it through
# the link 'config.json' that install-containerd-artifacts.sh creates in the directory of that file.
$nerdctlCommandWithCredentials = "DOCKER_CONFIG=/root/.config/containers $nerdctlCommand"
# names that a registry command and a build step reach without the proxy
$linuxNodeNoProxy = 'k2s.registry.local,localhost,127.0.0.1'

<#
.SYNOPSIS
Returns the CRI socket of a Linux container runtime.
.PARAMETER Runtime
'containerd' or 'crio'. If omitted, the runtime of the installed cluster.
#>
function Get-LinuxContainerRuntimeCriSocket {
    param (
        [ValidateSet('containerd', 'crio')]
        [string] $Runtime = $(Get-ConfigLinuxContainerRuntime)
    )
    return $linuxContainerRuntimes[$Runtime].CriSocket
}

<#
.SYNOPSIS
Returns the systemd service name of a Linux container runtime.
.PARAMETER Runtime
'containerd' or 'crio'. If omitted, the runtime of the installed cluster.
#>
function Get-LinuxContainerRuntimeServiceName {
    param (
        [ValidateSet('containerd', 'crio')]
        [string] $Runtime = $(Get-ConfigLinuxContainerRuntime)
    )
    return $linuxContainerRuntimes[$Runtime].ServiceName
}

<#
.SYNOPSIS
Returns the Linux container runtimes that a node image can carry.
#>
function Get-SupportedLinuxContainerRuntimes {
    return @($linuxContainerRuntimes.Keys | Sort-Object)
}

<#
.SYNOPSIS
Returns all systemd services of a Linux container runtime in start order.
.PARAMETER Runtime
'containerd' or 'crio'. If omitted, the runtime of the installed cluster.
#>
function Get-LinuxContainerRuntimeServiceNames {
    param (
        [ValidateSet('containerd', 'crio')]
        [string] $Runtime = $(Get-ConfigLinuxContainerRuntime)
    )
    return @($linuxContainerRuntimes[$Runtime].Services)
}

<#
.SYNOPSIS
Returns the shell commands that stop a Linux container runtime on a node and keep it from starting at boot.
.DESCRIPTION
A runtime that is not installed on the node is skipped, and so is a containerd that K2s did not
install, for example the one of Docker. The last command fails if the runtime is still active.
#>
function Get-LinuxContainerRuntimeDisableCommands {
    param (
        [ValidateSet('containerd', 'crio')]
        [string] $Runtime = $(throw 'Argument missing: Runtime')
    )
    $services = @($linuxContainerRuntimes[$Runtime].Services)
    [array]::Reverse($services)
    $serviceName = $linuxContainerRuntimes[$Runtime].ServiceName
    $ownershipGuard = if ($Runtime -eq 'containerd') { "$containerdOwnershipProbe || exit 0; " } else { '' }

    $commands = @($services | ForEach-Object { "${ownershipGuard}sudo systemctl disable --now $_ 2>/dev/null || true" })
    $commands += "${ownershipGuard}if systemctl is-active --quiet $serviceName; then echo '$serviceName is still active'; exit 1; fi"
    return $commands
}

<#
.SYNOPSIS
Returns the shell command that waits until a Linux container runtime answers CRI requests.
.DESCRIPTION
A runtime accepts CRI requests only some time after its service started. The command prints the
runtime version and fails if the runtime does not answer within about 20 seconds.
.PARAMETER Runtime
'containerd' or 'crio'. If omitted, the runtime of the installed cluster.
#>
function Get-LinuxContainerRuntimeReadinessCommand {
    param (
        [ValidateSet('containerd', 'crio')]
        [string] $Runtime = $(Get-ConfigLinuxContainerRuntime)
    )
    $crictl = "sudo crictl --runtime-endpoint $($linuxContainerRuntimes[$Runtime].CriSocket)"
    return "for attempt in 1 2 3 4 5 6 7 8 9 10; do $crictl version >/dev/null 2>&1 && break; sleep 2; done; $crictl version"
}

<#
.SYNOPSIS
Returns the shell commands that make a Linux container runtime the only active one on a node.
.DESCRIPTION
A node image carries both runtimes. kubeadm and crictl need exactly one CRI endpoint, so the other
runtime is stopped and disabled, crictl is pointed to the selected runtime, and the selected runtime
is enabled and started.
.PARAMETER Runtime
'containerd' or 'crio'. If omitted, the runtime of the installed cluster.
#>
function Get-LinuxContainerRuntimeSelectionCommands {
    param (
        [ValidateSet('containerd', 'crio')]
        [string] $Runtime = $(Get-ConfigLinuxContainerRuntime)
    )
    $serviceName = $linuxContainerRuntimes[$Runtime].ServiceName
    $criSocket = $linuxContainerRuntimes[$Runtime].CriSocket

    $commands = @()
    foreach ($otherRuntime in (Get-SupportedLinuxContainerRuntimes | Where-Object { $_ -ne $Runtime })) {
        $commands += Get-LinuxContainerRuntimeDisableCommands -Runtime $otherRuntime
    }

    $crictlConfig = "runtime-endpoint: $criSocket`nimage-endpoint: $criSocket`ntimeout: 30`n"
    $encodedCrictlConfig = [Convert]::ToBase64String([System.Text.Encoding]::UTF8.GetBytes($crictlConfig))
    $commands += "echo '$encodedCrictlConfig' | base64 -d | sudo tee /etc/crictl.yaml > /dev/null"
    $commands += 'sudo systemctl daemon-reload'
    $commands += "if ! sudo systemctl enable --now $serviceName; then sudo systemctl status $serviceName --no-pager -l; sudo journalctl -u $serviceName -b --no-pager -n 100; exit 1; fi"
    $commands += Get-LinuxContainerRuntimeReadinessCommand -Runtime $Runtime
    return $commands
}

<#
.SYNOPSIS
Returns the shell command that starts the container runtime and the kubelet of a Linux node.
.PARAMETER Runtime
'containerd' or 'crio'. If omitted, the runtime of the installed cluster.
#>
function Get-LinuxNodeServicesStartCommand {
    param (
        [ValidateSet('containerd', 'crio')]
        [string] $Runtime = $(Get-ConfigLinuxContainerRuntime)
    )
    if ($Runtime -eq 'containerd') {
        return 'sudo systemctl start containerd && sudo systemctl start kubelet'
    }
    return 'sudo systemctl start crio 2>/dev/null || true; sudo systemctl start containerd 2>/dev/null || true; sudo systemctl start kubelet'
}

<#
.SYNOPSIS
Returns the shell command that stops the kubelet and the container runtime of a Linux node.
.DESCRIPTION
containerd leaves its containers running when its service stops, so the pods are stopped first. Their containers
are stopped before them, all at once and with time to end by themselves: stopping a pod ends what is left of it at once.
.PARAMETER ContainerStopTimeoutSeconds
containerd only: time that the containers get to end by themselves.
.PARAMETER Runtime
'containerd' or 'crio'. If omitted, the runtime of the installed cluster.
#>
function Get-LinuxNodeServicesStopCommand {
    param (
        [ValidateRange(1, 3600)]
        [int] $ContainerStopTimeoutSeconds = 30,
        [ValidateSet('containerd', 'crio')]
        [string] $Runtime = $(Get-ConfigLinuxContainerRuntime)
    )
    if ($Runtime -eq 'containerd') {
        $crictl = "sudo crictl --runtime-endpoint $($linuxContainerRuntimes[$Runtime].CriSocket)"
        $stopContainers = "for container in `$($crictl ps -q 2>/dev/null); do $crictl stop --timeout $ContainerStopTimeoutSeconds `$container >/dev/null 2>&1 & done; wait"
        $stopPods = "for pod in `$($crictl pods -q 2>/dev/null); do $crictl stopp `$pod >/dev/null 2>&1 || true; done"
        return "sudo systemctl stop kubelet; $stopContainers; $stopPods; sudo systemctl stop buildkit 2>/dev/null || true; sudo systemctl stop containerd || true"
    }
    return 'sudo systemctl stop kubelet; sudo systemctl stop crio || true; sudo systemctl stop containerd || true'
}

<#
.SYNOPSIS
Returns the shell command that lists the images of the node's image store.
.DESCRIPTION
CRI-O: 'buildah images' with the columns REPOSITORY, TAG, IMAGE ID, CREATED, SIZE (size in two words).
containerd: 'crictl images' with the columns IMAGE, TAG, IMAGE ID, SIZE (size in one word).
.PARAMETER Runtime
'containerd' or 'crio'. If omitted, the runtime of the installed cluster.
#>
function Get-LinuxContainerRuntimeImageListCommand {
    param (
        [ValidateSet('containerd', 'crio')]
        [string] $Runtime = $(Get-ConfigLinuxContainerRuntime)
    )
    if ($Runtime -eq 'containerd') {
        return 'sudo crictl images 2>/dev/null'
    }
    return 'sudo buildah images'
}

<#
.SYNOPSIS
Returns the shell command that writes the image store of a node to the disk after an image was added to it.
.DESCRIPTION
containerd does not write the files of an image that it unpacks to the disk by itself: after a power loss the
image would be listed, but no container could start from it. The result is empty for CRI-O, which does not
list such an image after a power loss, so that it can be added again.
.PARAMETER Runtime
'containerd' or 'crio'. If omitted, the runtime of the installed cluster.
#>
function Get-LinuxContainerRuntimeImageStoreSyncCommand {
    param (
        [ValidateSet('containerd', 'crio')]
        [string] $Runtime = $(Get-ConfigLinuxContainerRuntime)
    )
    if ($Runtime -eq 'containerd') {
        return 'sudo sync'
    }
    return ''
}

<#
.SYNOPSIS
Returns the environment assignments that send a registry command of a containerd node through the proxy of the Windows host.
.DESCRIPTION
nerdctl login and nerdctl build (for registry access tokens) contact a registry from the nerdctl process itself and
read no proxy setting of the node, so they need the proxy on their command line. For nerdctl pull and push, the
containerd service contacts the registry using its own proxy drop-in. Buildah reads the proxy from the configuration
of the node: the result is empty for CRI-O. It is also empty for the registry of the cluster, which is reached
without the proxy.
.PARAMETER Reference
Image or registry that the command addresses.
.PARAMETER Runtime
'containerd' or 'crio'. If omitted, the runtime of the installed cluster.
#>
function Get-LinuxContainerRuntimeProxyEnvironmentPrefix {
    param (
        [string] $Reference = '',
        [ValidateSet('containerd', 'crio')]
        [string] $Runtime = $(Get-ConfigLinuxContainerRuntime)
    )
    if ($Runtime -ne 'containerd' -or $Reference -match '^k2s\.registry\.local(:\d+)?(/|$)') {
        return ''
    }
    $proxy = "http://$(Get-ConfiguredKubeSwitchIP):8181"
    return "HTTP_PROXY=$proxy HTTPS_PROXY=$proxy NO_PROXY=$linuxNodeNoProxy "
}

<#
.SYNOPSIS
Returns the shell command that pulls an image into the node's image store.
.PARAMETER EnvironmentPrefix
Environment assignments for the pulling tool, ending with a blank, e.g. 'HTTPS_PROXY=http://172.19.1.1:8181 '.
.PARAMETER Insecure
Accept a registry without a trusted certificate or with plain HTTP.
.PARAMETER OnlyIfMissing
Leave an image that is in the image store as it is, without contacting its registry. Buildah does so by itself;
nerdctl asks the registry on every pull.
.PARAMETER Runtime
'containerd' or 'crio'. If omitted, the runtime of the installed cluster.
#>
function Get-LinuxContainerRuntimeImagePullCommand {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $Image = $(throw 'Argument missing: Image'),
        [string] $EnvironmentPrefix = '',
        [switch] $Insecure,
        [switch] $OnlyIfMissing,
        [ValidateSet('containerd', 'crio')]
        [string] $Runtime = $(Get-ConfigLinuxContainerRuntime)
    )
    if ($Runtime -eq 'containerd') {
        $insecureFlag = if ($Insecure) { '--insecure-registry ' } else { '' }
        $presenceCheck = if ($OnlyIfMissing) { "sudo $nerdctlCommand image inspect $Image >/dev/null 2>&1 || " } else { '' }
        # nerdctl leaves the files that it unpacked to the page cache: a power loss would damage the pulled image
        return "${presenceCheck}sudo ${EnvironmentPrefix}$nerdctlCommandWithCredentials ${insecureFlag}pull -q $Image 2>&1 && $(Get-LinuxContainerRuntimeImageStoreSyncCommand -Runtime $Runtime)"
    }
    $insecureFlag = if ($Insecure) { '--tls-verify=false ' } else { '' }
    return "sudo ${EnvironmentPrefix}buildah pull ${insecureFlag}$Image 2>&1"
}

<#
.SYNOPSIS
Returns the shell command that pushes an image of the node's image store to its registry.
.PARAMETER Destination
Other place to push the image to, as 'docker://<registry>/<name>:<tag>'. If omitted, the image name is the destination.
.PARAMETER EnvironmentPrefix
Environment assignments for the pushing tool, ending with a blank, e.g. 'HTTPS_PROXY=http://172.19.1.1:8181 '.
.PARAMETER Insecure
Accept a registry without a trusted certificate or with plain HTTP.
.PARAMETER Runtime
'containerd' or 'crio'. If omitted, the runtime of the installed cluster.
#>
function Get-LinuxContainerRuntimeImagePushCommand {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $Image = $(throw 'Argument missing: Image'),
        [string] $Destination = '',
        [string] $EnvironmentPrefix = '',
        [switch] $Insecure,
        [ValidateSet('containerd', 'crio')]
        [string] $Runtime = $(Get-ConfigLinuxContainerRuntime)
    )
    if ($Runtime -eq 'containerd') {
        $insecureFlag = if ($Insecure) { ' --insecure-registry' } else { '' }
        if ([string]::IsNullOrWhiteSpace($Destination)) {
            return "sudo ${EnvironmentPrefix}$nerdctlCommandWithCredentials$insecureFlag push -q $Image 2>&1"
        }
        # nerdctl pushes an image under its own name only, so the image gets the destination as a name for the push
        $target = $Destination -replace '^docker://', ''
        return "sudo $nerdctlCommand tag $Image $target 2>&1 && sudo ${EnvironmentPrefix}$nerdctlCommandWithCredentials$insecureFlag push -q $target 2>&1; result=`$?; sudo $nerdctlCommand rmi $target >/dev/null 2>&1; exit `$result"
    }
    $insecureFlag = if ($Insecure) { '--tls-verify=false ' } else { '' }
    $destinationArgument = if ([string]::IsNullOrWhiteSpace($Destination)) { '' } else { " $Destination" }
    return "sudo ${EnvironmentPrefix}buildah push ${insecureFlag}$Image$destinationArgument 2>&1"
}

<#
.SYNOPSIS
Returns the shell command that gives an image of the node's image store another name.
.PARAMETER Runtime
'containerd' or 'crio'. If omitted, the runtime of the installed cluster.
#>
function Get-LinuxContainerRuntimeImageTagCommand {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $SourceImage = $(throw 'Argument missing: SourceImage'),
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $TargetImage = $(throw 'Argument missing: TargetImage'),
        [ValidateSet('containerd', 'crio')]
        [string] $Runtime = $(Get-ConfigLinuxContainerRuntime)
    )
    if ($Runtime -eq 'containerd') {
        return "sudo $nerdctlCommand tag $SourceImage $TargetImage 2>&1"
    }
    return "sudo buildah tag $SourceImage $TargetImage 2>&1"
}

<#
.SYNOPSIS
Returns the shell command that removes an image, or one of its names, from the image store of a containerd node.
.DESCRIPTION
crictl removes an image with all its names. nerdctl removes one name and leaves the image its other names, but
after the last name it leaves the image on the node without a name. So a name is removed with nerdctl only while
the image has another name; the last name goes with the image, as Buildah does it on a CRI-O node.
.PARAMETER ImageId
ID of the image, as the image list of the node shows it.
.PARAMETER Image
Name to remove. If omitted, the image is removed with all its names.
.PARAMETER Force
Remove the name although a container uses the image.
#>
function Get-ContainerdImageRemovalCommand {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $ImageId = $(throw 'Argument missing: ImageId'),
        [string] $Image = '',
        [switch] $Force
    )
    $removeImage = "sudo crictl rmi '$ImageId' 2>&1"
    if ([string]::IsNullOrWhiteSpace($Image)) {
        return $removeImage
    }
    $forceFlag = if ($Force) { ' -f' } else { '' }
    # the image list has one line for each name of the image
    return "if [ `$(sudo crictl images 2>/dev/null | grep -c '$ImageId') -gt 1 ]; then sudo $nerdctlCommand rmi$forceFlag '$Image' 2>&1; else $removeImage; fi"
}

<#
.SYNOPSIS
Returns the shell command that builds an image from a Dockerfile into the node's image store.
.DESCRIPTION
CRI-O: 'buildah bud'. containerd: 'nerdctl build'; it needs the BuildKit service, which runs only for builds,
so the command starts it first. Stopping the node services stops it again.
The command has no output redirection and uses the current directory of the shell for relative paths.
.PARAMETER Image
Name and tag of the image to build, e.g. 'k2s.registry.local/app:1'.
.PARAMETER Dockerfile
Path of the Dockerfile.
.PARAMETER Context
Path of the build context.
.PARAMETER BuildArguments
The '--build-arg' options in one string.
.PARAMETER SecretArguments
The '--secret' options in one string.
.PARAMETER Proxy
containerd only: proxy for nerdctl and for the steps of the build, e.g. 'http://172.19.1.1:8181'. Buildah takes it from the configuration of the node.
.PARAMETER Runtime
'containerd' or 'crio'. If omitted, the runtime of the installed cluster.
#>
function Get-LinuxContainerRuntimeImageBuildCommand {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $Image = $(throw 'Argument missing: Image'),
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $Dockerfile = $(throw 'Argument missing: Dockerfile'),
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $Context = $(throw 'Argument missing: Context'),
        [string] $BuildArguments = '',
        [string] $SecretArguments = '',
        [string] $Proxy = '',
        [ValidateSet('containerd', 'crio')]
        [string] $Runtime = $(Get-ConfigLinuxContainerRuntime)
    )
    $buildArgumentsPart = if ([string]::IsNullOrWhiteSpace($BuildArguments)) { '' } else { "$BuildArguments " }
    if ($Runtime -eq 'containerd') {
        # BuildKit gives its own proxy to no build step. The steps get it as build arguments, which a Dockerfile
        # does not have to declare; the arguments of the caller follow and win.
        $proxyArgumentsPart = ''
        $proxyEnvironmentPart = ''
        if (![string]::IsNullOrWhiteSpace($Proxy)) {
            $proxyArguments = @('HTTP_PROXY', 'HTTPS_PROXY', 'http_proxy', 'https_proxy') | ForEach-Object { "--build-arg $_=$Proxy" }
            $proxyArguments += @('NO_PROXY', 'no_proxy') | ForEach-Object { "--build-arg $_=$linuxNodeNoProxy" }
            $proxyArgumentsPart = ($proxyArguments -join ' ') + ' '
            # nerdctl fetches the access token of a base image's registry itself, not BuildKit
            $proxyEnvironmentPart = "HTTP_PROXY=$Proxy HTTPS_PROXY=$Proxy NO_PROXY=$linuxNodeNoProxy "
        }
        return "sudo systemctl start buildkit && sudo ${proxyEnvironmentPart}$nerdctlCommandWithCredentials build ${proxyArgumentsPart}${buildArgumentsPart}-f $Dockerfile --no-cache $SecretArguments -t $Image $Context"
    }
    return "sudo buildah bud ${buildArgumentsPart}-f $Dockerfile --force-rm --no-cache $SecretArguments -t $Image $Context"
}

<#
.SYNOPSIS
Returns the shell command that writes an image of the node's image store into an archive on the node.
.DESCRIPTION
An archive written by containerd carries the OCI layout and the Docker manifest, so it serves both
archive formats; CRI-O writes the requested one. On containerd the command first fetches the content
that the image lacks, see Get-ContainerdImageContentCompletionCommand.
.PARAMETER Image
Full image reference, e.g. 'registry.k8s.io/pause:3.10'.
.PARAMETER ArchivePath
Path of the archive on the node.
.PARAMETER ImageId
CRI-O only: selects the image by its ID instead of its reference; the archive still carries the reference.
.PARAMETER DockerArchive
CRI-O only: writes a Docker archive instead of an OCI archive.
.PARAMETER Runtime
'containerd' or 'crio'. If omitted, the runtime of the installed cluster.
#>
function Get-LinuxContainerRuntimeImageExportCommand {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $Image = $(throw 'Argument missing: Image'),
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $ArchivePath = $(throw 'Argument missing: ArchivePath'),
        [string] $ImageId = '',
        [switch] $DockerArchive,
        [ValidateSet('containerd', 'crio')]
        [string] $Runtime = $(Get-ConfigLinuxContainerRuntime)
    )
    if ($Runtime -eq 'containerd') {
        # the export needs all content of the image; what the image lacks is fetched from its registry first
        $proxyPrefix = Get-LinuxContainerRuntimeProxyEnvironmentPrefix -Reference $Image -Runtime $Runtime
        $completeContent = Get-ContainerdImageContentCompletionCommand -Image $Image -EnvironmentPrefix $proxyPrefix
        $incompleteHint = "echo '[ImageContent] The content of $Image is not complete on this node and could not be fetched from its registry'"
        # only the platform of the node is in the image store; without it the export looks for all platforms of the image
        return "$completeContent || $incompleteHint; sudo ctr -n $containerdKubernetesNamespace images export --platform linux/`$(dpkg --print-architecture) $ArchivePath $Image 2>&1"
    }
    $source = if ([string]::IsNullOrWhiteSpace($ImageId)) { $Image } else { $ImageId }
    $archiveFormat = if ($DockerArchive) { 'docker-archive' } else { 'oci-archive' }
    return "sudo buildah push $source ${archiveFormat}:${ArchivePath}:$Image 2>&1"
}

<#
.SYNOPSIS
Returns the shell command that fetches the content that images of a containerd node lack.
.DESCRIPTION
containerd does not download a layer whose files it already has from another image, so an image can run
without all of its content. An export needs all of it. The content is fetched by the digest of the image,
so that a tag that moved in the registry does not change the image of the node. The command succeeds if
the content is complete afterwards.
.PARAMETER Image
Full image reference, e.g. 'registry.k8s.io/pause:3.10'. If omitted, every image of the node that has a name.
.PARAMETER EnvironmentPrefix
Environment assignments for the fetching tool, ending with a blank, e.g. 'HTTPS_PROXY=http://172.19.1.1:8181 '.
#>
function Get-ContainerdImageContentCompletionCommand {
    param (
        [string] $Image = '',
        [string] $EnvironmentPrefix = ''
    )
    $images = "sudo ctr -n $containerdKubernetesNamespace images"
    $isComplete = "$images check name==`$image 2>/dev/null | grep '[[:space:]]complete[[:space:]]' >/dev/null"
    $fetch = "digest=`$($images ls name==`$image 2>/dev/null | awk 'NR==2 { print `$3 }'); [ x`$digest != x ] && sudo ${EnvironmentPrefix}$nerdctlCommandWithCredentials pull --unpack=false -q `${image%:*}@`$digest >/dev/null 2>&1"
    $completeContent = "{ $isComplete || { $fetch; $isComplete; }; }"
    if ([string]::IsNullOrWhiteSpace($Image)) {
        # the names by digest and by ID that containerd keeps for an image address the same content
        return "for image in `$($images ls -q 2>/dev/null | grep -v sha256:); do $completeContent || { echo '[ImageContent] The content of' `$image 'is not complete'; exit 1; }; done"
    }
    return "image=$Image; $completeContent"
}

<#
.SYNOPSIS
Returns the shell command that loads an image archive on the node into the node's image store.
.PARAMETER ArchivePath
Path of the archive on the node.
.PARAMETER Runtime
'containerd' or 'crio'. If omitted, the runtime of the installed cluster.
#>
function Get-LinuxContainerRuntimeImageImportCommand {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $ArchivePath = $(throw 'Argument missing: ArchivePath'),
        [ValidateSet('containerd', 'crio')]
        [string] $Runtime = $(Get-ConfigLinuxContainerRuntime)
    )
    if ($Runtime -eq 'containerd') {
        # containerd registers a layer before the files of the layer are on the disk. A power loss in that moment
        # leaves a layer without files, which containerd keeps for a day and which every later import of the image
        # uses. '--sync-fs' writes the files first; it has an effect only together with '--local'.
        return "sudo ctr -n $containerdKubernetesNamespace images import --local --sync-fs $ArchivePath 2>&1 && $(Get-LinuxContainerRuntimeImageStoreSyncCommand -Runtime $Runtime)"
    }
    return "sudo buildah pull oci-archive:$ArchivePath 2>&1"
}

<#
.SYNOPSIS
Returns the shell command that succeeds only if the containerd of a Linux node was installed by K2s.
.DESCRIPTION
A machine can come with its own containerd, for example as part of Docker. K2s leaves that one alone.
#>
function Get-ContainerdOwnershipProbeCommand {
    return $containerdOwnershipProbe
}

<#
.SYNOPSIS
Returns the shell command that tells whether a Linux node has a containerd that K2s did not install.
.DESCRIPTION
The command prints 'foreign <path>' for such a containerd, with the path that shows it, 'managed' for the
containerd of K2s and 'none' for a node without containerd. K2s installs its containerd only on a node that
has none: another one, for example as part of Docker, would lose its configuration.
#>
function Get-ContainerdForeignProbeCommand {
    $paths = "$containerdConfigFile /usr/bin/containerd /usr/local/bin/containerd /etc/systemd/system/containerd.service /usr/lib/systemd/system/containerd.service /lib/systemd/system/containerd.service"
    return "if $containerdOwnershipProbe; then echo managed; exit 0; fi; for path in $paths; do if sudo test -e `$path; then echo foreign `$path; exit 0; fi; done; echo none"
}

<#
.SYNOPSIS
Returns the shell command that prints the versions of the containerd stack of a Linux node.
.DESCRIPTION
Calls each binary of the stack by its absolute path with '--version' and prints one line per component:
'K2S_STACK <component> ok <first output line>', 'K2S_STACK <component> absent' if the binary is not there,
or 'K2S_STACK <component> failed <exit code>'. ConvertFrom-ContainerdStackProbeOutput reads these lines.
#>
function Get-ContainerdStackProbeCommand {
    $entries = ($containerdStackBinaries.Keys | ForEach-Object { "$_=$($containerdStackBinaries[$_])" }) -join ' '
    $marker = $containerdStackProbeMarker
    # exit code 127: the shell did not find the binary
    return "for entry in $entries; do name=`${entry%%=*}; out=`$(`${entry#*=} --version 2>/dev/null); rc=`$?; if [ `$rc -eq 0 ]; then echo $marker `$name ok `${out%%`$'\n'*}; elif [ `$rc -eq 127 ]; then echo $marker `$name absent; else echo $marker `$name failed `$rc; fi; done"
}

<#
.SYNOPSIS
Reads the output of the command from Get-ContainerdStackProbeCommand.
.DESCRIPTION
Returns an object with
- State: 'Present' if every component reported a version, 'Absent' if no component is installed, 'Invalid' otherwise
- Versions: ordered table of component name to version (e.g. containerd = '2.4.3'), only for 'Present'
- Errors: why the state is 'Invalid'
Lines without the probe marker, e.g. diagnostics of the remote shell, are ignored.
.PARAMETER Output
Output of the probe command, as lines or as one text.
#>
function ConvertFrom-ContainerdStackProbeOutput {
    param (
        [AllowNull()]
        [AllowEmptyCollection()]
        [string[]] $Output = @()
    )
    $lines = @($Output | Where-Object { $null -ne $_ } | ForEach-Object { $_ -split "`r?`n" } | ForEach-Object { $_.Trim() })
    $versions = [ordered]@{}
    $errors = [System.Collections.Generic.List[string]]::new()
    $absentCount = 0
    foreach ($component in $containerdStackBinaries.Keys) {
        $pattern = "^$containerdStackProbeMarker $component (ok|absent|failed)(\s+(.*))?$"
        $line = $lines | Where-Object { $_ -match $pattern } | Select-Object -First 1
        if (-not $line) {
            $errors.Add("${component}: no probe result")
            continue
        }
        $null = $line -match $pattern
        $result = $Matches[1]
        $detail = "$($Matches[3])"
        switch ($result) {
            'absent' {
                $absentCount++
                $errors.Add("${component}: '$($containerdStackBinaries[$component])' is not installed")
            }
            'failed' {
                $errors.Add("${component}: '$($containerdStackBinaries[$component]) --version' failed with exit code $detail")
            }
            'ok' {
                if ($detail -match '(?<![\w.])v?(\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?)(?![\w.])') {
                    $versions[$component] = $Matches[1]
                }
                else {
                    $errors.Add("${component}: no version in '$detail'")
                }
            }
        }
    }

    $state = 'Invalid'
    if ($versions.Count -eq $containerdStackBinaries.Count) {
        $state = 'Present'
    }
    elseif ($absentCount -eq $containerdStackBinaries.Count) {
        $state = 'Absent'
    }
    return [pscustomobject]@{
        State    = $state
        Versions = if ($state -eq 'Present') { $versions } else { $null }
        Errors   = if ($state -eq 'Invalid') { [string[]]$errors } else { [string[]]@() }
    }
}

<#
.SYNOPSIS
Returns the shell commands that remove the containerd runtime from a Linux node.
.DESCRIPTION
Removes what install-containerd-artifacts.sh installed, including the image store. To be used only
when Get-ContainerdOwnershipProbeCommand succeeded on the node.
#>
function Get-ContainerdRemovalCommands {
    return @(
        'sudo systemctl disable --now buildkit 2>/dev/null || true',
        'sudo systemctl disable --now containerd 2>/dev/null || true',
        'sudo rm -f /etc/systemd/system/containerd.service /etc/systemd/system/buildkit.service',
        'sudo rm -rf /etc/systemd/system/containerd.service.d /etc/systemd/system/buildkit.service.d',
        'sudo rm -f /usr/local/bin/containerd /usr/local/bin/containerd-shim-runc-v2 /usr/local/bin/ctr /usr/local/bin/nerdctl /usr/local/bin/buildkitd /usr/local/bin/buildctl /usr/local/sbin/runc',
        'sudo rm -rf /etc/containerd /etc/buildkit /var/lib/containerd /var/lib/buildkit',
        'sudo rm -f /root/.config/containers/config.json'
    )
}

<#
.SYNOPSIS
Returns the containerd hosts.toml content that pulls the images of a registry through a mirror.
.DESCRIPTION
Same layout as the hosts.toml of the Windows node (Set-Registry): the mirror is tried first and the
registry server is the fallback.
.PARAMETER Mirror
Host of the mirror.
.PARAMETER Server
Host of the registry server that is mirrored.
#>
function Get-ContainerdMirrorHostsToml {
    param (
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $Mirror = $(throw 'Argument missing: Mirror'),
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $Server = $(throw 'Argument missing: Server')
    )
    return @(
        "server = `"https://$Server`"",
        '',
        "[host.`"https://$Mirror`"]",
        '  capabilities = ["pull", "resolve"]',
        '  skip_verify = true',
        '',
        "[host.`"https://$Server`"]",
        '  capabilities = ["pull", "resolve"]'
    ) -join "`n"
}

<#
.SYNOPSIS
Returns the shell commands that write the containerd hosts.toml of a registry on a Linux node.
.DESCRIPTION
containerd reads the file on each pull, so no restart is needed.
.PARAMETER Registry
Registry host as used in image names, e.g. 'docker.io' or 'k2s.registry.local:30500'.
.PARAMETER HostsToml
Content of the hosts.toml file.
#>
function Get-ContainerdRegistryConfigCommands {
    param (
        [string] $Registry = $(throw 'Argument missing: Registry'),
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $HostsToml = $(throw 'Argument missing: HostsToml')
    )
    Get-RegistryNamePattern -Registry $Registry | Out-Null

    $directory = "$containerdRegistryConfigDirectory/$Registry"
    # base64 keeps the quotes of the TOML content through Windows native argument parsing
    $encodedContent = [Convert]::ToBase64String([System.Text.Encoding]::UTF8.GetBytes($HostsToml.TrimEnd() + "`n"))

    return @(
        "sudo mkdir -p $directory",
        "echo '$encodedContent' | base64 -d | sudo tee $directory/hosts.toml > /dev/null"
    )
}

<#
.SYNOPSIS
Returns the containerd hosts.toml content of a registry that is accessed directly.
.DESCRIPTION
Same content as the hosts.toml of the Windows node.
.PARAMETER Registry
Registry host as used in image names, e.g. 'registry.example:5000'.
.PARAMETER PlainHttp
The registry is accessed with HTTP instead of HTTPS.
.PARAMETER SkipVerify
The certificate of the registry is not verified.
#>
function Get-ContainerdRegistryHostsToml {
    param (
        [string] $Registry = $(throw 'Argument missing: Registry'),
        [switch] $PlainHttp,
        [switch] $SkipVerify
    )
    Get-RegistryNamePattern -Registry $Registry | Out-Null

    $protocol = if ($PlainHttp) { 'http' } else { 'https' }
    return @(
        "[host.`"${protocol}://$Registry`"]",
        '  capabilities = ["pull", "resolve", "push"]',
        "  skip_verify = $("$([bool]$SkipVerify)".ToLower())",
        "  plain_http = $("$([bool]$PlainHttp)".ToLower())"
    ) -join "`n"
}

<#
.SYNOPSIS
Returns the shell command that lists the registries configured for containerd on a Linux node.
#>
function Get-ContainerdRegistryListCommand {
    return "sudo ls -1 $containerdRegistryConfigDirectory 2>/dev/null"
}

<#
.SYNOPSIS
Returns the shell commands that make a registry known to BuildKit on a Linux node.
.DESCRIPTION
BuildKit pulls the base images of a build itself and does not read the hosts.toml files of containerd.
The entry replaces an earlier one of the same registry. A running BuildKit is restarted to read it.
.PARAMETER Registry
Registry host as used in image names.
.PARAMETER PlainHttp
The registry is accessed with HTTP instead of HTTPS.
.PARAMETER SkipVerify
The certificate of the registry, or with -Mirror of the mirror, is not verified.
.PARAMETER Mirror
Mirror that serves the images of the registry, as host or host/path.
#>
function Get-BuildKitRegistryConfigCommands {
    param (
        [string] $Registry = $(throw 'Argument missing: Registry'),
        [switch] $PlainHttp,
        [switch] $SkipVerify,
        [string] $Mirror = ''
    )
    if ([string]::IsNullOrWhiteSpace($Mirror)) {
        $settings = @("  http = $("$([bool]$PlainHttp)".ToLower())", "  insecure = $("$([bool]$SkipVerify)".ToLower())")
        return @(Get-MarkedBlockCommands -File $buildKitConfigFile -Marker $buildKitRegistryMarker -Registry $Registry -Lines (@("[registry.`"$Registry`"]") + $settings)) +
        'sudo systemctl try-restart buildkit'
    }

    if ($Mirror -notmatch '^[A-Za-z0-9][A-Za-z0-9._:/-]*$') {
        throw "Invalid registry mirror '$Mirror'"
    }
    $commands = @(Get-MarkedBlockCommands -File $buildKitConfigFile -Marker $buildKitRegistryMarker -Registry $Registry -Lines @("[registry.`"$Registry`"]", "  mirrors = [`"$Mirror`"]"))
    if ($SkipVerify) {
        # the entry of the mirror stays when the registry is removed: another registry can use the same mirror
        $mirrorHost = ($Mirror -split '/')[0]
        $commands += Get-MarkedBlockCommands -File $buildKitConfigFile -Marker $buildKitRegistryMarker -Registry $mirrorHost -Lines @("[registry.`"$mirrorHost`"]", '  insecure = true')
    }
    return $commands + 'sudo systemctl try-restart buildkit'
}

<#
.SYNOPSIS
Returns the shell command that logs in to a registry on a Linux node with containerd.
.DESCRIPTION
The login stores the credentials for image pulls, pushes and builds with nerdctl. The password is passed
through standard input, so that it is not an argument of a process on the node.
.PARAMETER EnvironmentPrefix
Environment assignments for nerdctl, ending with a blank, e.g. 'HTTPS_PROXY=http://172.19.1.1:8181 '.
.PARAMETER Insecure
Accept a registry without a trusted certificate or with plain HTTP.
#>
function Get-ContainerdRegistryLoginCommand {
    param (
        [string] $Registry = $(throw 'Argument missing: Registry'),
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $UserName = $(throw 'Argument missing: UserName'),
        [string] $Password = '',
        [string] $EnvironmentPrefix = '',
        [switch] $Insecure
    )
    Get-RegistryNamePattern -Registry $Registry | Out-Null

    $insecureFlag = if ($Insecure) { ' --insecure-registry' } else { '' }
    # base64 keeps every character of the password through Windows native argument parsing and the shell
    $encodedPassword = [Convert]::ToBase64String([System.Text.Encoding]::UTF8.GetBytes($Password))
    $quotedUserName = "'" + ($UserName -replace "'", "'\''") + "'"
    return "echo '$encodedPassword' | base64 -d | sudo ${EnvironmentPrefix}$nerdctlCommandWithCredentials$insecureFlag login -u $quotedUserName --password-stdin $Registry 2>&1"
}

<#
.SYNOPSIS
Returns the shell command that removes the credentials of a registry on a Linux node with containerd.
#>
function Get-ContainerdRegistryLogoutCommand {
    param (
        [string] $Registry = $(throw 'Argument missing: Registry')
    )
    Get-RegistryNamePattern -Registry $Registry | Out-Null
    return "sudo $nerdctlCommandWithCredentials logout $Registry 2>&1"
}

<#
.SYNOPSIS
Returns the shell commands that give the credentials of a registry to containerd on a Linux node.
.DESCRIPTION
With these credentials the kubelet pulls the images of pods, as on the Windows node. They replace earlier
credentials that K2s added for the registry; a registry that has credentials from the installation keeps them.
containerd is restarted only if its configuration got the credentials.
#>
function Get-ContainerdRegistryAuthCommands {
    param (
        [string] $Registry = $(throw 'Argument missing: Registry'),
        [ValidateScript({ !([string]::IsNullOrWhiteSpace($_)) })]
        [string] $UserName = $(throw 'Argument missing: UserName'),
        [string] $Password = ''
    )
    $namePattern = Get-RegistryNamePattern -Registry $Registry
    $auth = [Convert]::ToBase64String([System.Text.Encoding]::UTF8.GetBytes("${UserName}:$Password"))
    $lines = @("[plugins.`"io.containerd.grpc.v1.cri`".registry.configs.`"$Registry`".auth]", "  auth = `"$auth`"")
    $removeCommand, $appendCommand = Get-MarkedBlockCommands -File $containerdConfigFile -Marker $containerdRegistryAuthMarker -Registry $Registry -Lines $lines

    return @(
        $removeCommand,
        # a second table of the same registry would make the configuration invalid; the dots match the quotes around the name
        "sudo grep -q 'registry[.]configs[.].$namePattern.[.]auth' $containerdConfigFile || { $appendCommand && sudo systemctl restart containerd; }"
    )
}

<#
.SYNOPSIS
Returns the shell commands that remove the configuration of a registry from a Linux node with containerd.
.DESCRIPTION
Removes what Get-ContainerdRegistryConfigCommands, Get-BuildKitRegistryConfigCommands and
Get-ContainerdRegistryAuthCommands added. containerd is restarted only if credentials were removed.
.PARAMETER Registry
Registry host as used in image names. A '*' at the end selects all registries that start with the name.
#>
function Get-ContainerdRegistryRemovalCommands {
    param (
        [string] $Registry = $(throw 'Argument missing: Registry')
    )
    $namePattern = Get-RegistryNamePattern -Registry $Registry -AllowWildcard
    $removeAuthCommand = Get-MarkedBlockRemovalCommand -File $containerdConfigFile -Marker $containerdRegistryAuthMarker -NamePattern $namePattern

    return @(
        "sudo rm -rf $containerdRegistryConfigDirectory/$Registry",
        (Get-MarkedBlockRemovalCommand -File $buildKitConfigFile -Marker $buildKitRegistryMarker -NamePattern $namePattern),
        'sudo systemctl try-restart buildkit',
        "if sudo grep -q '^# $containerdRegistryAuthMarker $namePattern begin`$' $containerdConfigFile; then $removeAuthCommand && sudo systemctl restart containerd; fi"
    )
}

# A registry name becomes part of shell commands, paths and patterns, so only host names with an optional port pass.
# Returns the name as a pattern for grep and sed, in which a '*' at the end of the name matches the rest of a name.
function Get-RegistryNamePattern {
    param (
        [string] $Registry,
        [switch] $AllowWildcard
    )
    $wildcard = if ($AllowWildcard) { '\*?' } else { '' }
    if ($Registry -notmatch "^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?(:[0-9]{1,5})?$wildcard`$") {
        throw "Invalid registry name '$Registry'"
    }
    return ($Registry -replace '\.', '[.]') -replace '\*$', '.*'
}

# K2s adds the settings of a registry to a configuration file as a block between two marker lines, to find them again.
function Get-MarkedBlockRemovalCommand {
    param (
        [string] $File,
        [string] $Marker,
        [string] $NamePattern
    )
    return "sudo sed -i '/^# $Marker $NamePattern begin`$/,/^# $Marker $NamePattern end`$/d' $File"
}

# Returns two commands: the first removes the block of the registry from the file, the second appends the new block.
function Get-MarkedBlockCommands {
    param (
        [string] $File,
        [string] $Marker,
        [string] $Registry,
        [string[]] $Lines
    )
    $namePattern = Get-RegistryNamePattern -Registry $Registry
    $block = (@('', "# $Marker $Registry begin") + $Lines + "# $Marker $Registry end") -join "`n"
    # base64 keeps the quotes of the TOML content through Windows native argument parsing
    $encodedBlock = [Convert]::ToBase64String([System.Text.Encoding]::UTF8.GetBytes($block + "`n"))

    return @(
        (Get-MarkedBlockRemovalCommand -File $File -Marker $Marker -NamePattern $namePattern),
        "echo '$encodedBlock' | base64 -d | sudo tee -a $File > /dev/null"
    )
}

Export-ModuleMember -Function Get-LinuxContainerRuntimeCriSocket,
Get-LinuxContainerRuntimeServiceName,
Get-SupportedLinuxContainerRuntimes,
Get-LinuxContainerRuntimeServiceNames,
Get-LinuxContainerRuntimeDisableCommands,
Get-LinuxContainerRuntimeReadinessCommand,
Get-LinuxContainerRuntimeSelectionCommands,
Get-LinuxNodeServicesStartCommand,
Get-LinuxNodeServicesStopCommand,
Get-LinuxContainerRuntimeImageListCommand,
Get-LinuxContainerRuntimeImageStoreSyncCommand,
Get-LinuxContainerRuntimeProxyEnvironmentPrefix,
Get-LinuxContainerRuntimeImagePullCommand,
Get-LinuxContainerRuntimeImagePushCommand,
Get-LinuxContainerRuntimeImageTagCommand,
Get-ContainerdImageRemovalCommand,
Get-ContainerdImageContentCompletionCommand,
Get-LinuxContainerRuntimeImageBuildCommand,
Get-LinuxContainerRuntimeImageExportCommand,
Get-LinuxContainerRuntimeImageImportCommand,
Get-ContainerdOwnershipProbeCommand,
Get-ContainerdForeignProbeCommand,
Get-ContainerdStackProbeCommand,
ConvertFrom-ContainerdStackProbeOutput,
Get-ContainerdRemovalCommands,
Get-ContainerdMirrorHostsToml,
Get-ContainerdRegistryConfigCommands,
Get-ContainerdRegistryHostsToml,
Get-ContainerdRegistryListCommand,
Get-BuildKitRegistryConfigCommands,
Get-ContainerdRegistryLoginCommand,
Get-ContainerdRegistryLogoutCommand,
Get-ContainerdRegistryAuthCommands,
Get-ContainerdRegistryRemovalCommands
