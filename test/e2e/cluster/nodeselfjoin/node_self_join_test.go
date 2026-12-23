// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package nodeselfjoin

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/k2s-project/k2s/internal/core/clusterconfig"
	"github.com/k2s-project/k2s/internal/definitions"
	"github.com/k2s-project/k2s/test/framework"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	// Overrides the node package that is searched in nodePackageDir
	nodePackageEnvVar = "K2S_E2E_NODE_PACKAGE"
	nodePackageDir    = `C:\var`
	nodePackagePrefix = "k2s-*-node-debian13-amd64.zip"
	joinScriptName    = "join-k2s-node.sh"

	// Relative to the home directory of the worker user
	workerWorkDir = "k2s-selfjoin"
	workerZipName = "node-package.zip"
	workerEnvName = "join.env"

	testNamespace  = "node-self-join-test"
	albumsImage    = "ghcr.io/k2s-project/k2s-example.albums-golang-linux:v1.0.0"
	curlImage      = "docker.io/curlimages/curl:8.5.0"
	albumsResource = "selfjoin"
)

var suite *framework.K2sTestSuite
var client kubernetes.Interface
var configDir string

func TestNodeSelfJoin(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Linux Worker Self-Join Acceptance Tests",
		Label("cli", "acceptance", "setup-required", "system-running", "invasive", "internet-required", "node-self-join"))
}

var _ = BeforeSuite(func(ctx context.Context) {
	if runtime.GOOS != "windows" {
		Skip("Self-join pickup by the nodereconciler service is only tested on the Windows K2s host")
	}
	suite = framework.Setup(ctx, framework.SystemMustBeRunning,
		framework.ClusterTestStepTimeout(45*time.Minute),
		framework.ClusterTestStepPollInterval(2*time.Second))
	DeferCleanup(suite.TearDown)

	configDir = suite.SetupInfo().Config.Host().K2sSetupConfigDir()

	var err error
	client, err = kubernetes.NewForConfig(suite.Cluster().Client().Resources().GetConfig())
	Expect(err).NotTo(HaveOccurred())
})

