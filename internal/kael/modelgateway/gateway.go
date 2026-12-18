// Package modelgateway exposes only the Responses endpoint to local Kael clients.
package modelgateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jumpserver/koko/internal/kael/model"
	"go.uber.org/zap"
)

const (
	Auto            = "auto"
	Responses       = "responses"
	ChatCompletions = "chat_completions"
	// Includes the JSON-encoded conversation, attachments and tool schemas.
	maxRequestBytes = 16 << 20
)

type Gateway struct {
	logger  *zap.Logger
	server  *http.Server
	baseURL string
	mu      sync.Mutex
	active  map[string]*binding
	slots   chan struct{}
}

// A session belongs to a single Codex process. Its token is usable only
// while a turn is active. The upstream credential never leaves Kael.
type Session struct {
	gateway *Gateway
	token   string
	base    string
	auto    bool
	chat    atomic.Bool
	key     string
	model   string
	client  *http.Client
}

type binding struct {
	session *Session
	ctx     context.Context
	cancel  context.CancelFunc
	logger  *zap.Logger
}

func New(logger *zap.Logger) (*Gateway, error) {
	if logger == nil {
		logger = zap.NewNop()
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen on model gateway: %w", err)
	}
	g := &Gateway{
		logger: logger, baseURL: "http://" + listener.Addr().String() + "/v1",
		active: make(map[string]*binding), slots: make(chan struct{}, 8),
	}
	g.server = &http.Server{
		Handler: g, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second,
		IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10, WriteTimeout: time.Hour,
	}
	go func() {
		if err := g.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("model gateway stopped", zap.Error(err))
		}
	}()
	return g, nil
}

func (g *Gateway) Close() {
	_ = g.server.Close()
	g.mu.Lock()
	defer g.mu.Unlock()
	for token, b := range g.active {
		b.cancel()
		b.session.client.CloseIdleConnections()
		delete(g.active, token)
	}
}

func upstreamURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || strings.ContainsAny(raw, "?#") || strings.HasSuffix(u.Host, ":") {
		return nil, errors.New("invalid upstream URL")
	}
	if u.Port() != "" {
		if port, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || port == 0 {
			return nil, errors.New("invalid upstream port")
		}
	}
	return u, nil
}

func (g *Gateway) NewSession(cfg model.Config) (*Session, error) {
	endpoint, err := upstreamURL(cfg.BaseURL)
	if err != nil || strings.TrimSpace(cfg.Model) == "" || strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("invalid model endpoint, model or API key")
	}
	base := strings.TrimRight(endpoint.String(), "/")
	apiType := cfg.APIType
	if apiType == "" {
		apiType = Auto
	}
	if apiType != Auto && apiType != Responses && apiType != ChatCompletions {
		return nil, errors.New("CHAT_AI_API_TYPE must be auto, responses or chat_completions")
	}
	// Honor an explicit wire format, without guessing from the vendor name.
	if apiType == Auto && (strings.HasSuffix(base, "/chat/completions") || strings.EqualFold(cfg.Provider, ChatCompletions)) {
		apiType = ChatCompletions
	}
	if strings.HasSuffix(base, "/chat/completions") {
		base = strings.TrimSuffix(base, "/chat/completions")
	} else {
		base = strings.TrimSuffix(base, "/responses")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if cfg.Proxy != "" {
		proxy, err := upstreamURL(cfg.Proxy)
		if err != nil || (proxy.EscapedPath() != "" && proxy.EscapedPath() != "/") {
			return nil, errors.New("invalid model proxy")
		}
		transport.Proxy = http.ProxyURL(proxy)
	}
	transport.TLSClientConfig = &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: cfg.IgnoreVerifyCerts, //nolint:gosec -- explicit model-only compatibility setting
	}
	transport.ResponseHeaderTimeout = cfg.Timeout
	if transport.ResponseHeaderTimeout <= 0 {
		transport.ResponseHeaderTimeout = 5 * time.Minute
	}
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	session := &Session{gateway: g, token: rand.Text(), base: base, auto: apiType == Auto, key: cfg.APIKey, model: cfg.Model, client: client}
	session.chat.Store(apiType == ChatCompletions)
	return session, nil
}

