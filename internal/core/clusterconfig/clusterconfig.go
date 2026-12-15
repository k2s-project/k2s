// SPDX-FileCopyrightText:  © 2024 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package clusterconfig

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/k2s-project/k2s/internal/json"
	kos "github.com/k2s-project/k2s/internal/os"
)

type NodeType string
type Role string
type OS string

type Node struct {
	Name      string   `json:"Name"`
	Uid       string   `json:"Uid,omitempty"`
	IpAddress string   `json:"IpAddress"`
	Proxy     string   `json:"Proxy"`
	Username  string   `json:"Username"`
	PodCIDR   string   `json:"PodCIDR"`
	NodeType  NodeType `json:"NodeType"`
	Role      Role     `json:"Role"`
	OS        OS       `json:"OS"`
	VmName    string   `json:"VmName,omitempty"`
}

// Cluster represents the JSON structure. RemovedUids lists the UIDs of nodes removed with
// 'k2s node remove'; every cache writer must ignore API data for these UIDs so that a refresh
// racing with the removal cannot reinsert the removed node.
type Cluster struct {
	Nodes       []Node   `json:"nodes"`
	RemovedUids []string `json:"removedUids,omitempty"`
}

const (
	NodeTypeHost       NodeType = "HOST"
	NodeTypeVMExisting NodeType = "VM-EXISTING"

	RoleWorker       Role = "worker"
	RoleControlPlane Role = "control-plane"

	OsTypeWindows = "windows"
	OsTypeLinux   = "linux"

	ConfigFileName = "cluster.json"
)

func ConfigPath(configDir string) string {
	return filepath.Join(configDir, ConfigFileName)
}

func Read(configDir string) (*Cluster, error) {
	configPath := ConfigPath(configDir)

	config, err := json.FromFile[Cluster](configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			slog.Info("Cluster config file not found, assuming no additional nodes present", "path", configPath)

			return nil, nil
		}
		return nil, fmt.Errorf("error occurred while loading cluster config file: %w", err)
	}

	return config, nil
}

func WriteCache(configDir string, cluster *Cluster) error {
	if configDir == "" || cluster == nil {
		return nil
	}
	if err := os.MkdirAll(configDir, 0755); err != nil {
		return fmt.Errorf("create config dir '%s': %w", configDir, err)
	}

	data, err := json.MarshalIndent(cluster)
	if err != nil {
		return fmt.Errorf("marshal cluster cache: %w", err)
	}

	configPath := ConfigPath(configDir)
	tmpFile, err := os.CreateTemp(configDir, "cluster.json.*.tmp")
	if err != nil {
		return fmt.Errorf("create temp cluster cache: %w", err)
	}
	tmpPath := tmpFile.Name()
	if _, err := tmpFile.Write(data); err != nil {
		tmpFile.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("write temp cluster cache: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("close temp cluster cache: %w", err)
	}
	if err := os.Rename(tmpPath, configPath); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("replace cluster cache '%s': %w", configPath, err)
	}
	return nil
}

// MergeIntoCache upserts API-sourced nodes into cluster.json without erasing cached entries
// for legacy unmigrated nodes or nodes deleted manually before 'k2s node remove'.
// The whole read-modify-write runs under the cross-process cluster.json lock shared by all
// cache writers. Nodes whose UID was tombstoned by 'k2s node remove' are skipped, and the
// host-recorded VmName binding of an entry is retained instead of trusting node-writable metadata.
func MergeIntoCache(configDir string, apiNodes []Node) error {
	if configDir == "" || len(apiNodes) == 0 {
		return nil
	}
	return kos.WithFileLock(ConfigPath(configDir), func() error {
		existing, err := Read(configDir)
		if err != nil {
			slog.Warn("[ClusterConfig] Replacing unreadable cluster.json cache", "err", err)
			existing = nil
		}
		byName := make(map[string]Node, len(apiNodes))
		var removedUids []string
		if existing != nil {
			for _, n := range existing.Nodes {
				byName[n.Name] = n
			}
			removedUids = existing.RemovedUids
		}
		removed := make(map[string]bool, len(removedUids))
		for _, uid := range removedUids {
			removed[uid] = true
		}
		for _, n := range apiNodes {
			if n.Uid != "" && removed[n.Uid] {
				continue
			}
			n.VmName = ""
			if cached, ok := byName[n.Name]; ok && IsSameNode(cached, n) {
				n.VmName = cached.VmName
			}
			byName[n.Name] = n
		}
		merged := make([]Node, 0, len(byName))
		for _, n := range byName {
			merged = append(merged, n)
		}
		sort.Slice(merged, func(i, j int) bool {
			return merged[i].Name < merged[j].Name
		})
		return WriteCache(configDir, &Cluster{Nodes: merged, RemovedUids: removedUids})
	})
}