var _ = Describe("self-join of a Linux worker", Serial, Ordered, func() {
	var (
		worker     clusterconfig.Node
		packageZip string
		join       joinParams
		podCIDR    string
		nodeIP     string
	)

	BeforeAll(func(ctx context.Context) {
		config, err := clusterconfig.Read(configDir)
		Expect(err).NotTo(HaveOccurred())
		if config == nil {
			Skip("Skipping node self-join tests: no cluster.json found")
		}
		// A worker outside the control-plane network needs --host-ip to reach the API server, which this suite
		// leaves to discovery on purpose; only a VM on KubeSwitch reaches the API server directly.
		index := slices.IndexFunc(config.Nodes, func(node clusterconfig.Node) bool {
			return node.Role == clusterconfig.RoleWorker && node.OS == clusterconfig.OsTypeLinux &&
				node.NodeType == clusterconfig.NodeTypeVMExisting && node.Username != ""
		})
		if index < 0 {
			Skip("Skipping node self-join tests: no Linux worker of type VM-EXISTING with a stored SSH user found in cluster.json")
		}
		worker = config.Nodes[index]
		Expect(clusterconfig.IsValidSSHUsername(worker.Username)).To(BeTrue())
		GinkgoWriter.Printf("Self-join worker: name=%s ip=%s type=%s user=%s\n", worker.Name, worker.IpAddress, worker.NodeType, worker.Username)

		// Only a cluster with a Linux worker needs the package; others skip above
		packageZip, err = findNodePackage(os.Getenv(nodePackageEnvVar))
		Expect(err).NotTo(HaveOccurred())
		Expect(zipContains(packageZip, joinScriptName)).To(BeTrue(),
			"node package %s has no %s: it was built without self-join support", packageZip, joinScriptName)

		Expect(remote(ctx, worker, ". /etc/os-release && echo $VERSION_ID")).To(Equal("13"),
			"the debian13 node package can only be used on a Debian 13 worker")
	})

	AfterAll(func(ctx context.Context) {
		suite.Kubectl().Exec(ctx, "delete", "namespace", testNamespace, "--ignore-not-found", "--wait=false")
	})

	JustAfterEach(func(ctx context.Context) {
		if CurrentSpecReport().Failed() {
			collectDiagnostics(ctx, worker)
		}
	})

	It("removes the worker so that it can join by itself", func(ctx context.Context) {
		suite.K2sCli().MustExec(ctx, "node", "remove", "--name", worker.Name)

		suite.Cluster().ExpectNodeNotToExist(worker.Name, ctx)
		Expect(nodeInClusterConfig(worker.Name)).To(BeNil(), "node must be removed from cluster.json")
		Expect(remote(ctx, worker, "command -v kubelet >/dev/null 2>&1 && echo present || echo absent")).To(Equal("absent"),
			"k2s node remove must leave a worker without Kubernetes packages")
	})

	It("copies the node package to the worker and unpacks it", func(ctx context.Context) {
		remote(ctx, worker, "mkdir -p "+workerWorkDir)
		suite.K2sCli().MustExec(ctx, "node", "copy", "--ip-addr", worker.IpAddress, "--username", worker.Username,
			"--source", packageZip, "--target", workerWorkDir+"/"+workerZipName)

		// A Debian cloud image has python3 (cloud-init) but not necessarily unzip
		remote(ctx, worker, fmt.Sprintf("cd %s && rm -rf pkg && (command -v unzip >/dev/null 2>&1 && unzip -q %s -d pkg || python3 -m zipfile -e %s pkg) && test -f pkg/%s",
			workerWorkDir, workerZipName, workerZipName, joinScriptName))
	})

	It("creates a join token on the control plane", func(ctx context.Context) {
		controlPlane := getNode(ctx, suite.SetupInfo().RuntimeConfig.ControlPlaneConfig().Hostname())
		controlPlaneIP := internalIP(controlPlane)
		Expect(controlPlaneIP).NotTo(BeEmpty())

		// The output contains the token: keep it out of the test log
		output := suite.K2sCli().NoStdOut().MustExec(ctx, "node", "exec", "--ip-addr", controlPlaneIP,
			"--username", definitions.SSHRemoteUser, "--command", "sudo kubeadm token create --ttl 30m --print-join-command", "--raw")

		var err error
		join, err = parseJoinCommand(output)
		Expect(err).NotTo(HaveOccurred())
	})

	It("joins the cluster with join-k2s-node.sh", func(ctx context.Context) {
		// 'k2s node exec' logs its arguments, so the secrets (token and proxy credentials) go into a file instead
		envContent, err := join.envFileContent(worker.Proxy)
		Expect(err).NotTo(HaveOccurred())
		envFile, err := os.CreateTemp("", "k2s-selfjoin-*.env")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.Remove(envFile.Name()) })
		Expect(os.Chmod(envFile.Name(), 0o600)).To(Succeed())
		_, err = envFile.WriteString(envContent)
		Expect(err).NotTo(HaveOccurred())
		Expect(envFile.Close()).To(Succeed())

		suite.K2sCli().MustExec(ctx, "node", "copy", "--ip-addr", worker.IpAddress, "--username", worker.Username,
			"--source", envFile.Name(), "--target", workerWorkDir+"/"+workerEnvName)

		command, err := buildJoinCommand(worker)
		Expect(err).NotTo(HaveOccurred())
		suite.K2sCli().MustExec(ctx, "node", "exec", "--ip-addr", worker.IpAddress, "--username", worker.Username, "--command", command)
	})

	It("registers a Ready node with the K2s labels and annotations", func(ctx context.Context) {
		suite.Cluster().WaitForNodeToBeReady(worker.Name, ctx)

		node := getNode(ctx, worker.Name)
		Expect(node.Labels).To(HaveKeyWithValue(clusterconfig.LabelManaged, clusterconfig.LabelManagedValue))
		Expect(node.Labels).To(HaveKeyWithValue(clusterconfig.LabelNodeType, string(worker.NodeType)))
		Expect(node.Annotations).To(HaveKeyWithValue(clusterconfig.AnnotationSSHUser, worker.Username))
		Expect(node.Spec.PodCIDR).NotTo(BeEmpty())

		podCIDR = node.Spec.PodCIDR
		nodeIP = internalIP(node)
		Expect(nodeIP).To(Equal(worker.IpAddress))
	})

	It("records the node in cluster.json without any k2s command", func() {
		Eventually(func(g Gomega) {
			node := nodeInClusterConfig(worker.Name)
			g.Expect(node).NotTo(BeNil(), "nodereconciler has not refreshed cluster.json yet")
			g.Expect(node.IpAddress).To(Equal(nodeIP))
			g.Expect(node.PodCIDR).To(Equal(podCIDR))
			g.Expect(node.Username).To(Equal(worker.Username))
			g.Expect(node.NodeType).To(Equal(worker.NodeType))
			g.Expect(node.Role).To(Equal(clusterconfig.RoleWorker))
		}, 5*time.Minute, 5*time.Second).Should(Succeed())
	})

	It("programs a host route to the pod CIDR of the node", func(ctx context.Context) {
		command := fmt.Sprintf("(Get-NetRoute -DestinationPrefix '%s' -ErrorAction SilentlyContinue | Select-Object -ExpandProperty NextHop) -join ','", podCIDR)
		Eventually(func() string {
			return strings.TrimSpace(suite.Cli("powershell").NoStdOut().MustExec(ctx, "-Command", command))
		}, 5*time.Minute, 5*time.Second).Should(ContainSubstring(nodeIP), "no route to %s via %s on the host", podCIDR, nodeIP)
	})

	It("runs workloads on the node that are reachable from the host and the control plane", func(ctx context.Context) {
		controlPlaneName := suite.SetupInfo().RuntimeConfig.ControlPlaneConfig().Hostname()
		manifestFile := filepath.Join(GinkgoT().TempDir(), "workloads.yaml")
		Expect(os.WriteFile(manifestFile, []byte(workloadManifest(worker.Name, controlPlaneName)), 0o600)).To(Succeed())
		suite.Kubectl().MustExec(ctx, "apply", "-f", manifestFile)

		workerPodIP := waitForPodIP(ctx, "selfjoin-worker")
		controlPlanePodIP := waitForPodIP(ctx, "selfjoin-controlplane")

		By("reaching the pod on the new node from the Windows host")
		Eventually(func() int { return httpStatus(workerPodIP) }, 3*time.Minute, 5*time.Second).
			Should(Equal(http.StatusOK), "host cannot reach pod %s on node %s", workerPodIP, worker.Name)

		By("reaching the pod on the control plane from the pod on the new node")
		Eventually(func() string { return podCurl(ctx, "selfjoin-worker", controlPlanePodIP) }, 3*time.Minute, 5*time.Second).
			Should(Equal("200"))

		By("reaching the pod on the new node from the pod on the control plane")
		Eventually(func() string { return podCurl(ctx, "selfjoin-controlplane", workerPodIP) }, 3*time.Minute, 5*time.Second).
			Should(Equal("200"))
	})
})

