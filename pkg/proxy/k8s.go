package proxy

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"

	"k8s.io/client-go/rest"

	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/pkg/srvconn"
	"github.com/jumpserver/koko/sdk-go/model"
)

const (
	ResourceNamespace = "namespace"
	ResourcePod       = "pod"
	ResourceContainer = "container"
)

type Container struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type Pod struct {
	Name       string      `json:"name"`
	Type       string      `json:"type"`
	Containers []Container `json:"containers"`
}

type Namespace struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Pods []Pod  `json:"pods"`
}

type KubernetesClient struct {
	configName string
	token      string
	gateway    *domainGateway
}

// NewKubernetesClient prepares a resource tree client for the authorized cluster.
func NewKubernetesClient(auth *model.ConnectToken) (*KubernetesClient, error) {
	kc := &KubernetesClient{}
	if err := kc.InitClient(auth); err != nil {
		kc.Close()
		return nil, err
	}
	return kc, nil
}

func k8sConfig(auth *model.ConnectToken, tunnel *net.TCPAddr) (*rest.Config, error) {
	server, err := url.Parse(auth.Asset.Address)
	if err != nil {
		return nil, err
	}
	tlsConfig, err := srvconn.K8sTLSConfig(auth.Platform, server)
	if err != nil {
		return nil, err
	}
	cfg := &rest.Config{Host: auth.Asset.Address, BearerToken: auth.Account.Secret, TLSClientConfig: tlsConfig}
	if tunnel != nil {
		cfg.Host = ReplaceURLHostAndPort(server, localIP, tunnel.Port)
	}
	return cfg, nil
}

// InitClient opens the optional gateway and writes the session's temporary kubeconfig.
func (kc *KubernetesClient) InitClient(auth *model.ConnectToken) error {
	var proxyAddr *net.TCPAddr
	if auth.Gateway != nil {
		dGateway, err := newK8sGateWayServer(auth.Asset.Address, auth.Gateway)
		if err != nil {
			return fmt.Errorf("start domain gateway failed: %v", err)
		}
		if err = dGateway.Start(); err != nil {
			return fmt.Errorf("start domain gateway failed: %v", err)
		}
		kc.gateway = dGateway
		proxyAddr = dGateway.GetListenAddr()
	}

	cfg, err := k8sConfig(auth, proxyAddr)
	if err != nil {
		return err
	}
	if err := srvconn.ValidateK8sUserToken(cfg); err != nil {
		return err
	}
	namespace, _ := auth.Platform.GetProtocol(srvconn.ProtocolK8s).Setting["namespace"].(string)
	kubeConfigYAML, err := srvconn.KubeConfigBytes(cfg, namespace)
	if err != nil {
		return err
	}

	tmpFile, err := os.CreateTemp("", "kubeconfig-*.yaml")
	if err != nil {
		return fmt.Errorf("error creating temp file: %w", err)
	}
	defer tmpFile.Close()

	kc.configName = tmpFile.Name()
	if _, err := tmpFile.Write(kubeConfigYAML); err != nil {
		return fmt.Errorf("error writing to temp file: %w", err)
	}
	kc.token = cfg.BearerToken
	return nil
}

func newK8sGateWayServer(address string, gateway *model.Gateway) (*domainGateway, error) {
	dstHost, dstPort, err := ParseUrlHostAndPort(address)
	if err != nil {
		return nil, err
	}
	dGateway := &domainGateway{
		dstIP:           dstHost,
		dstPort:         dstPort,
		selectedGateway: gateway,
	}
	return dGateway, nil
}

var (
	getNamespacesLineAll     = "kubectl get namespaces -o custom-columns=NAME:.metadata.name --no-headers"
	getPodsAllNamespacesLine = "kubectl get pods --all-namespaces -o custom-columns=NAMESPACE:.metadata.namespace,POD:.metadata.name,CONTAINER:.spec.containers[*].name --no-headers"
	getPodsInNamespaceFmt    = "kubectl get pods -n %s -o custom-columns=NAMESPACE:.metadata.namespace,POD:.metadata.name,CONTAINER:.spec.containers[*].name --no-headers"
	getCurrentNSLine         = "kubectl config view --minify -o jsonpath='{..namespace}'"
)

func (kc *KubernetesClient) GetTreeData() (string, error) {
	env := append(os.Environ(), "KUBECONFIG="+kc.configName)

	nsList, err := kc.resolveNamespaces(env)
	if err != nil {
		logger.Debugf("resolveNamespaces failed: %v", err)
		return "{}", err
	}
	if len(nsList) == 0 {
		return "{}", fmt.Errorf("no accessible namespaces detected for current credentials")
	}

	podLines, err := kc.listPodsSmart(env, nsList)
	if err != nil {
		logger.Debugf("listPodsSmart failed: %v", err)
		return "{}", err
	}

	k8sTree := NewTree()
	for _, line := range podLines {
		record := strings.Fields(line)
		if len(record) < 3 {
			continue
		}
		nsName, podName, containerNames := record[0], record[1], record[2]
		for _, containerName := range strings.Split(containerNames, ",") {
			if strings.TrimSpace(containerName) == "" {
				continue
			}
			k8sTree.InsertResource(nsName, podName, containerName)
		}
	}

	namespaces := make(map[string]*Namespace)
	for _, ns := range nsList {
		namespaces[ns] = &Namespace{Name: ns, Type: "namespace"}
	}
	for _, ns := range k8sTree.SearchNamespaces() {
		namespaces[ns.Name] = &ns
	}

	jsonData, err := json.Marshal(namespaces)
	if err != nil {
		logger.Errorf("Error marshalling JSON: %v", err)
		return "{}", err
	}
	return string(jsonData), nil
}

