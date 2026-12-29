package proxy

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"github.com/jumpserver/koko/pkg/srvconn"
	"github.com/jumpserver/koko/sdk-go/model"
)

type directTCPIPPayload struct {
	DestAddr   string
	DestPort   uint32
	OriginAddr string
	OriginPort uint32
}

type testSSHGateway struct {
	addr       string
	port       int
	connClosed chan struct{}
	closeFn    func()
}

func handleTestSSHChannel(newChan gossh.NewChannel) {
	if newChan.ChannelType() != "direct-tcpip" {
		_ = newChan.Reject(gossh.UnknownChannelType, "unsupported")
		return
	}
	var payload directTCPIPPayload
	if err := gossh.Unmarshal(newChan.ExtraData(), &payload); err != nil {
		_ = newChan.Reject(gossh.ConnectionFailed, err.Error())
		return
	}
	targetAddr := net.JoinHostPort(payload.DestAddr, strconv.Itoa(int(payload.DestPort)))
	targetConn, dialErr := net.DialTimeout("tcp", targetAddr, 2*time.Second)
	if dialErr != nil {
		_ = newChan.Reject(gossh.ConnectionFailed, dialErr.Error())
		return
	}
	ch, chReqs, acceptChErr := newChan.Accept()
	if acceptChErr != nil {
		_ = targetConn.Close()
		return
	}
	go gossh.DiscardRequests(chReqs)
	go func() {
		defer ch.Close()
		defer targetConn.Close()
		done := make(chan struct{}, 2)
		go func() {
			_, _ = io.Copy(targetConn, ch)
			done <- struct{}{}
		}()
		go func() {
			_, _ = io.Copy(ch, targetConn)
			done <- struct{}{}
		}()
		<-done
	}()
}

func handleTestSSHConn(c net.Conn, sshCfg *gossh.ServerConfig, connClosed chan<- struct{}) {
	defer func() {
		select {
		case connClosed <- struct{}{}:
		default:
		}
	}()
	serverConn, chans, reqs, handshakeErr := gossh.NewServerConn(c, sshCfg)
	if handshakeErr != nil {
		_ = c.Close()
		return
	}
	go gossh.DiscardRequests(reqs)
	go func() {
		for newChan := range chans {
			handleTestSSHChannel(newChan)
		}
	}()
	_ = serverConn.Wait()
}

func startTestSSHGateway(t *testing.T, username, password string) *testSSHGateway {
	t.Helper()

	_, privKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	signer, err := gossh.NewSignerFromKey(privKey)
	if err != nil {
		t.Fatalf("create signer: %v", err)
	}

	sshCfg := &gossh.ServerConfig{
		PasswordCallback: func(c gossh.ConnMetadata, pass []byte) (*gossh.Permissions, error) {
			if c.User() == username && string(pass) == password {
				return nil, nil
			}
			return nil, errors.New("invalid credentials")
		},
	}
	sshCfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ssh gateway: %v", err)
	}

	connClosed := make(chan struct{}, 4)
	var (
		wg       sync.WaitGroup
		connsMu  sync.Mutex
		conns    = make(map[net.Conn]struct{})
		closed   bool
		stopOnce sync.Once
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			rawConn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			connsMu.Lock()
			if closed {
				connsMu.Unlock()
				_ = rawConn.Close()
				return
			}
			conns[rawConn] = struct{}{}
			connsMu.Unlock()

			wg.Add(1)
			go func(c net.Conn) {
				defer func() {
					connsMu.Lock()
					delete(conns, c)
					connsMu.Unlock()
					_ = c.Close()
					wg.Done()
				}()
				handleTestSSHConn(c, sshCfg, connClosed)
			}(rawConn)
		}
	}()

	tcpAddr := ln.Addr().(*net.TCPAddr)
	closeFn := func() {
		stopOnce.Do(func() {
			_ = ln.Close()
			connsMu.Lock()
			closed = true
			for c := range conns {
				_ = c.Close()
			}
			connsMu.Unlock()
			wg.Wait()
		})
	}
	t.Cleanup(closeFn)
	return &testSSHGateway{
		addr:       tcpAddr.IP.String(),
		port:       tcpAddr.Port,
		connClosed: connClosed,
		closeFn:    closeFn,
	}
}