// Runs a command on the worker over SSH and returns the trimmed remote output
func remote(ctx context.Context, worker clusterconfig.Node, command string) string {
	return strings.TrimSpace(suite.K2sCli().NoStdOut().MustExec(ctx, "node", "exec",
		"--ip-addr", worker.IpAddress, "--username", worker.Username, "--command", command, "--raw"))
}

func nodeInClusterConfig(name string) *clusterconfig.Node {
	config, err := clusterconfig.Read(configDir)
	Expect(err).NotTo(HaveOccurred())
	if config == nil {
		return nil
	}
	index := slices.IndexFunc(config.Nodes, func(node clusterconfig.Node) bool { return node.Name == name })
	if index < 0 {
		return nil
	}
	return &config.Nodes[index]
}

func getNode(ctx context.Context, name string) *corev1.Node {
	node, err := client.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	return node
}

func internalIP(node *corev1.Node) string {
	for _, address := range node.Status.Addresses {
		if address.Type == corev1.NodeInternalIP {
			return address.Address
		}
	}
	return ""
}

func waitForPodIP(ctx context.Context, name string) string {
	var podIP string
	Eventually(func(g Gomega) {
		pod, err := client.CoreV1().Pods(testNamespace).Get(ctx, name, metav1.GetOptions{})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(pod.Status.Phase).To(Equal(corev1.PodRunning))
		ready := slices.ContainsFunc(pod.Status.Conditions, func(condition corev1.PodCondition) bool {
			return condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue
		})
		g.Expect(ready).To(BeTrue(), "pod %s is not ready", name)
		g.Expect(pod.Status.PodIP).NotTo(BeEmpty())
		podIP = pod.Status.PodIP
	}, 10*time.Minute, 5*time.Second).Should(Succeed(), "pod %s did not become ready", name)
	return podIP
}

