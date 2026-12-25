package proxy

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/jumpserver/koko/pkg/srvconn"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/sdk-go/model"
)

const (
	ResourceNamespace = "namespace"
	ResourcePod       = "pod"
	ResourceContainer = "container"

	defaultK8sClientTimeout = 15 * time.Second
	defaultK8sCmdTimeout    = 30 * time.Second

	kubectlNoHeadersFlag     = "--no-headers"
	kubectlPodsCustomColumns = "custom-columns=NAMESPACE:.metadata.namespace,POD:.metadata.name,CONTAINER:.spec.containers[*].name"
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
	mu         sync.RWMutex
	configName string
	token      string
	gateway    *domainGateway
	done       chan struct{}
	closeSeq   uint64
}

func NewKubernetesClient(address, namespace, token string, gateway *model.Gateway) (*KubernetesClient, error) {
	kc := &KubernetesClient{}
	if err := kc.InitClient(address, namespace, token, gateway); err != nil {
		return nil, err
	}
	return kc, nil
}

func (kc *KubernetesClient) InitClient(address, namespace, token string, gateway *model.Gateway) error {
	kc.mu.RLock()
	startCloseSeq := kc.closeSeq
	kc.mu.RUnlock()

	var (
		startedGateway *domainGateway
		tmpFilePath    string
		success        bool
	)
	defer func() {
		if success {
			return
		}
		cleanupK8sResources(nil, tmpFilePath, startedGateway)
	}()

	kubeConfigYAML, err := kc.GetKubeConfig(address, namespace, token)
	if err != nil {
		return err
	}

	var proxyAddr *net.TCPAddr
	if gateway != nil {
		dGateway, err := newK8sGateWayServer(address, gateway)
		if err != nil {
			return fmt.Errorf("start domain gateway failed: %v", err)
		}
		if err = dGateway.Start(); err != nil {
			return fmt.Errorf("start domain gateway failed: %v", err)
		}
		startedGateway = dGateway
		proxyAddr = dGateway.GetListenAddr()
	}

	if proxyAddr != nil {
		originUrl, err := url.Parse(address)
		if err != nil {
			return err
		}
		address = ReplaceURLHostAndPort(originUrl, "127.0.0.1", proxyAddr.Port)
		kubeConfigYAML, err = kc.GetKubeConfig(address, namespace, token)
		if err != nil {
			return err
		}
	}

	kubeConf := &rest.Config{
		Host:        address,
		BearerToken: token,
		Timeout:     defaultK8sClientTimeout,
	}
	kubeConf.Insecure = true

	if !srvconn.IsValidK8sUserToken(kubeConf) {
		return srvconn.ErrValidToken
	}

	tmpFile, err := os.CreateTemp("", "kubeconfig-*.yaml")
	if err != nil {
		return fmt.Errorf("error creating temp file: %w", err)
	}
	tmpFilePath = tmpFile.Name()

	if _, err := tmpFile.Write([]byte(kubeConfigYAML)); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("error writing to temp file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("error closing temp file: %w", err)
	}

	sessionDone := make(chan struct{})
	kc.mu.Lock()
	if kc.closeSeq != startCloseSeq {
		kc.mu.Unlock()
		close(sessionDone)
		return errors.New("kubernetes client is closed")
	}
	oldDone := kc.done
	oldConfigName := kc.configName
	oldGateway := kc.gateway
	kc.configName = tmpFilePath
	kc.token = token
	kc.gateway = startedGateway
	kc.done = sessionDone
	kc.mu.Unlock()
	success = true

	cleanupK8sResources(oldDone, oldConfigName, oldGateway)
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

func (kc *KubernetesClient) GetKubeConfig(address, namespace, token string) (string, error) {
	kubeConfig := clientcmdapi.Config{
		Clusters: map[string]*clientcmdapi.Cluster{
			"remote-cluster": {Server: address, InsecureSkipTLSVerify: true},
		},
		Contexts: map[string]*clientcmdapi.Context{
			"remote-context": {Cluster: "remote-cluster", AuthInfo: "remote-user", Namespace: namespace},
		},
		CurrentContext: "remote-context",
		AuthInfos: map[string]*clientcmdapi.AuthInfo{
			"remote-user": {Token: token},
		},
	}
	if err := clientcmd.Validate(kubeConfig); err != nil {
		return "", err
	}
	data, err := clientcmd.Write(kubeConfig)
	return string(data), err
}

var (
	kubectlGetNamespacesArgs = []string{"get", "namespaces", "-o", "custom-columns=NAME:.metadata.name", kubectlNoHeadersFlag}
	kubectlGetPodsAllArgs    = []string{"get", "pods", "--all-namespaces", "-o", kubectlPodsCustomColumns, kubectlNoHeadersFlag}
	kubectlCurrentNSArgs     = []string{"config", "view", "--minify", "-o", "jsonpath={..namespace}"}

	isExecutableFile = func(path string) bool {
		info, err := os.Stat(path)
		return err == nil && !info.IsDir() && info.Mode().Perm()&0o111 != 0
	}
)

func kubectlGetPodsInNSArgs(ns string) []string {
	return []string{"get", "pods", "-n", ns, "-o", kubectlPodsCustomColumns, kubectlNoHeadersFlag}
}

func newKubectlCommand(ctx context.Context, args ...string) (*exec.Cmd, error) {
	switch {
	case isExecutableFile("/opt/koko/bin/kubectl"):
		return exec.CommandContext(ctx, "/opt/koko/bin/kubectl", args...), nil
	case isExecutableFile("/usr/local/bin/kubectl"):
		return exec.CommandContext(ctx, "/usr/local/bin/kubectl", args...), nil
	case isExecutableFile("/usr/bin/kubectl"):
		return exec.CommandContext(ctx, "/usr/bin/kubectl", args...), nil
	case isExecutableFile("/bin/kubectl"):
		return exec.CommandContext(ctx, "/bin/kubectl", args...), nil
	case isExecutableFile("/snap/bin/kubectl"):
		return exec.CommandContext(ctx, "/snap/bin/kubectl", args...), nil
	case isExecutableFile("/opt/homebrew/bin/kubectl"):
		return exec.CommandContext(ctx, "/opt/homebrew/bin/kubectl", args...), nil
	default:
		return nil, errors.New("kubectl binary not found in trusted paths")
	}
}

func (kc *KubernetesClient) GetTreeData() (string, error) {
	kc.mu.RLock()
	configName := kc.configName
	token := kc.token
	done := kc.done
	kc.mu.RUnlock()
	if configName == "" {
		return "{}", errors.New("kubernetes client is closed")
	}
	baseCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if done != nil {
		go func() {
			select {
			case <-done:
				cancel()
			case <-baseCtx.Done():
			}
		}()
	}
	env := append(os.Environ(), "KUBECONFIG="+configName)

	nsList, err := kc.resolveNamespaces(baseCtx, env, token)
	if err != nil {
		logger.Debugf("resolveNamespaces failed: %v", err)
		return "{}", err
	}
	if len(nsList) == 0 {
		return "{}", fmt.Errorf("no accessible namespaces detected for current credentials")
	}

	podLines, err := kc.listPodsSmart(baseCtx, env, nsList)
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
	kc.mu.Lock()
	kc.closeSeq++
	done := kc.done
	configName := kc.configName
	gw := kc.gateway
	kc.configName = ""
	kc.token = ""
	kc.gateway = nil
	kc.done = nil
	kc.mu.Unlock()

	cleanupK8sResources(done, configName, gw)
}

func cleanupK8sResources(done chan struct{}, configName string, gw *domainGateway) {
	var err error
	if done != nil {
		close(done)
	}
	if configName != "" {
		if removeErr := os.Remove(configName); removeErr != nil && !os.IsNotExist(removeErr) {
			err = errors.Join(err, fmt.Errorf("failed to remove kubeconfig file: %w", removeErr))
		}
	}
	if gw != nil {
		gw.Stop()
	}
	if err != nil {
		logger.Error(err)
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

func (kc *KubernetesClient) resolveNamespaces(ctx context.Context, env []string, token string) ([]string, error) {
	if curNS := strings.TrimSpace(kubectlOutOrEmpty(ctx, env, kubectlCurrentNSArgs...)); curNS != "" {
		return []string{curNS}, nil
	}

	if out, err := runKubectl(ctx, env, kubectlGetNamespacesArgs...); err == nil {
		return nonEmptyLines(out), nil
	}

	if ns, err := extractNamespaceFromSAToken(token); err == nil && ns != "" {
		return []string{ns}, nil
	} else {
		logger.Debugf("extractNamespaceFromSAToken failed: %v", err)
	}

	return nil, fmt.Errorf("cannot determine accessible namespaces: no list permission, no SA token namespace, no context namespace")
}

func (kc *KubernetesClient) listPodsSmart(ctx context.Context, env, nsList []string) ([]string, error) {
	if len(nsList) > 1 {
		if out, err := runKubectl(ctx, env, kubectlGetPodsAllArgs...); err == nil {
			return nonEmptyLines(out), nil
		} else if ctx.Err() != nil {
			return nil, err
		}
	}
	var (
		all       []string
		lastErr   error
		succeeded bool
	)
	for _, ns := range nsList {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out, err := runKubectl(ctx, env, kubectlGetPodsInNSArgs(ns)...)
		if err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			lastErr = err
			logger.Debugf("list pods in ns %q failed: %v", ns, err)
			continue
		}
		succeeded = true
		all = append(all, nonEmptyLines(out)...)
	}
	if !succeeded && lastErr != nil {
		return nil, lastErr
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
		if ns, ok := v.(string); ok {
			if trimmed := strings.TrimSpace(ns); trimmed != "" {
				return trimmed, nil
			}
		}
	}
	return "", fmt.Errorf("no serviceaccount namespace claim in token")
}

func runKubectl(parentCtx context.Context, env []string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(parentCtx, defaultK8sCmdTimeout)
	defer cancel()

	cmd, err := newKubectlCommand(ctx, args...)
	if err != nil {
		return "", fmt.Errorf("resolve kubectl binary failed: %w", err)
	}
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err = cmd.Run()
	if err != nil {
		return "", fmt.Errorf("kubectl %s failed: err: %w, stderr: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}

	return stdout.String(), nil
}

func kubectlOutOrEmpty(ctx context.Context, env []string, args ...string) string {
	out, err := runKubectl(ctx, env, args...)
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