func (g *testSSHGateway) modelGateway(username, password string) *model.Gateway {
	return &model.Gateway{
		ID:      "gw-test",
		Name:    "test-gateway",
		Address: g.addr,
		Protocols: model.Protocols{
			{Name: model.ProtocolSSH, Port: g.port},
		},
		Account: model.Account{
			BaseAccount: model.BaseAccount{
				Username: username,
				Secret:   password,
			},
		},
	}
}

const (
	testK8sSARPath   = "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews"
	testK8sGoodToken = "good-token"
	testK8sDefaultNS = "default"
)

func writeK8sJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func newSARAllowedResponse() map[string]any {
	return map[string]any{
		"kind":       "SelfSubjectAccessReview",
		"apiVersion": "authorization.k8s.io/v1",
		"status":     map[string]any{"allowed": true},
	}
}

func newK8sNamespaceList(names ...string) map[string]any {
	items := make([]map[string]any, 0, len(names))
	for _, name := range names {
		items = append(items, map[string]any{"metadata": map[string]any{"name": name}})
	}
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "NamespaceList",
		"items":      items,
	}
}

func mustGetK8sTree(t *testing.T, serverURL, token string) map[string]Namespace {
	t.Helper()
	kc, err := NewKubernetesClient(serverURL, "", token, nil)
	if err != nil {
		t.Fatalf("NewKubernetesClient failed: %v", err)
	}
	defer kc.Close()

	treeJSON, err := kc.GetTreeData()
	if err != nil {
		t.Fatalf("GetTreeData() error = %v", err)
	}
	var tree map[string]Namespace
	if err = json.Unmarshal([]byte(treeJSON), &tree); err != nil {
		t.Fatalf("unmarshal tree: %v", err)
	}
	return tree
}

func newK8sPodList(items ...map[string]any) map[string]any {
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "PodList",
		"items":      items,
	}
}

func newK8sPodItem(namespace, name string, containers ...string) map[string]any {
	specs := make([]map[string]any, 0, len(containers))
	for _, c := range containers {
		specs = append(specs, map[string]any{"name": c})
	}
	return map[string]any{
		"metadata": map[string]any{"name": name, "namespace": namespace},
		"spec":     map[string]any{"containers": specs},
	}
}

func TestKubernetesClientInitClientStopsGatewayOnTokenValidationFailure(t *testing.T) {
	gw := startTestSSHGateway(t, "gwuser", "gwpass")

	k8sServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer k8sServer.Close()

	kc := &KubernetesClient{}
	err := kc.InitClient(k8sServer.URL, testK8sDefaultNS, "bad-token", gw.modelGateway("gwuser", "gwpass"))
	if !errors.Is(err, srvconn.ErrValidToken) {
		t.Fatalf("expected ErrValidToken, got: %v", err)
	}
	if kc.gateway != nil {
		t.Fatal("expected kc.gateway to be cleared after InitClient failure")
	}
	if kc.clientset != nil {
		t.Fatal("expected kc.clientset to remain nil on failure")
	}

	select {
	case <-gw.connClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("gateway SSH connection was not closed after InitClient token validation failure")
	}
}