func httpStatus(podIP string) int {
	httpClient := http.Client{Timeout: 10 * time.Second}
	response, err := httpClient.Get(fmt.Sprintf("http://%s:80/%s", podIP, albumsResource))
	if err != nil {
		GinkgoWriter.Printf("GET %s failed: %v\n", podIP, err)
		return 0
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body)
	return response.StatusCode
}

// Returns the HTTP status code seen by the curl sidecar of the pod, or a failure text
func podCurl(ctx context.Context, pod, targetIP string) string {
	output, exitCode := suite.Kubectl().NoStdOut().Exec(ctx, "exec", pod, "-n", testNamespace, "-c", "curl-sidecar", "--",
		"curl", "-sS", "-o", "/dev/null", "-w", "%{http_code}", "--connect-timeout", "10", "--max-time", "20",
		fmt.Sprintf("http://%s:80/%s", targetIP, albumsResource))
	if exitCode != 0 {
		return fmt.Sprintf("curl failed with exit code %d", exitCode)
	}
	return strings.TrimSpace(output)
}

// Best effort: the commands are not expected to succeed
func collectDiagnostics(ctx context.Context, worker clusterconfig.Node) {
	GinkgoWriter.Println("--- diagnostics: nodes ---")
	suite.Kubectl().Exec(ctx, "get", "nodes", "-o", "wide", "--show-labels")
	GinkgoWriter.Println("--- diagnostics: nodereconciler service ---")
	suite.Cli("powershell").Exec(ctx, "-Command", "Get-Service nodereconciler | Format-List Name,Status,StartType")
	if worker.IpAddress != "" && worker.Username != "" {
		GinkgoWriter.Println("--- diagnostics: kubelet on the worker ---")
		suite.K2sCli().Exec(ctx, "node", "exec", "--ip-addr", worker.IpAddress, "--username", worker.Username,
			"--command", "sudo journalctl -u kubelet --no-pager -n 100; systemctl is-active crio kubelet k2s-routes", "--raw")
	}
}

