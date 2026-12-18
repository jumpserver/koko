package webproxy

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/pires/go-proxyproto"

	"github.com/jumpserver/koko/internal/proxytrust"
	"github.com/jumpserver/koko/pkg/logger"
)

const shutdownTimeout = 5 * time.Second

type Server struct {
	server        *http.Server
	proxyPolicy   proxyproto.ConnPolicyFunc
	transport     *http.Transport
	dialer        *net.Dialer
	auth          proxyAuth
	recordings    *recordingManager
	credentials   *credentialManager
	coreService   webProxyService
	forbiddenAddr func(netip.Addr) bool
	internal      *internalTargetBlocker
}

func NewServer(bindHost, port, recordingRoot, ffmpegPath string, coreService webProxyService) (*Server, error) {
	policy, err := proxytrust.FromEnv(nil)
	if err != nil {
		return nil, err
	}
	proxy := &Server{
		proxyPolicy:   policy,
		auth:          proxyAuth{sessions: make(map[string]*proxySession)},
		credentials:   newCredentialManager(coreService),
		coreService:   coreService,
		forbiddenAddr: forbiddenTargetAddr,
		internal:      newInternalTargetBlocker(nil),
	}
	proxy.dialer = &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second, Control: proxy.checkDialAddress}
	proxy.transport = &http.Transport{
		Proxy:                 nil,
		DialContext:           proxy.dialer.DialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	if recordingRoot != "" {
		manager, err := newRecordingManager(recordingRoot, ffmpegPath)
		if err != nil {
			return nil, err
		}
		proxy.recordings = manager
	}
	proxy.server = &http.Server{
		Addr:              net.JoinHostPort(bindHost, port),
		Handler:           proxy,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	return proxy, nil
}

// SetInternalTargets registers JumpServer Core and internal component endpoints
// (URLs, host:port pairs, hostnames, IPs, or comma-separated lists) that Web
// proxy sessions must never reach.
func (s *Server) SetInternalTargets(endpoints ...string) {
	if s.internal == nil {
		s.internal = newInternalTargetBlocker(endpoints)
		return
	}
	s.internal.addEndpoints(endpoints)
}

func (s *Server) Start() {
	logger.Infof("Start Web proxy server at %s", s.server.Addr)
	listener, err := net.Listen("tcp", s.server.Addr)
	if err == nil {
		err = s.serve(listener)
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Errorf("Web proxy server stopped unexpectedly: %s", err)
	}
}

func (s *Server) serve(listener net.Listener) error {
	if s.proxyPolicy != nil {
		listener = &proxyproto.Listener{
			Listener:          listener,
			ConnPolicy:        s.proxyPolicy,
			ReadHeaderTimeout: 3 * time.Second,
			ValidateHeader:    requireProxyV1TCP,
		}
	}
	return s.server.Serve(listener)
}

func (s *Server) Stop() {
	s.stopProxySessions()
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := s.server.Shutdown(ctx); err != nil {
		logger.Errorf("Stop Web proxy server failed: %s", err)
	}
	s.transport.CloseIdleConnections()
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, credentialPathPrefix) && !r.URL.IsAbs() {
		s.serveCredentials(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, recordingPathPrefix) && !r.URL.IsAbs() {
		s.serveRecording(w, r)
		return
	}

	auth := s.authenticateProxy(r)
	if auth == nil || auth.locked {
		requireProxyAuth(w)
		return
	}
	target, ok := parseProxyTarget(r)
	if !ok {
		http.Error(w, "invalid proxy target", http.StatusBadRequest)
		return
	}
	if s.isForbiddenTarget(target) {
		denyTarget(w, auth.id, target.authority())
		return
	}
	allowedTarget, ok := auth.targets.allows(target)
	if !ok {
		denyTarget(w, auth.id, target.authority())
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(auth.ctx, cancel)
	defer stop()
	r = r.WithContext(ctx)

	if r.Method == http.MethodConnect {
		s.serveTunnel(w, r, auth.id, allowedTarget)
		return
	}
	s.serveHTTP(w, r, auth.id)
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request, sessionID string) {
	outbound := r.Clone(r.Context())
	outbound.RequestURI = ""
	removeHopByHopHeaders(outbound.Header)

	response, err := s.transport.RoundTrip(outbound)
	if errors.Is(err, errTargetNotAllowed) {
		denyTarget(w, sessionID, r.URL.Host)
		return
	}
	if err != nil {
		http.Error(w, "upstream request failed", http.StatusBadGateway)
		logger.Warnf("Web proxy request to %s failed: %s", r.URL.Host, err)
		return
	}
	defer response.Body.Close()

	removeHopByHopHeaders(response.Header)
	copyHeaders(w.Header(), response.Header)
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, response.Body)
	logger.Infof("Web proxy %s %s -> %d", r.Method, r.URL.Host, response.StatusCode)
}

func (s *Server) serveTunnel(w http.ResponseWriter, r *http.Request, sessionID, target string) {
	upstream, err := s.dialer.DialContext(r.Context(), "tcp", target)
	if errors.Is(err, errTargetNotAllowed) {
		denyTarget(w, sessionID, target)
		return
	}
	if err != nil {
		http.Error(w, "upstream connection failed", http.StatusBadGateway)
		logger.Warnf("Web proxy CONNECT to %s failed: %s", target, err)
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		upstream.Close()
		http.Error(w, "connection hijacking is unavailable", http.StatusInternalServerError)
		return
	}
	client, buffered, err := hijacker.Hijack()
	if err != nil {
		upstream.Close()
		return
	}
	defer client.Close()
	defer upstream.Close()
	stop := context.AfterFunc(r.Context(), func() {
		client.Close()
		upstream.Close()
	})
	defer stop()

	if _, err = buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	if err = buffered.Flush(); err != nil {
		return
	}

	done := make(chan struct{}, 2)
	go copyTunnel(upstream, buffered, done)
	go copyTunnel(client, upstream, done)
	<-done
	logger.Infof("Web proxy CONNECT %s closed", target)
}

func denyTarget(w http.ResponseWriter, sessionID, target string) {
	logger.Warnf("Web proxy session %s denied target %s", sessionID, target)
	http.Error(w, "target is not allowed", http.StatusForbidden)
}

func removeHopByHopHeaders(header http.Header) {
	for _, value := range header.Values("Connection") {
		for _, name := range strings.Split(value, ",") {
			header.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range []string{
		"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Proxy-Connection",
		"TE", "Trailer", "Transfer-Encoding", "Upgrade",
	} {
		header.Del(name)
	}
}

func copyHeaders(dst, src http.Header) {
	for name, values := range src {
		for _, value := range values {
			dst.Add(name, value)
		}
	}
}

func copyTunnel(dst io.Writer, src io.Reader, done chan<- struct{}) {
	_, _ = io.Copy(dst, src)
	done <- struct{}{}
}
