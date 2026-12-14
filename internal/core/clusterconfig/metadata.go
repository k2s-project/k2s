// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package clusterconfig

import (
	"log/slog"
	"net"
	"net/url"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

const (
	LabelManaged      = "k2s.io/managed"
	LabelManagedValue = "true"
	LabelNodeType     = "k2s.io/node-type"

	ManagedLabelSelector = LabelManaged + "=" + LabelManagedValue

	AnnotationSSHUser = "k2s.io/ssh-user"
	AnnotationVmName  = "k2s.io/vm-name"
	AnnotationProxy   = "k2s.io/proxy"
	AnnotationStopped = "k2s.io/stopped"
)

// Must not start with '-' so SSH invocations cannot interpret a node-supplied value as an option flag.
var sshUsernamePattern = regexp.MustCompile(`^[a-zA-Z0-9._][a-zA-Z0-9._-]*$`)

func IsValidSSHUsername(username string) bool {
	return sshUsernamePattern.MatchString(username)
}

func SanitizeProxyURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if !strings.Contains(trimmed, "://") {
		if at := strings.LastIndex(trimmed, "@"); at >= 0 {
			return trimmed[at+1:]
		}
		return trimmed
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Opaque != "" {
		if at := strings.LastIndex(trimmed, "@"); at >= 0 {
			return trimmed[at+1:]
		}
		return trimmed
	}
	if parsed.User != nil {
		parsed.User = nil
	}
	return parsed.String()
}

func NodeFromK8s(n corev1.Node) Node {
	node := Node{
		Name:    n.Name,
		Uid:     string(n.UID),
		PodCIDR: n.Spec.PodCIDR,
		Role:    RoleWorker,
		OS:      OsTypeLinux,
	}

	for _, addr := range n.Status.Addresses {
		if addr.Type == corev1.NodeInternalIP && strings.TrimSpace(addr.Address) != "" {
			parsed := net.ParseIP(strings.TrimSpace(addr.Address))
			if parsed != nil && parsed.To4() != nil {
				node.IpAddress = parsed.String()
				break
			}
			slog.Warn("[ClusterConfig] Ignoring invalid InternalIP on node", "node", n.Name)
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
		if rawUser := strings.TrimSpace(n.Annotations[AnnotationSSHUser]); rawUser != "" {
			if IsValidSSHUsername(rawUser) {
				node.Username = rawUser
			} else {
				slog.Warn("[ClusterConfig] Ignoring invalid k2s.io/ssh-user annotation", "node", n.Name)
			}
		}
		node.VmName = strings.TrimSpace(n.Annotations[AnnotationVmName])
		node.Proxy = SanitizeProxyURL(n.Annotations[AnnotationProxy])
	}

	if node.NodeType == "" {
		node.NodeType = NodeTypeHost
	}

	return node
}