func TestKubernetesClientInitGetTreeDataAndCloseCleanup(t *testing.T) {
	gw := startTestSSHGateway(t, "gwuser", "gwpass")

	k8sServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case testK8sSARPath:
			writeK8sJSON(w, http.StatusCreated, newSARAllowedResponse())
		case "/api/v1/namespaces/default/pods":
			writeK8sJSON(w, http.StatusOK, newK8sPodList(newK8sPodItem(testK8sDefaultNS, "web-0", "nginx")))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer k8sServer.Close()

	kc, err := NewKubernetesClient(k8sServer.URL, testK8sDefaultNS, testK8sGoodToken, gw.modelGateway("gwuser", "gwpass"))
	if err != nil {
		t.Fatalf("expected NewKubernetesClient to succeed, got: %v", err)
	}

	treeJSON, err := kc.GetTreeData()
	if err != nil {
		t.Fatalf("GetTreeData() error = %v", err)
	}
	var tree map[string]Namespace
	if err = json.Unmarshal([]byte(treeJSON), &tree); err != nil {
		t.Fatalf("unmarshal tree json: %v", err)
	}
	ns, ok := tree[testK8sDefaultNS]
	if !ok || len(ns.Pods) != 1 || ns.Pods[0].Name != "web-0" || len(ns.Pods[0].Containers) != 1 || ns.Pods[0].Containers[0].Name != "nginx" {
		t.Fatalf("unexpected tree = %+v", tree)
	}

	kc.Close()
	if kc.clientset != nil || kc.gateway != nil {
		t.Fatalf("expected Close to clear clientset and gateway, got clientset=%v gateway=%v", kc.clientset, kc.gateway)
	}
	select {
	case <-gw.connClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("gateway SSH connection was not closed on KubernetesClient.Close()")
	}

	// Second Close must be a safe no-op and subsequent GetTreeData must fail.
	kc.Close()
	if _, err := kc.GetTreeData(); err == nil {
		t.Fatal("expected GetTreeData after Close to return an error")
	}
}

func TestKubernetesClientGetTreeDataNamespaceResolutionAndFallback(t *testing.T) {
	t.Run("lists cluster namespaces and all-namespaces pods", func(t *testing.T) {
		k8sServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case testK8sSARPath:
				writeK8sJSON(w, http.StatusCreated, newSARAllowedResponse())
			case "/api/v1/namespaces":
				writeK8sJSON(w, http.StatusOK, newK8sNamespaceList("app", "empty-ns"))
			case "/api/v1/pods":
				writeK8sJSON(w, http.StatusOK, newK8sPodList(newK8sPodItem("app", "api-1", "server", "sidecar")))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer k8sServer.Close()

		tree := mustGetK8sTree(t, k8sServer.URL, testK8sGoodToken)
		if len(tree) != 2 || len(tree["app"].Pods) != 1 || len(tree["app"].Pods[0].Containers) != 2 {
			t.Fatalf("unexpected cluster tree: %+v", tree)
		}
		if _, ok := tree["empty-ns"]; !ok {
			t.Fatalf("expected empty-ns to be present in tree: %+v", tree)
		}
	})

	t.Run("falls back to per-namespace pod list when all-namespaces pods is forbidden", func(t *testing.T) {
		k8sServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case testK8sSARPath:
				writeK8sJSON(w, http.StatusCreated, newSARAllowedResponse())
			case "/api/v1/namespaces":
				writeK8sJSON(w, http.StatusOK, newK8sNamespaceList("ns-ok", "ns-denied"))
			case "/api/v1/pods":
				w.WriteHeader(http.StatusForbidden)
			case "/api/v1/namespaces/ns-ok/pods":
				writeK8sJSON(w, http.StatusOK, newK8sPodList(newK8sPodItem("ns-ok", "svc-0", "app")))
			case "/api/v1/namespaces/ns-denied/pods":
				w.WriteHeader(http.StatusForbidden)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer k8sServer.Close()

		tree := mustGetK8sTree(t, k8sServer.URL, testK8sGoodToken)
		if len(tree["ns-ok"].Pods) != 1 || tree["ns-ok"].Pods[0].Name != "svc-0" {
			t.Fatalf("expected ns-ok pods to be returned on partial fallback, got %+v", tree)
		}
	})

	t.Run("falls back to SA JWT namespace when namespace list is forbidden", func(t *testing.T) {
		k8sServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case testK8sSARPath:
				writeK8sJSON(w, http.StatusCreated, newSARAllowedResponse())
			case "/api/v1/namespaces":
				w.WriteHeader(http.StatusForbidden)
			case "/api/v1/namespaces/team-a/pods":
				writeK8sJSON(w, http.StatusOK, newK8sPodList(newK8sPodItem("team-a", "worker-0", "main")))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer k8sServer.Close()

		saPayload := base64.RawURLEncoding.EncodeToString([]byte(`{"kubernetes.io/serviceaccount/namespace":"team-a"}`))
		tree := mustGetK8sTree(t, k8sServer.URL, "hdr."+saPayload+".sig")
		if len(tree) != 1 || len(tree["team-a"].Pods) != 1 || tree["team-a"].Pods[0].Name != "worker-0" {
			t.Fatalf("unexpected SA fallback tree: %+v", tree)
		}
	})
}

