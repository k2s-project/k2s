// SPDX-FileCopyrightText:  © 2024 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package clusterconfig

import (
	"bytes"
	"context"
	stdjson "encoding/json"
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

var utf8Bom = []byte{0xEF, 0xBB, 0xBF}

func readRaw(configPath string) ([]byte, error) {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil, err
	}
	return bytes.TrimPrefix(data, utf8Bom), nil
}

func Read(configDir string) (*Cluster, error) {
	configPath := ConfigPath(configDir)

	data, err := readRaw(configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			slog.Info("Cluster config file not found, assuming no additional nodes present", "path", configPath)

			return nil, nil
		}
		return nil, fmt.Errorf("error occurred while loading cluster config file: %w", err)
	}

	var config *Cluster
	if err := stdjson.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("error occurred while loading cluster config file: could not unmarshall file '%s' to json: %w", configPath, err)
	}

	return config, nil
}

func WriteCache(configDir string, cluster *Cluster) error {
	if configDir == "" || cluster == nil {
		return nil
	}

	data, err := json.MarshalIndent(cluster)
	if err != nil {
		return fmt.Errorf("marshal cluster cache: %w", err)
	}

	return kos.WriteFileAtomic(ConfigPath(configDir), data)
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
	configPath := ConfigPath(configDir)
	return kos.WithFileLock(configPath, func() error {
		existing, err := Read(configDir)
		if err != nil {
			return fmt.Errorf("keeping unreadable cluster.json cache untouched: %w", err)
		}
		topLevel, rawNodes := readRawProperties(configPath)

		byName := make(map[string]Node, len(apiNodes))
		var removedUids []string
		if existing != nil {
			for _, n := range existing.Nodes {
				byName[strings.ToLower(strings.TrimSpace(n.Name))] = n
			}
			removedUids = existing.RemovedUids
		}
		removed := make(map[string]bool, len(removedUids))
		for _, uid := range removedUids {
			removed[uid] = true
		}
		changed := false
		for _, n := range apiNodes {
			if n.Uid != "" && removed[n.Uid] {
				continue
			}
			key := strings.ToLower(strings.TrimSpace(n.Name))
			n.VmName = ""
			cached, ok := byName[key]
			if ok && IsSameNode(cached, n) {
				n.VmName = cached.VmName
			}
			if !ok || cached != n {
				changed = true
			}
			byName[key] = n
		}
		if !changed {
			return nil
		}
		merged := make([]Node, 0, len(byName))
		for _, n := range byName {
			merged = append(merged, n)
		}
		sort.Slice(merged, func(i, j int) bool {
			return merged[i].Name < merged[j].Name
		})
		return writeMerged(configDir, topLevel, rawNodes, merged, removedUids)
	})
}

// readRawProperties returns the top-level properties and the per-node properties (keyed by lower-case
// node name) of an existing cluster.json, so that properties unknown to this version are preserved.
func readRawProperties(configPath string) (map[string]stdjson.RawMessage, map[string]map[string]stdjson.RawMessage) {
	rawNodes := map[string]map[string]stdjson.RawMessage{}
	data, err := readRaw(configPath)
	if err != nil {
		return nil, rawNodes
	}
	var topLevel map[string]stdjson.RawMessage
	if err := stdjson.Unmarshal(data, &topLevel); err != nil {
		return nil, rawNodes
	}
	var nodes []map[string]stdjson.RawMessage
	if raw, ok := topLevel["nodes"]; ok {
		_ = stdjson.Unmarshal(raw, &nodes)
	}
	for _, node := range nodes {
		var name string
		if raw, ok := node["Name"]; ok {
			_ = stdjson.Unmarshal(raw, &name)
		}
		if key := strings.ToLower(strings.TrimSpace(name)); key != "" {
			rawNodes[key] = node
		}
	}
	return topLevel, rawNodes
}

// writeMerged writes the merged nodes, overlaying only the typed (known) properties onto the
// previously stored JSON objects so that unknown top-level and per-node properties survive.
func writeMerged(configDir string, topLevel map[string]stdjson.RawMessage, rawNodes map[string]map[string]stdjson.RawMessage, nodes []Node, removedUids []string) error {
	if topLevel == nil {
		topLevel = map[string]stdjson.RawMessage{}
	}
	mergedNodes := make([]map[string]stdjson.RawMessage, 0, len(nodes))
	for _, n := range nodes {
		typed, err := stdjson.Marshal(n)
		if err != nil {
			return fmt.Errorf("marshal cluster cache node: %w", err)
		}
		var known map[string]stdjson.RawMessage
		if err := stdjson.Unmarshal(typed, &known); err != nil {
			return fmt.Errorf("marshal cluster cache node: %w", err)
		}
		entry := rawNodes[strings.ToLower(strings.TrimSpace(n.Name))]
		if entry == nil {
			entry = map[string]stdjson.RawMessage{}
		}
		for _, field := range []string{"Uid", "VmName"} {
			delete(entry, field)
		}
		for k, v := range known {
			entry[k] = v
		}
		mergedNodes = append(mergedNodes, entry)
	}
	nodesRaw, err := stdjson.Marshal(mergedNodes)
	if err != nil {
		return fmt.Errorf("marshal cluster cache: %w", err)
	}
	for key := range topLevel {
		if strings.EqualFold(key, "nodes") || strings.EqualFold(key, "removedUids") {
			delete(topLevel, key)
		}
	}
	topLevel["nodes"] = nodesRaw
	if len(removedUids) > 0 {
		removedRaw, err := stdjson.Marshal(removedUids)
		if err != nil {
			return fmt.Errorf("marshal cluster cache: %w", err)
		}
		topLevel["removedUids"] = removedRaw
	} else {
		delete(topLevel, "removedUids")
	}

	data, err := json.MarshalIndent(topLevel)
	if err != nil {
		return fmt.Errorf("marshal cluster cache: %w", err)
	}
	return kos.WriteFileAtomic(ConfigPath(configDir), data)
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
