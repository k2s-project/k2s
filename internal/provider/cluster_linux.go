// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/k2s-project/k2s/internal/linux/lifecycle"
	"github.com/k2s-project/k2s/internal/output"
)

type linuxClusterProvider struct {
	installDir string
	configDir  string
	stdWriter  output.StreamWriter
}

const (
	podPhaseRunning     = "Running"
	podConditionReady   = "Ready"
	conditionStatusTrue = "True"
)

var systemPodNamespaces = []string{"kube-flannel", "kube-system"}

func newLinuxClusterProvider(cfg ProviderConfig) *linuxClusterProvider {
	return &linuxClusterProvider{
		installDir: cfg.InstallDir,
		configDir:  cfg.ConfigDir,
		stdWriter:  cfg.StdWriter,
	}
}

func (p *linuxClusterProvider) Install(cfg ClusterInstallConfig) error {
	if cfg.StdWriter == nil {
		return errors.New("install requires a StdWriter")
	}

	return lifecycle.Execute("Install", lifecycle.Operation{
		InstallDir:           cfg.InstallDir,
		ConfigDir:            cfg.ConfigDir,
		Version:              cfg.Version,
		ClusterName:          cfg.ClusterName,
		ControlPlaneHostname: cfg.ControlPlaneHostname,
		Proxy:                cfg.Proxy,
		NoProxy:              cfg.NoProxy,
		SkipStart:            cfg.SkipStart,
		LinuxOnly:            cfg.LinuxOnly,
		WorkerCPUCount:       cfg.WorkerCPUCount,
		WorkerMemory:         cfg.WorkerMemory,
		WorkerDiskSize:       cfg.WorkerDiskSize,
		WorkerImagePath:      cfg.WorkerImagePath,
	}, cfg.StdWriter, cfg.ShowLogs)
}

func (p *linuxClusterProvider) Uninstall(cfg ClusterUninstallConfig) error {
	return lifecycle.Execute("Uninstall", lifecycle.Operation{
		InstallDir: p.installDir,
		ConfigDir:  cfg.ConfigDir,
		LinuxOnly:  cfg.LinuxOnly,
		SkipPurge:  cfg.SkipPurge,
	}, p.stdWriter, cfg.ShowLogs)
}

func (p *linuxClusterProvider) Start(cfg ClusterStartConfig) error {
	return lifecycle.Execute("Start", lifecycle.Operation{
		InstallDir: p.installDir,
		ConfigDir:  p.configDir,
		LinuxOnly:  cfg.LinuxOnly,
	}, p.stdWriter, cfg.ShowLogs)
}

func (p *linuxClusterProvider) Stop(cfg ClusterStopConfig) error {
	return lifecycle.Execute("Stop", lifecycle.Operation{
		InstallDir: p.installDir,
		ConfigDir:  p.configDir,
		LinuxOnly:  cfg.LinuxOnly,
	}, p.stdWriter, cfg.ShowLogs)
}

func (p *linuxClusterProvider) Status(_ ClusterStatusConfig) (*ClusterStatus, error) {
	slog.Debug("[Status] Loading status via kubectl (Linux)")

	runningState := loadLinuxRunningState(newLinuxRunningStateProbes(p.installDir, p.configDir, p.stdWriter))
	status := &ClusterStatus{
		IsRunning: runningState.isRunning,
		Issues:    runningState.issues,
	}

	if !runningState.apiServerReachable {
		return status, nil
	}

	nodes, err := gatherNodeStatus()
	if err != nil {
		slog.Warn("[Status] Could not gather node info", "error", err)
		status.Issues = append(status.Issues, fmt.Sprintf("cannot list nodes: %v", err))
	} else {
		status.Nodes = nodes
	}

	pods, err := gatherPodStatus()
	if err != nil {
		slog.Warn("[Status] Could not gather pod info", "error", err)
	} else {
		status.Pods = pods
	}

	ver, err := gatherVersionInfo()
	if err != nil {
		slog.Warn("[Status] Could not gather version info", "error", err)
	}
	if ver != nil {
		status.K8sVersionInfo = &K8sVersionInfo{
			K8sServerVersion: ver.server,
			K8sClientVersion: ver.client,
		}
	}

	return status, nil
}

