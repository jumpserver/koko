package proxy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/pkg/srvconn"
	"github.com/jumpserver/koko/sdk-go/model"
)

const (
	ResourceNamespace = "namespace"
	ResourcePod       = "pod"
	ResourceContainer = "container"

	defaultK8sClientTimeout = 15 * time.Second
	defaultK8sCmdTimeout    = 30 * time.Second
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
	mu        sync.RWMutex
	clientset *kubernetes.Clientset
	namespace string
	token     string
	gateway   *domainGateway
	done      chan struct{}
}

func NewKubernetesClient(address, namespace, token string, gateway *model.Gateway) (*KubernetesClient, error) {
	kc := &KubernetesClient{}
	if err := kc.InitClient(address, namespace, token, gateway); err != nil {
		return nil, err
	}
	return kc, nil
}

func (kc *KubernetesClient) InitClient(address, namespace, token string, gateway *model.Gateway) error {
	var (
		startedGateway *domainGateway
		success        bool
	)
	defer func() {
		if success {
			return
		}
		cleanupK8sResources(nil, startedGateway)
	}()

	if _, err := kc.GetKubeConfig(address, namespace, token); err != nil {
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
		if _, err = kc.GetKubeConfig(address, namespace, token); err != nil {
			return err
		}
	}

	kubeConf := &rest.Config{
		Host:            address,
		BearerToken:     token,
		Timeout:         defaultK8sClientTimeout,
		TLSClientConfig: rest.TLSClientConfig{Insecure: true},
	}

	if !srvconn.IsValidK8sUserToken(kubeConf) {
		return srvconn.ErrValidToken
	}

	listConf := rest.CopyConfig(kubeConf)
	listConf.Timeout = defaultK8sCmdTimeout
	clientset, err := kubernetes.NewForConfig(listConf)
	if err != nil {
		return fmt.Errorf("create kubernetes client failed: %w", err)
	}

	sessionDone := make(chan struct{})
	kc.mu.Lock()
	oldDone := kc.done
	oldGateway := kc.gateway
	kc.clientset = clientset
	kc.namespace = strings.TrimSpace(namespace)
	kc.token = token
	kc.gateway = startedGateway
	kc.done = sessionDone
	kc.mu.Unlock()
	success = true

	cleanupK8sResources(oldDone, oldGateway)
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

func (kc *KubernetesClient) GetTreeData() (string, error) {
	kc.mu.RLock()
	clientset := kc.clientset
	configuredNS := kc.namespace
	token := kc.token
	done := kc.done
	kc.mu.RUnlock()
	if clientset == nil {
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

	nsList, err := kc.resolveNamespaces(baseCtx, clientset, configuredNS, token)
	if err != nil {
		logger.Debugf("resolveNamespaces failed: %v", err)
		return "{}", err
	}
	if len(nsList) == 0 {
		return "{}", fmt.Errorf("no accessible namespaces detected for current credentials")
	}

	pods, err := kc.listPodsSmart(baseCtx, clientset, nsList)
	if err != nil {
		logger.Debugf("listPodsSmart failed: %v", err)
		return "{}", err
	}

	k8sTree := NewTree()
	for i := range pods {
		pod := &pods[i]
		for j := range pod.Spec.Containers {
			containerName := strings.TrimSpace(pod.Spec.Containers[j].Name)
			if containerName == "" {
				continue
			}
			k8sTree.InsertResource(pod.Namespace, pod.Name, containerName)
		}
	}

	namespaces := make(map[string]*Namespace)
	for _, ns := range nsList {
		namespaces[ns] = &Namespace{Name: ns, Type: ResourceNamespace}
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
	done := kc.done
	gw := kc.gateway
	kc.clientset = nil
	kc.namespace = ""
	kc.token = ""
	kc.gateway = nil
	kc.done = nil
	kc.mu.Unlock()

	cleanupK8sResources(done, gw)
}

func cleanupK8sResources(done chan struct{}, gw *domainGateway) {
	if done != nil {
		close(done)
	}
	if gw != nil {
		gw.Stop()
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

func (kc *KubernetesClient) resolveNamespaces(
	ctx context.Context,
	clientset *kubernetes.Clientset,
	configuredNS, token string,
) ([]string, error) {
	if configuredNS != "" {
		return []string{configuredNS}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	callCtx, cancel := context.WithTimeout(ctx, defaultK8sCmdTimeout)
	nsResp, err := clientset.CoreV1().Namespaces().List(callCtx, metav1.ListOptions{})
	cancel()
	if err == nil {
		nsList := make([]string, 0, len(nsResp.Items))
		for i := range nsResp.Items {
			if name := strings.TrimSpace(nsResp.Items[i].Name); name != "" {
				nsList = append(nsList, name)
			}
		}
		return nsList, nil
	}
	if ctx.Err() != nil {
		return nil, err
	}
	logger.Debugf("list namespaces failed: %v", err)

	if ns, tokenErr := extractNamespaceFromSAToken(token); tokenErr == nil && ns != "" {
		return []string{ns}, nil
	} else {
		logger.Debugf("extractNamespaceFromSAToken failed: %v", tokenErr)
	}

	return nil, fmt.Errorf("cannot determine accessible namespaces: no list permission, no SA token namespace, no context namespace")
}

func (kc *KubernetesClient) listPodsSmart(
	ctx context.Context,
	clientset *kubernetes.Clientset,
	nsList []string,
) ([]corev1.Pod, error) {
	if len(nsList) > 1 {
		callCtx, cancel := context.WithTimeout(ctx, defaultK8sCmdTimeout)
		podList, err := clientset.CoreV1().Pods(metav1.NamespaceAll).List(callCtx, metav1.ListOptions{})
		cancel()
		if err == nil {
			return podList.Items, nil
		}
		if ctx.Err() != nil {
			return nil, err
		}
	}

	var (
		all       []corev1.Pod
		lastErr   error
		succeeded bool
	)
	for _, ns := range nsList {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		callCtx, cancel := context.WithTimeout(ctx, defaultK8sCmdTimeout)
		podList, err := clientset.CoreV1().Pods(ns).List(callCtx, metav1.ListOptions{})
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			lastErr = err
			logger.Debugf("list pods in ns %q failed: %v", ns, err)
			continue
		}
		succeeded = true
		all = append(all, podList.Items...)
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
