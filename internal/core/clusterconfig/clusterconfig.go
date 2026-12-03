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
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/k2s-project/k2s/internal/json"
)

type NodeType string
type Role string
type OS string

type Node struct {
	Name      string   `json:"Name"`
	IpAddress string   `json:"IpAddress"`
	Proxy     string   `json:"Proxy"`
	Username  string   `json:"Username"`
	PodCIDR   string   `json:"PodCIDR"`
	NodeType  NodeType `json:"NodeType"`
	Role      Role     `json:"Role"`
	OS        OS       `json:"OS"`
	VmName    string   `json:"VmName,omitempty"`
}

// Cluster represents the JSON structure.
type Cluster struct {
	Nodes []Node `json:"nodes"`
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

// WriteCache atomically refreshes the local cluster.json read-only fallback cache.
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

// ReadFromClientOrCache queries the Kubernetes API for nodes labeled k2s.io/managed=true,
// refreshes the local cluster.json cache on success, and falls back to cluster.json if the
// API is unreachable.
func ReadFromClientOrCache(ctx context.Context, client kubernetes.Interface, configDir string) (*Cluster, error) {
	if client != nil {
		list, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{
			LabelSelector: ManagedLabelSelector,
		})
		if err == nil {
			nodes := make([]Node, 0, len(list.Items))
			for _, item := range list.Items {
				nodes = append(nodes, NodeFromK8s(item))
			}
			sort.Slice(nodes, func(i, j int) bool {
				return nodes[i].Name < nodes[j].Name
			})
			cluster := &Cluster{Nodes: nodes}
			if cacheErr := WriteCache(configDir, cluster); cacheErr != nil {
				slog.Warn("Failed to refresh cluster.json cache from Kubernetes API", "err", cacheErr)
			}
			return cluster, nil
		}
		slog.Warn("Kubernetes API unreachable when reading additional nodes; falling back to cluster.json cache", "err", err)
	}

	return Read(configDir)
}

// ReadFromKubeconfigOrCache builds a client-go clientset from kubeconfigPath and queries the
// Kubernetes API first, falling back to cluster.json if the kubeconfig or API is unavailable.
func ReadFromKubeconfigOrCache(ctx context.Context, kubeconfigPath, configDir string) (*Cluster, error) {
	if kubeconfigPath != "" {
		restCfg, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
		if err == nil {
			restCfg.Timeout = 5 * time.Second
			clientset, clientErr := kubernetes.NewForConfig(restCfg)
			if clientErr == nil {
				return ReadFromClientOrCache(ctx, clientset, configDir)
			}
			slog.Warn("Failed to create Kubernetes client; falling back to cluster.json cache", "err", clientErr)
		} else {
			slog.Warn("Failed to load kubeconfig; falling back to cluster.json cache", "path", kubeconfigPath, "err", err)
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