// IsSameNode reports whether a cached entry describes the same Kubernetes Node object as current,
// i.e. the cached entry was not yet bound to a UID (host-recorded) or its UID matches.
func IsSameNode(cached, current Node) bool {
	return cached.Uid == "" || current.Uid == "" || cached.Uid == current.Uid
}

// ReadFromClientOrCache queries the Kubernetes API for nodes labeled k2s.io/managed=true,
// merges in any still-live unmigrated legacy nodes from cluster.json, refreshes the cache,
// and falls back to cluster.json only when the API is unreachable.
func ReadFromClientOrCache(ctx context.Context, client kubernetes.Interface, configDir string) (*Cluster, error) {
	if client != nil {
		list, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{
			LabelSelector: ManagedLabelSelector,
		})
		if err == nil {
			byName := make(map[string]Node, len(list.Items))
			apiNodes := make([]Node, 0, len(list.Items))
			for _, item := range list.Items {
				mapped := NodeFromK8s(item)
				byName[strings.ToLower(mapped.Name)] = mapped
				apiNodes = append(apiNodes, mapped)
			}
			if len(apiNodes) > 0 {
				if cacheErr := MergeIntoCache(configDir, apiNodes); cacheErr != nil {
					slog.Warn("[ClusterConfig] Failed to refresh cluster.json cache from Kubernetes API", "err", cacheErr)
				}
			}

			// Retain live unmigrated legacy workers (no Uid recorded yet) while excluding deleted or replaced nodes.
			if cached, readErr := Read(configDir); readErr == nil && cached != nil {
				for _, entry := range cached.Nodes {
					key := strings.ToLower(strings.TrimSpace(entry.Name))
					if apiNode, exists := byName[key]; exists && entry.VmName != "" && IsSameNode(entry, apiNode) {
						apiNode.VmName = entry.VmName
						byName[key] = apiNode
					}
				}
				for _, legacy := range cached.Nodes {
					key := strings.ToLower(strings.TrimSpace(legacy.Name))
					if key == "" || legacy.Uid != "" {
						continue
					}
					if _, exists := byName[key]; exists {
						continue
					}
					liveNode, getErr := client.CoreV1().Nodes().Get(ctx, key, metav1.GetOptions{})
					if getErr != nil {
						continue
					}
					if _, isCP := liveNode.Labels["node-role.kubernetes.io/control-plane"]; isCP {
						continue
					}
					if strings.EqualFold(liveNode.Labels["kubernetes.io/os"], OsTypeWindows) {
						continue
					}
					byName[key] = legacy
				}
			}

			nodes := make([]Node, 0, len(byName))
			for _, n := range byName {
				nodes = append(nodes, n)
			}
			sort.Slice(nodes, func(i, j int) bool {
				return nodes[i].Name < nodes[j].Name
			})
			return &Cluster{Nodes: nodes}, nil
		}
		slog.Warn("[ClusterConfig] Kubernetes API unreachable when reading additional nodes; falling back to cluster.json cache", "err", err)
	}

	return Read(configDir)
}

func ReadFromKubeconfigOrCache(ctx context.Context, kubeconfigPath, configDir string) (*Cluster, error) {
	if kubeconfigPath != "" {
		restCfg, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
		if err == nil {
			restCfg.Timeout = 5 * time.Second
			clientset, clientErr := kubernetes.NewForConfig(restCfg)
			if clientErr == nil {
				return ReadFromClientOrCache(ctx, clientset, configDir)
			}
			slog.Warn("[ClusterConfig] Failed to create Kubernetes client; falling back to cluster.json cache", "err", clientErr)
		} else {
			slog.Warn("[ClusterConfig] Failed to load kubeconfig; falling back to cluster.json cache", "path", kubeconfigPath, "err", err)
		}
	}

	return Read(configDir)
}

func GetNodeDirectory(nodeType string) string {
	switch NodeType(nodeType) {
	case NodeTypeHost:
		return "bare-metal"
	case NodeTypeVMExisting:
		return filepath.Join("hyper-v-vm", "existing-vm")
	default:
		return "unknown-node-type"
	}
}