func TestKubernetesClientCloseCancelsInFlightGetTreeData(t *testing.T) {
	listEntered := make(chan struct{})
	release := make(chan struct{})
	var (
		enterOnce   sync.Once
		releaseOnce sync.Once
	)
	unblock := func() {
		releaseOnce.Do(func() { close(release) })
	}

	k8sServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case testK8sSARPath:
			writeK8sJSON(w, http.StatusCreated, newSARAllowedResponse())
		case "/api/v1/namespaces":
			enterOnce.Do(func() { close(listEntered) })
			select {
			case <-r.Context().Done():
			case <-release:
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(func() {
		unblock()
		k8sServer.Close()
	})

	kc, err := NewKubernetesClient(k8sServer.URL, "", testK8sGoodToken, nil)
	if err != nil {
		t.Fatalf("NewKubernetesClient failed: %v", err)
	}

	errCh := make(chan error, 1)
	go func() {
		_, treeErr := kc.GetTreeData()
		errCh <- treeErr
	}()

	select {
	case <-listEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("GetTreeData did not reach namespace list request")
	}

	kc.Close()

	select {
	case treeErr := <-errCh:
		if treeErr == nil {
			t.Fatal("expected GetTreeData to return cancellation error after Close()")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("GetTreeData did not cancel promptly after Close()")
	}
}

func TestKubernetesClientConcurrentCloseAndDomainGatewayNilStopAreSafe(t *testing.T) {
	// Stop on zero/unstarted domainGateway must not panic.
	(&domainGateway{}).Stop()
	(&domainGateway{selectedGateway: &model.Gateway{Name: "unstarted"}}).Stop()

	k8sServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == testK8sSARPath {
			writeK8sJSON(w, http.StatusCreated, newSARAllowedResponse())
			return
		}
		writeK8sJSON(w, http.StatusOK, newK8sPodList())
	}))
	defer k8sServer.Close()

	kc, err := NewKubernetesClient(k8sServer.URL, testK8sDefaultNS, testK8sGoodToken, nil)
	if err != nil {
		t.Fatalf("NewKubernetesClient failed: %v", err)
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			kc.Close()
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = kc.GetTreeData()
	}()
	wg.Wait()

	if _, err := kc.GetTreeData(); err == nil {
		t.Fatal("expected GetTreeData after Close to return an error")
	}
}

func TestExtractNamespaceFromSATokenTrimsWhitespace(t *testing.T) {
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"kubernetes.io/serviceaccount/namespace":"  prod-ns \n"}`))
	ns, err := extractNamespaceFromSAToken("hdr." + payload + ".sig")
	if err != nil {
		t.Fatalf("expected namespace extraction to succeed, got: %v", err)
	}
	if ns != "prod-ns" {
		t.Fatalf("expected trimmed namespace %q, got %q", "prod-ns", ns)
	}
}