// ---------- kubectl helpers ----------

func isAPIServerReachable() bool {
	cmd := exec.Command("kubectl", "cluster-info", "--request-timeout=5s")
	return cmd.Run() == nil
}

type k8sNodeList struct {
	Items []k8sNodeItem `json:"items"`
}

type k8sNodeItem struct {
	Metadata struct {
		Name              string            `json:"name"`
		Labels            map[string]string `json:"labels"`
		CreationTimestamp string            `json:"creationTimestamp"`
	} `json:"metadata"`
	Status struct {
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
		NodeInfo struct {
			KubeletVersion   string `json:"kubeletVersion"`
			KernelVersion    string `json:"kernelVersion"`
			OsImage          string `json:"osImage"`
			ContainerRuntime string `json:"containerRuntimeVersion"`
		} `json:"nodeInfo"`
		Addresses []struct {
			Type    string `json:"type"`
			Address string `json:"address"`
		} `json:"addresses"`
		Capacity struct {
			CPU              string `json:"cpu"`
			EphemeralStorage string `json:"ephemeral-storage"`
			Memory           string `json:"memory"`
		} `json:"capacity"`
	} `json:"status"`
}

func gatherNodeStatus() ([]NodeStatus, error) {
	output, err := exec.Command("kubectl", "get", "nodes", "-o", "json").Output()
	if err != nil {
		return nil, fmt.Errorf("kubectl get nodes: %w", err)
	}

	var nodeList k8sNodeList
	if err := json.Unmarshal(output, &nodeList); err != nil {
		return nil, fmt.Errorf("parsing node JSON: %w", err)
	}

	var nodes []NodeStatus
	for _, n := range nodeList.Items {
		node := NodeStatus{
			Name:             n.Metadata.Name,
			KubeletVersion:   n.Status.NodeInfo.KubeletVersion,
			KernelVersion:    n.Status.NodeInfo.KernelVersion,
			OsImage:          n.Status.NodeInfo.OsImage,
			ContainerRuntime: n.Status.NodeInfo.ContainerRuntime,
			Capacity: NodeCapacity{
				Cpu:     n.Status.Capacity.CPU,
				Storage: n.Status.Capacity.EphemeralStorage,
				Memory:  n.Status.Capacity.Memory,
			},
		}

		node.Role = nodeRole(n.Metadata.Labels)

		for _, cond := range n.Status.Conditions {
			if cond.Type == "Ready" {
				node.IsReady = cond.Status == "True"
				if node.IsReady {
					node.Status = "Ready"
				} else {
					node.Status = "NotReady"
				}
				break
			}
		}

		for _, addr := range n.Status.Addresses {
			if addr.Type == "InternalIP" {
				node.InternalIp = addr.Address
				break
			}
		}

		if n.Metadata.CreationTimestamp != "" {
			if created, err := time.Parse(time.RFC3339, n.Metadata.CreationTimestamp); err == nil {
				node.Age = formatDuration(time.Since(created))
			}
		}

		nodes = append(nodes, node)
	}

	return nodes, nil
}

// nodeRole follows Get-NodeRole on a Windows host: control-plane label, then kubernetes.io/role.
func nodeRole(labels map[string]string) string {
	if _, ok := labels["node-role.kubernetes.io/control-plane"]; ok {
		return "control-plane"
	}
	if role := labels["kubernetes.io/role"]; role != "" {
		return role
	}
	var roles []string
	for label := range labels {
		if role, ok := strings.CutPrefix(label, "node-role.kubernetes.io/"); ok && role != "" {
			roles = append(roles, role)
		}
	}
	slices.Sort(roles)
	if len(roles) == 0 {
		if labels["k2s.io/managed"] == "true" {
			return "worker"
		}
		return ""
	}
	return roles[0]
}

type k8sPodListItems struct {
	Items []k8sPodItem `json:"items"`
}

