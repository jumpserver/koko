package proxy

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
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
		connClosed <- struct{}{}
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
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			rawConn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				handleTestSSHConn(c, sshCfg, connClosed)
			}(rawConn)
		}
	}()

	tcpAddr := ln.Addr().(*net.TCPAddr)
	return &testSSHGateway{
		addr:       tcpAddr.IP.String(),
		port:       tcpAddr.Port,
		connClosed: connClosed,
		closeFn: func() {
			_ = ln.Close()
			wg.Wait()
		},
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

func TestKubernetesClientInitClientStopsGatewayOnTokenValidationFailure(t *testing.T) {
	gw := startTestSSHGateway(t, "gwuser", "gwpass")
	defer gw.closeFn()

	k8sServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer k8sServer.Close()

	kc := &KubernetesClient{}
	err := kc.InitClient(k8sServer.URL, "default", "bad-token", gw.modelGateway("gwuser", "gwpass"))
	if !errors.Is(err, srvconn.ErrValidToken) {
		t.Fatalf("expected ErrValidToken, got: %v", err)
	}
	if kc.gateway != nil {
		t.Fatal("expected kc.gateway to be cleared after InitClient failure")
	}
	if kc.configName != "" {
		t.Fatalf("expected kc.configName to remain empty on failure, got %q", kc.configName)
	}

	select {
	case <-gw.connClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("gateway SSH connection was not closed after InitClient token validation failure")
	}
}

func TestKubernetesClientInitAndCloseCleanup(t *testing.T) {
	gw := startTestSSHGateway(t, "gwuser", "gwpass")
	defer gw.closeFn()

	k8sServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"kind":"SelfSubjectAccessReview","apiVersion":"authorization.k8s.io/v1","status":{"allowed":true}}`))
	}))
	defer k8sServer.Close()

	kc, err := NewKubernetesClient(k8sServer.URL, "default", "good-token", gw.modelGateway("gwuser", "gwpass"))
	if err != nil {
		t.Fatalf("expected NewKubernetesClient to succeed, got: %v", err)
	}
	cfgPath := kc.configName
	if cfgPath == "" {
		t.Fatal("expected non-empty kubeconfig temp file path")
	}
	if _, err := os.Stat(cfgPath); err != nil {
		t.Fatalf("expected kubeconfig temp file to exist: %v", err)
	}

	kc.Close()
	if kc.configName != "" || kc.gateway != nil {
		t.Fatalf("expected Close to clear configName and gateway, got configName=%q gateway=%v", kc.configName, kc.gateway)
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("expected kubeconfig temp file to be removed, stat err=%v", err)
	}
	select {
	case <-gw.connClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("gateway SSH connection was not closed on KubernetesClient.Close()")
	}

	// Second Close must be a safe no-op.
	kc.Close()
}

func TestKubernetesClientReinitReplacesPriorResourcesAndFailsAtomically(t *testing.T) {
	gw1 := startTestSSHGateway(t, "gwuser", "gwpass")
	defer gw1.closeFn()
	gw2 := startTestSSHGateway(t, "gwuser", "gwpass")
	defer gw2.closeFn()

	k8sServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer good-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"kind":"SelfSubjectAccessReview","apiVersion":"authorization.k8s.io/v1","status":{"allowed":true}}`))
	}))
	defer k8sServer.Close()

	kc, err := NewKubernetesClient(k8sServer.URL, "default", "good-token", gw1.modelGateway("gwuser", "gwpass"))
	if err != nil {
		t.Fatalf("first NewKubernetesClient failed: %v", err)
	}
	defer kc.Close()

	firstCfg := kc.configName
	// Failed re-init must stop gw2 and leave first config intact.
	if err := kc.InitClient(k8sServer.URL, "default", "bad-token", gw2.modelGateway("gwuser", "gwpass")); !errors.Is(err, srvconn.ErrValidToken) {
		t.Fatalf("expected ErrValidToken on failed re-init, got: %v", err)
	}
	select {
	case <-gw2.connClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("failed re-init gateway was not closed")
	}
	if kc.configName != firstCfg {
		t.Fatalf("failed re-init mutated active configName from %q to %q", firstCfg, kc.configName)
	}

	// Successful re-init must replace and clean up first config and gw1.
	if err := kc.InitClient(k8sServer.URL, "default", "good-token", gw2.modelGateway("gwuser", "gwpass")); err != nil {
		t.Fatalf("second InitClient failed: %v", err)
	}
	if kc.configName == firstCfg {
		t.Fatal("expected second InitClient to install a new kubeconfig file")
	}
	if _, err := os.Stat(firstCfg); !os.IsNotExist(err) {
		t.Fatalf("expected previous kubeconfig %q to be removed, stat err=%v", firstCfg, err)
	}
	select {
	case <-gw1.connClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("previous gateway was not closed after re-init")
	}
}