func (kc *KubernetesClient) Close() {
	if kc.configName != "" {
		if err := os.Remove(kc.configName); err != nil {
			logger.Errorf("failed to remove kubeconfig file: %v", err)
		}
	}
	if kc.gateway != nil {
		kc.gateway.Stop()
	}
}

type K8sResourceTree struct {
	Root *K8sNode
}

type K8sNode struct {
	Name    string
	Type    string
	SubTree map[string]*K8sNode
}

func NewTree() *K8sResourceTree {
	return &K8sResourceTree{
		Root: NewNode(),
	}
}

func NewNode() *K8sNode {
	return &K8sNode{
		SubTree: make(map[string]*K8sNode),
	}
}

func (node *K8sNode) insert(resource, resourceType string) *K8sNode {
	if node.SubTree == nil {
		node.SubTree = make(map[string]*K8sNode)
	}
	if k8sNode, ok := node.SubTree[resource]; ok {
		return k8sNode
	}
	newNode := NewNode()
	newNode.Type = resourceType
	newNode.Name = resource
	node.SubTree[resource] = newNode
	return newNode
}

func (node *K8sNode) searchContainers() []Container {
	containers := make([]Container, 0, len(node.SubTree))
	for _, container := range node.SubTree {
		containers = append(containers, Container{
			Type: container.Type,
			Name: container.Name,
		})
	}
	return containers
}

func (node *K8sNode) searchPods() []Pod {
	pods := make([]Pod, 0, len(node.SubTree))
	for _, pod := range node.SubTree {
		pods = append(pods, Pod{
			Type:       pod.Type,
			Name:       pod.Name,
			Containers: pod.searchContainers(),
		})
	}
	return pods
}

func (tree *K8sResourceTree) SearchNamespaces() []Namespace {
	namespaces := make([]Namespace, 0, len(tree.Root.SubTree))
	for _, namespace := range tree.Root.SubTree {
		namespaces = append(namespaces, Namespace{
			Type: namespace.Type,
			Name: namespace.Name,
			Pods: namespace.searchPods(),
		})
	}
	return namespaces
}

func (tree *K8sResourceTree) InsertResource(ns, pod, container string) {
	cur := tree.Root
	cur.insert(ns, ResourceNamespace).
		insert(pod, ResourcePod).
		insert(container, ResourceContainer)
}

func (kc *KubernetesClient) resolveNamespaces(env []string) ([]string, error) {
	if curNS := strings.TrimSpace(shellOutOrEmpty(env, getCurrentNSLine)); curNS != "" {
		return []string{curNS}, nil
	}

	if out, err := runCmd(env, getNamespacesLineAll); err == nil {
		return nonEmptyLines(out), nil
	}

	if ns, err := extractNamespaceFromSAToken(kc.token); err == nil && ns != "" {
		return []string{ns}, nil
	} else {
		logger.Debugf("extractNamespaceFromSAToken failed: %v", err)
	}

	return nil, fmt.Errorf("cannot determine accessible namespaces: no list permission, no SA token namespace, no context namespace")
}

func (kc *KubernetesClient) listPodsSmart(env []string, nsList []string) ([]string, error) {
	if len(nsList) > 1 {
		if out, err := runCmd(env, getPodsAllNamespacesLine); err == nil {
			return nonEmptyLines(out), nil
		}
	}
	var all []string
	for _, ns := range nsList {
		cmd := fmt.Sprintf(getPodsInNamespaceFmt, shellEscape(ns))
		out, err := runCmd(env, cmd)
		if err != nil {
			logger.Debugf("list pods in ns %q failed: %v", ns, err)
			continue
		}
		all = append(all, nonEmptyLines(out)...)
	}
	return all, nil
}

func extractNamespaceFromSAToken(token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return "", fmt.Errorf("token is not a JWT")
	}
	payloadB64 := parts[1]

	payloadBytes, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		if payloadBytes2, err2 := base64.StdEncoding.DecodeString(payloadB64); err2 == nil {
			payloadBytes = payloadBytes2
		} else {
			return "", fmt.Errorf("failed to decode JWT payload: %v / %v", err, err2)
		}
	}

	var claims map[string]any
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return "", fmt.Errorf("failed to unmarshal JWT payload: %w", err)
	}

	if v, ok := claims["kubernetes.io/serviceaccount/namespace"]; ok {
		if ns, ok := v.(string); ok && strings.TrimSpace(ns) != "" {
			return ns, nil
		}
	}
	return "", fmt.Errorf("no serviceaccount namespace claim in token")
}

func runCmd(env []string, line string) (string, error) {
	cmd := exec.Command("bash", "-c", line)
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()

	if err != nil {
		return "", fmt.Errorf("cmd failed: %s, err: %w, stderr: %s", line, err, strings.TrimSpace(stderr.String()))
	}

	return stdout.String(), nil
}

func shellOutOrEmpty(env []string, line string) string {
	out, err := runCmd(env, line)
	if err != nil {
		return ""
	}
	return out
}

func nonEmptyLines(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	raw := strings.Split(strings.TrimSpace(s), "\n")
	dst := make([]string, 0, len(raw))
	for _, v := range raw {
		v = strings.TrimSpace(v)
		if v != "" && !strings.HasPrefix(v, "error:") {
			dst = append(dst, v)
		}
	}
	return dst
}

func shellEscape(s string) string {
	if !strings.ContainsAny(s, " \t\n'\"\\$`") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}