func (s *Session) BaseURL() string { return s.gateway.baseURL }
func (s *Session) Token() string   { return s.token }

// Activate binds the process credential to the current run. A reused process
// has at most one active turn. Release also cancels requests still in flight.
func (s *Session) Activate(ctx context.Context, fields ...zap.Field) (release func(), err error) {
	g := s.gateway
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active[s.token] != nil {
		return nil, errors.New("model session already active")
	}
	ctx, cancel := context.WithCancel(ctx)
	b := &binding{s, ctx, cancel, g.logger.With(fields...)}
	g.active[s.token] = b
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.active[s.token] != b {
			return
		}
		delete(g.active, s.token)
		cancel()
		s.client.CloseIdleConnections()
	}, nil
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" || r.URL.RawQuery != "" {
		http.NotFound(w, r)
		return
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	g.mu.Lock()
	b := g.active[token]
	g.mu.Unlock()
	if !ok || b == nil || b.ctx.Err() != nil {
		http.Error(w, "invalid model session", http.StatusUnauthorized)
		return
	}
	select {
	case g.slots <- struct{}{}:
		defer func() { <-g.slots }()
	default:
		http.Error(w, "model gateway busy", http.StatusTooManyRequests)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(b.ctx, cancel)
	defer stop()
	protocol := Responses
	if b.session.chat.Load() {
		protocol = ChatCompletions
	}
	out := &responseWriter{ResponseWriter: w}
	start := time.Now()
	id := uuid.NewString()
	defer func() {
		out.log(b.logger, id, protocol, b.session.model, time.Since(start))
	}()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		http.Error(out, "invalid or oversized model request", http.StatusRequestEntityTooLarge)
		return
	}
	var params struct {
		Model  string
		Stream bool
	}
	if json.Unmarshal(body, &params) != nil || params.Model != b.session.model {
		http.Error(out, "invalid model request", http.StatusBadRequest)
		return
	}
	out.stream = params.Stream
	if protocol == Responses {
		if !b.session.forward(ctx, out, body, r.Header, Responses) {
			return
		}
		// Only a definitive endpoint rejection can reach this point. No
		// headers, stream bytes or tool events have been sent to Codex.
		out.log(b.logger, id, Responses, b.session.model, time.Since(start))
		out.status = 0
		start = time.Now()
		protocol = ChatCompletions
	}
	body, err = chatRequest(body)
	if err != nil {
		http.Error(out, "unsupported Chat Completions request", http.StatusBadRequest)
		return
	}
	b.session.forward(ctx, out, body, r.Header, ChatCompletions)
}

