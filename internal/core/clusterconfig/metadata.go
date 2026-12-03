// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package clusterconfig

import (
	"strings"

	corev1 "k8s.io/api/core/v1"
)

const (
	// LabelManaged marks additional K2s-managed worker nodes (excludes control plane and local Windows worker).
	LabelManaged      = "k2s.io/managed"
	LabelManagedValue = "true"

	// LabelNodeType stores the K2s node provisioning type ("HOST" or "VM-EXISTING").
	LabelNodeType = "k2s.io/node-type"

	// ManagedLabelSelector selects all K2s-managed additional nodes via the Kubernetes API.
	ManagedLabelSelector = LabelManaged + "=" + LabelManagedValue

	// AnnotationSSHUser stores the optional SSH username for host-initiated operations.
	AnnotationSSHUser = "k2s.io/ssh-user"

	// AnnotationVmName stores the Hyper-V VM name for VM-EXISTING nodes.
	AnnotationVmName = "k2s.io/vm-name"

	// AnnotationProxy stores the optional HTTP proxy configured on the node.
	AnnotationProxy = "k2s.io/proxy"

	// AnnotationNodeType is accepted as a fallback if a node carries node-type as an annotation instead of a label.
	AnnotationNodeType = "k2s.io/node-type"

	// ClusterInfoConfigMapNamespace and ClusterInfoConfigMapName publish non-secret cluster networking metadata
	// for self-joining nodes.
	ClusterInfoConfigMapNamespace = "kube-public"
	ClusterInfoConfigMapName      = "k2s-cluster-info"
)

// NodeFromK8s maps a Kubernetes Node object with k2s.io metadata into a K2s clusterconfig.Node.
func NodeFromK8s(n corev1.Node) Node {
	node := Node{
		Name:    n.Name,
		PodCIDR: n.Spec.PodCIDR,
		Role:    RoleWorker,
		OS:      OsTypeLinux,
	}

	for _, addr := range n.Status.Addresses {
		if addr.Type == corev1.NodeInternalIP && addr.Address != "" {
			node.IpAddress = addr.Address
			break
		}
	}

	if n.Labels != nil {
		if osVal := strings.TrimSpace(n.Labels["kubernetes.io/os"]); osVal != "" {
			node.OS = OS(osVal)
		}
		if _, isCP := n.Labels["node-role.kubernetes.io/control-plane"]; isCP {
			node.Role = RoleControlPlane
		}
		if nt := strings.TrimSpace(n.Labels[LabelNodeType]); nt != "" {
			node.NodeType = NodeType(nt)
		}
	}

	if n.Annotations != nil {
		if node.NodeType == "" {
			if nt := strings.TrimSpace(n.Annotations[AnnotationNodeType]); nt != "" {
				node.NodeType = NodeType(nt)
			}
		}
		node.Username = strings.TrimSpace(n.Annotations[AnnotationSSHUser])
		node.VmName = strings.TrimSpace(n.Annotations[AnnotationVmName])
		node.Proxy = strings.TrimSpace(n.Annotations[AnnotationProxy])
	}

	if node.NodeType == "" {
		node.NodeType = NodeTypeHost
	}

	return node
}