type k8sPodItem struct {
	Metadata struct {
		Name              string `json:"name"`
		Namespace         string `json:"namespace"`
		CreationTimestamp string `json:"creationTimestamp"`
	} `json:"metadata"`
	Spec struct {
		NodeName   string `json:"nodeName"`
		Containers []struct {
			Name string `json:"name"`
		} `json:"containers"`
	} `json:"spec"`
	Status struct {
		Phase      string `json:"phase"`
		PodIP      string `json:"podIP"`
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
		ContainerStatuses []struct {
			Ready        bool `json:"ready"`
			RestartCount int  `json:"restartCount"`
			State        struct {
				Running    *struct{}                `json:"running"`
				Waiting    *k8sContainerStateReason `json:"waiting"`
				Terminated *k8sContainerStateReason `json:"terminated"`
			} `json:"state"`
		} `json:"containerStatuses"`
	} `json:"status"`
}

type k8sContainerStateReason struct {
	Reason string `json:"reason"`
}

func gatherPodStatus() ([]PodStatus, error) {
	var pods []PodStatus

	for _, namespace := range systemPodNamespaces {
		output, err := exec.Command("kubectl", "get", "pods", "-n", namespace, "-o", "json").Output()
		if err != nil {
			return nil, fmt.Errorf("kubectl get pods in namespace '%s': %w", namespace, err)
		}

		var podList k8sPodListItems
		if err := json.Unmarshal(output, &podList); err != nil {
			return nil, fmt.Errorf("parsing pod JSON: %w", err)
		}

		for _, p := range podList.Items {
			pods = append(pods, toPodStatus(p, time.Now()))
		}
	}

	return pods, nil
}

// toPodStatus treats a Pod as running only when its Ready condition is True and all of its containers are running and ready.
func toPodStatus(p k8sPodItem, now time.Time) PodStatus {
	total := len(p.Spec.Containers)
	ready := 0
	restarts := 0
	status := p.Status.Phase
	allContainersRunning := len(p.Status.ContainerStatuses) > 0

	for _, cs := range p.Status.ContainerStatuses {
		if cs.Ready {
			ready++
		}
		restarts += cs.RestartCount

		if cs.State.Running == nil {
			allContainersRunning = false
			if reason := containerStateReason(cs.State.Waiting, cs.State.Terminated); reason != "" {
				status = reason
			}
		}
	}

	pod := PodStatus{
		Name:      p.Metadata.Name,
		Namespace: p.Metadata.Namespace,
		Status:    status,
		Ip:        p.Status.PodIP,
		Node:      p.Spec.NodeName,
		Ready:     fmt.Sprintf("%d/%d", ready, total),
		Restarts:  fmt.Sprintf("%d", restarts),
		IsRunning: p.Status.Phase == podPhaseRunning && allContainersRunning && ready == total && isPodReady(p),
	}

	if created, err := time.Parse(time.RFC3339, p.Metadata.CreationTimestamp); err == nil {
		pod.Age = formatDuration(now.Sub(created))
	}

	return pod
}

func isPodReady(p k8sPodItem) bool {
	for _, cond := range p.Status.Conditions {
		if cond.Type == podConditionReady {
			return cond.Status == conditionStatusTrue
		}
	}
	return false
}

func containerStateReason(waiting, terminated *k8sContainerStateReason) string {
	if waiting != nil && waiting.Reason != "" {
		return waiting.Reason
	}
	if terminated != nil {
		return terminated.Reason
	}
	return ""
}

type versionResult struct {
	client string
	server string
}

func gatherVersionInfo() (*versionResult, error) {
	info := &versionResult{}

	if output, err := exec.Command("kubectl", "version", "--client", "-o", "json").Output(); err == nil {
		var v struct {
			ClientVersion struct {
				GitVersion string `json:"gitVersion"`
			} `json:"clientVersion"`
		}
		if json.Unmarshal(output, &v) == nil {
			info.client = v.ClientVersion.GitVersion
		}
	}

	if output, err := exec.Command("kubectl", "version", "-o", "json").Output(); err == nil {
		var v struct {
			ServerVersion struct {
				GitVersion string `json:"gitVersion"`
			} `json:"serverVersion"`
		}
		if json.Unmarshal(output, &v) == nil {
			info.server = v.ServerVersion.GitVersion
		}
	}

	return info, nil
}

func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	if d < 24*time.Hour {
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}
