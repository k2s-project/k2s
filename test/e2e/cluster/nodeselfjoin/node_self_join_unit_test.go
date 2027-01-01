// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package nodeselfjoin

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k2s-project/k2s/internal/core/clusterconfig"
)

const (
	testToken = "abcdef.0123456789abcdef"
	testHash  = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

func TestParseJoinCommand(t *testing.T) {
	t.Run("accepts the multi-line output of kubeadm", func(t *testing.T) {
		output := "kubeadm join 172.19.1.100:6443 --token " + testToken + " \\\n\t--discovery-token-ca-cert-hash " + testHash + "\n"

		params, err := parseJoinCommand(output)

		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if params.apiServer != "172.19.1.100:6443" || params.token != testToken || params.caHash != testHash {
			t.Fatalf("unexpected params: %+v", params)
		}
		if got, err := params.envFileContent(""); err != nil || got != "API_SERVER=172.19.1.100:6443\nTOKEN="+testToken+"\nCA_HASH="+testHash+"\n" {
			t.Fatalf("unexpected env file: %q (error: %v)", got, err)
		}
	})

	for name, output := range map[string]string{
		"missing token":       "kubeadm join 172.19.1.100:6443 --discovery-token-ca-cert-hash " + testHash,
		"shell metacharacter": "kubeadm join 172.19.1.100:6443 --token " + testToken + "$(id) --discovery-token-ca-cert-hash " + testHash,
		"short hash":          "kubeadm join 172.19.1.100:6443 --token " + testToken + " --discovery-token-ca-cert-hash sha256:abc",
		"host name endpoint":  "kubeadm join evil.example.com:6443 --token " + testToken + " --discovery-token-ca-cert-hash " + testHash,
	} {
		t.Run("rejects "+name, func(t *testing.T) {
			if _, err := parseJoinCommand(output); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestJoinEnvFileProxy(t *testing.T) {
	params := joinParams{apiServer: "172.19.1.100:6443", token: testToken, caHash: testHash}

	t.Run("quotes a proxy with credentials, percent-encoding and a quote", func(t *testing.T) {
		got, err := params.envFileContent("http://user:p%40ss'w$rd@proxy.example.com:8080")

		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.HasSuffix(got, `PROXY_URL='http://user:p%40ss'\''w$rd@proxy.example.com:8080'`+"\n") {
			t.Fatalf("proxy is not shell-quoted: %q", got)
		}
	})

	t.Run("rejects a proxy with a line break", func(t *testing.T) {
		if _, err := params.envFileContent("http://proxy\nTOKEN=x"); err == nil {
			t.Fatal("expected an error")
		}
	})
}

func TestBuildJoinCommand(t *testing.T) {
	t.Run("keeps secrets out of the arguments and removes the env file", func(t *testing.T) {
		command, err := buildJoinCommand(clusterconfig.Node{Username: "admin", NodeType: clusterconfig.NodeTypeVMExisting, Proxy: "http://user:secret@172.19.1.1:8181"})

		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, expected := range []string{`"$TOKEN"`, `${PROXY_URL:+--proxy "$PROXY_URL"}`, "--node-type VM-EXISTING", "--ssh-user admin", "rm -f join.env"} {
			if !strings.Contains(command, expected) {
				t.Errorf("command %q does not contain %q", command, expected)
			}
		}
		if strings.Contains(command, "secret") {
			t.Errorf("command %q must not contain the proxy", command)
		}
		if strings.Contains(command, "--host-ip") {
			t.Errorf("command %q must leave --host-ip to the discovery of the script", command)
		}
	})

	for name, node := range map[string]clusterconfig.Node{
		"user with option syntax": {Username: "-oProxyCommand=x", NodeType: clusterconfig.NodeTypeHost},
		"unknown node type":       {Username: "admin", NodeType: "other"},
	} {
		t.Run("rejects "+name, func(t *testing.T) {
			if _, err := buildJoinCommand(node); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestNodePackageDetection(t *testing.T) {
	dir := t.TempDir()
	older := writeZip(t, filepath.Join(dir, "k2s-1.0.0-node-debian13-amd64.zip"), "packages/a.deb")
	newer := writeZip(t, filepath.Join(dir, "k2s-1.1.0-node-debian13-amd64.zip"), "packages/a.deb", joinScriptName)

	t.Run("picks the newest package of the directory", func(t *testing.T) {
		found, err := findNodePackageIn(dir)

		if err != nil || found != newer {
			t.Fatalf("expected %s, got %q (error: %v)", newer, found, err)
		}
	})

	t.Run("fails without a package", func(t *testing.T) {
		if _, err := findNodePackageIn(t.TempDir()); err == nil {
			t.Fatal("expected an error")
		}
	})

	t.Run("recognizes packages built without the join script", func(t *testing.T) {
		withoutScript, err := zipContains(older, joinScriptName)
		if err != nil || withoutScript {
			t.Fatalf("expected no join script in %s (error: %v)", older, err)
		}
		withScript, err := zipContains(newer, joinScriptName)
		if err != nil || !withScript {
			t.Fatalf("expected the join script in %s (error: %v)", newer, err)
		}
	})
}

func writeZip(t *testing.T, path string, entries ...string) string {
	t.Helper()
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	writer := zip.NewWriter(file)
	for _, entry := range entries {
		if _, err := writer.Create(entry); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}