func TestKubernetesClientConcurrentCloseAndDomainGatewayNilStopAreSafe(t *testing.T) {
	// Stop on zero/unstarted domainGateway must not panic.
	(&domainGateway{}).Stop()
	(&domainGateway{selectedGateway: &model.Gateway{Name: "unstarted"}}).Stop()

	k8sServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"kind":"SelfSubjectAccessReview","apiVersion":"authorization.k8s.io/v1","status":{"allowed":true}}`))
	}))
	defer k8sServer.Close()

	kc, err := NewKubernetesClient(k8sServer.URL, "default", "good-token", nil)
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

func TestKubernetesClientCloseDuringInFlightInitCleansUpGatewayAndConfig(t *testing.T) {
	gw := startTestSSHGateway(t, "gwuser", "gwpass")
	defer gw.closeFn()

	reached := make(chan struct{})
	release := make(chan struct{})
	var reachOnce sync.Once
	k8sServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reachOnce.Do(func() { close(reached) })
		<-release
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"kind":"SelfSubjectAccessReview","apiVersion":"authorization.k8s.io/v1","status":{"allowed":true}}`))
	}))
	defer k8sServer.Close()

	kc := &KubernetesClient{}
	initErrCh := make(chan error, 1)
	go func() {
		initErrCh <- kc.InitClient(k8sServer.URL, "default", "good-token", gw.modelGateway("gwuser", "gwpass"))
	}()

	select {
	case <-reached:
	case <-time.After(3 * time.Second):
		t.Fatal("InitClient did not reach token check in time")
	}

	kc.Close()
	close(release)

	if err := <-initErrCh; err == nil {
		t.Fatal("expected InitClient to fail when Close ran concurrently")
	}
	if kc.configName != "" || kc.gateway != nil {
		t.Fatalf("expected closed client to have empty configName and nil gateway, got configName=%q gateway=%v", kc.configName, kc.gateway)
	}
	select {
	case <-gw.connClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("gateway SSH connection was not closed after concurrent Close during InitClient")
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

func TestNewKubectlCommandSelectsTrustedPath(t *testing.T) {
	origCheck := isExecutableFile
	t.Cleanup(func() { isExecutableFile = origCheck })

	isExecutableFile = func(path string) bool {
		return path == "/usr/local/bin/kubectl"
	}
	cmd, err := newKubectlCommand(context.Background(), "version")
	if err != nil {
		t.Fatalf("newKubectlCommand failed: %v", err)
	}
	if cmd.Path != "/usr/local/bin/kubectl" {
		t.Fatalf("expected /usr/local/bin/kubectl, got %q", cmd.Path)
	}

	isExecutableFile = func(string) bool { return false }
	if _, err := newKubectlCommand(context.Background(), "version"); err == nil {
		t.Fatal("expected error when kubectl is missing from trusted paths")
	}

	exePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable failed: %v", err)
	}
	if !origCheck(exePath) {
		t.Fatalf("expected test executable %q to be detected as executable", exePath)
	}
	if origCheck(t.TempDir()) {
		t.Fatal("expected directory not to be detected as executable")
	}
}