func workloadManifest(workerName, controlPlaneName string) string {
	pod := func(name, nodeName string) string {
		return fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %[1]s
  namespace: %[3]s
spec:
  nodeSelector:
    kubernetes.io/hostname: %[2]s
  tolerations:
    - key: node-role.kubernetes.io/control-plane
      operator: Exists
      effect: NoSchedule
  containers:
    - name: albums
      image: %[4]s
      ports:
        - containerPort: 80
      env:
        - name: PORT
          value: "80"
        - name: RESOURCE
          value: %[6]s
    - name: curl-sidecar
      image: %[5]s
      command: ["sleep", "infinity"]
`, name, nodeName, testNamespace, albumsImage, curlImage, albumsResource)
	}

	return fmt.Sprintf("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n---\n%s---\n%s",
		testNamespace, pod("selfjoin-worker", workerName), pod("selfjoin-controlplane", controlPlaneName))
}

type joinParams struct {
	apiServer string
	token     string
	caHash    string
}

var (
	joinAPIServerPattern = regexp.MustCompile(`kubeadm join\s+(\S+)`)
	joinTokenPattern     = regexp.MustCompile(`--token\s+(\S+)`)
	joinHashPattern      = regexp.MustCompile(`--discovery-token-ca-cert-hash\s+(\S+)`)

	validAPIServer = regexp.MustCompile(`^\d{1,3}(\.\d{1,3}){3}:\d{1,5}$`)
	validToken     = regexp.MustCompile(`^[a-z0-9]{6}\.[a-z0-9]{16}$`)
	validCAHash    = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// Parses the output of 'kubeadm token create --print-join-command'. The values end up in a shell file, so they are validated strictly.
func parseJoinCommand(output string) (joinParams, error) {
	find := func(pattern, valid *regexp.Regexp, what string) (string, error) {
		match := pattern.FindStringSubmatch(output)
		if match == nil {
			return "", fmt.Errorf("join command has no %s", what)
		}
		if !valid.MatchString(match[1]) {
			return "", fmt.Errorf("join command has an invalid %s", what)
		}
		return match[1], nil
	}

	apiServer, err := find(joinAPIServerPattern, validAPIServer, "API server endpoint")
	if err != nil {
		return joinParams{}, err
	}
	token, err := find(joinTokenPattern, validToken, "token")
	if err != nil {
		return joinParams{}, err
	}
	caHash, err := find(joinHashPattern, validCAHash, "CA certificate hash")
	if err != nil {
		return joinParams{}, err
	}
	return joinParams{apiServer: apiServer, token: token, caHash: caHash}, nil
}

// The values of the join command are validated strictly; the proxy may contain credentials and any character, so it is quoted
func (p joinParams) envFileContent(proxy string) (string, error) {
	if strings.ContainsFunc(proxy, unicode.IsControl) {
		return "", errors.New("proxy contains control characters")
	}
	content := fmt.Sprintf("API_SERVER=%s\nTOKEN=%s\nCA_HASH=%s\n", p.apiServer, p.token, p.caHash)
	if proxy != "" {
		content += "PROXY_URL=" + shellQuote(proxy) + "\n"
	}
	return content, nil
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// The command reads the secrets, including the proxy, from the env file and removes it afterwards, whether the join worked or not.
// --host-ip is left out on purpose: the script has to discover it from kube-public/k2s-cluster-info.
func buildJoinCommand(worker clusterconfig.Node) (string, error) {
	if !clusterconfig.IsValidSSHUsername(worker.Username) {
		return "", fmt.Errorf("invalid SSH user %q", worker.Username)
	}
	if worker.NodeType != clusterconfig.NodeTypeHost && worker.NodeType != clusterconfig.NodeTypeVMExisting {
		return "", fmt.Errorf("unsupported node type %q", worker.NodeType)
	}

	args := fmt.Sprintf(`--api-server "$API_SERVER" --token "$TOKEN" --discovery-token-ca-cert-hash "$CA_HASH" --node-type %s --ssh-user %s ${PROXY_URL:+--proxy "$PROXY_URL"}`,
		worker.NodeType, worker.Username)

	return fmt.Sprintf(`cd %s && { sudo bash -c '. ./%s && bash ./pkg/%s %s'; rc=$?; rm -f %s; exit $rc; }`,
		workerWorkDir, workerEnvName, joinScriptName, args, workerEnvName), nil
}

func findNodePackage(override string) (string, error) {
	if override != "" {
		if _, err := os.Stat(override); err != nil {
			return "", fmt.Errorf("%s points to an unusable node package: %w", nodePackageEnvVar, err)
		}
		return override, nil
	}
	return findNodePackageIn(nodePackageDir)
}

func findNodePackageIn(dir string) (string, error) {
	matches, err := filepath.Glob(filepath.Join(dir, nodePackagePrefix))
	if err != nil {
		return "", err
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("no node package %s found in %s: build one with 'k2s system package --node-package --os debian13' or set %s",
			nodePackagePrefix, dir, nodePackageEnvVar)
	}
	slices.Sort(matches)
	return matches[len(matches)-1], nil
}

func zipContains(zipPath, name string) (bool, error) {
	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		return false, err
	}
	defer reader.Close()
	return slices.ContainsFunc(reader.File, func(file *zip.File) bool { return file.Name == name }), nil
}