// forward returns true only when auto detection should try Chat Completions.
func (s *Session) forward(ctx context.Context, w *responseWriter, body []byte, headers http.Header, protocol string) bool {
	path := "/responses"
	if protocol == ChatCompletions {
		path = "/chat/completions"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base+path, bytes.NewReader(body))
	if err != nil {
		http.Error(w, "invalid model endpoint", http.StatusBadGateway)
		return false
	}
	req.Header.Set("Authorization", "Bearer "+s.key)
	req.Header.Set("Content-Type", "application/json")
	if w.stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	if protocol == Responses {
		for _, name := range []string{"OpenAI-Beta", "X-Codex-Turn-State", "X-Codex-Turn-Metadata", "Session-Id", "Thread-Id"} {
			if v := headers.Get(name); v != "" {
				req.Header.Set(name, v)
			}
		}
	}
	resp, err := s.client.Do(req)
	if err != nil {
		http.Error(w, "model upstream unavailable", http.StatusBadGateway)
		return false
	}
	defer resp.Body.Close()
	var failure struct {
		Error struct {
			Code    string
			Message string
		}
	}
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
		_ = json.Unmarshal(data, &failure)
		if failure.Error.Message == "" {
			// Some providers use plain text or a top-level "detail" field.
			failure.Error.Message = string(data)
		}
		if s.auto && protocol == Responses && unsupportedEndpoint(resp.StatusCode, failure.Error.Code, failure.Error.Message) {
			w.status = resp.StatusCode
			return true
		}
	}
	for _, name := range []string{"X-Request-Id", "Retry-After", "X-Codex-Turn-State"} {
		if v := resp.Header.Get(name); v != "" {
			w.Header().Set(name, v)
		}
	}
	if resp.StatusCode != http.StatusOK {
		// Keep status-based retry behavior and the context-limit diagnostic.
		// Provider error bodies may echo headers, prompts or credentials.
		code := "upstream_error"
		if failure.Error.Code == "context_length_exceeded" {
			code = failure.Error.Code
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = fmt.Fprintf(w, `{"error":{"code":%q,"message":"model upstream error"}}`, code)
		return false
	}
	var input io.Reader = resp.Body
	chat := protocol == ChatCompletions
	if s.auto && !chat {
		// Some compatible endpoints accept Responses input but return Chat
		// output. Convert that reply in place without resending the prompt.
		input, chat = detectChat(resp.Body, w.stream)
	}
	if chat {
		w.converted = true
		err = chatResponse(w, input, w.stream)
		if err == nil && protocol == ChatCompletions {
			s.chat.Store(true)
		}
	} else {
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		_, err = io.Copy(w, input)
	}
	if err != nil || w.status == 0 {
		w.failed = true
		if w.status == 0 {
			http.Error(w, "invalid model response", http.StatusBadGateway)
		}
	}
	return false
}

// Look at the first SSE data line or a small non-streamed response. Replay
// every byte, including the first event, through the selected decoder.
func detectChat(body io.Reader, stream bool) (io.Reader, bool) {
	r := bufio.NewReaderSize(body, 64<<10)
	var data []byte
	var input io.Reader = r
	if stream {
		var prefix bytes.Buffer
		for prefix.Len() < r.Size() {
			line, err := r.ReadSlice('\n')
			prefix.Write(line)
			if bytes.HasPrefix(line, []byte("data:")) {
				data = line[len("data:"):]
				break
			}
			if err != nil || bytes.HasPrefix(line, []byte("event: response.")) {
				break
			}
		}
		input = io.MultiReader(&prefix, r)
	} else {
		data, _ = r.Peek(r.Size())
	}
	var head struct {
		Object  string
		Choices json.RawMessage
	}
	chat := json.Unmarshal(data, &head) == nil && (head.Object == "chat.completion" || head.Object == "chat.completion.chunk" || len(head.Choices) > 0)
	return input, chat
}

func unsupportedEndpoint(status int, code, message string) bool {
	switch status {
	case http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return true
	case http.StatusNotFound, http.StatusBadRequest, http.StatusUnprocessableEntity:
	default:
		return false
	}
	code, message = strings.ToLower(code), strings.ToLower(message)
	switch code {
	case "model_not_found", "response_not_found", "previous_response_not_found", "context_length_exceeded":
		return false
	case "unsupported_endpoint", "unsupported_api", "endpoint_not_supported":
		return true
	}
	if strings.Contains(message, "only supports chat completions") ||
		strings.Contains(message, "responses api is not supported") ||
		strings.Contains(message, "does not support the responses api") ||
		strings.Contains(message, "does not support responses api") ||
		strings.Contains(message, "does not support /responses") ||
		strings.Contains(message, "not supported in the v1/responses endpoint") {
		return true
	}
	if strings.Contains(message, "/responses") && (strings.Contains(message, "unsupported endpoint") || strings.Contains(message, "unknown endpoint")) {
		return true
	}
	// A missing model or expired response is not a missing route.
	return status == http.StatusNotFound && !strings.Contains(code+" "+message, "model") &&
		!strings.Contains(message, "previous_response")
}
