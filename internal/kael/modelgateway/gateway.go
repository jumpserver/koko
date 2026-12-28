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
	"regexp"
	"slices"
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
	// CodexModel is local to the Codex provider. Upstreams use the configured model.
	CodexModel = "kael-agent"
	// Includes the JSON-encoded conversation, attachments and tool schemas.
	maxRequestBytes = 16 << 20
)

type Gateway struct {
	logger  *zap.Logger
	server  *http.Server
	baseURL string
	mu      sync.Mutex
	active  map[string]*binding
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
	codex   bool
	client  *http.Client
	timeout time.Duration
}

type binding struct {
	session     *Session
	ctx         context.Context
	cancel      context.CancelFunc
	logger      *zap.Logger
	requests    atomic.Uint32
	retries     int
	onRetry     func(attempt, maxRetries, status int) error
	outputLimit error // guarded by gateway.mu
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
		active: make(map[string]*binding),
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

// EffectiveAPIType applies the configured wire format before any requests.
// Auto remains eligible for endpoint detection unless the config selects Chat.
func EffectiveAPIType(cfg model.Config) string {
	if cfg.APIType != "" && cfg.APIType != Auto {
		return cfg.APIType
	}
	if strings.HasSuffix(strings.TrimRight(cfg.BaseURL, "/"), "/chat/completions") || strings.EqualFold(cfg.Provider, ChatCompletions) {
		return ChatCompletions
	}
	return Auto
}

func (g *Gateway) NewSession(cfg model.Config) (*Session, error) {
	endpoint, err := upstreamURL(cfg.BaseURL)
	if err != nil || strings.TrimSpace(cfg.Model) == "" || strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("invalid model endpoint, model or API key")
	}
	base := strings.TrimRight(endpoint.String(), "/")
	apiType := EffectiveAPIType(cfg)
	if apiType != Auto && apiType != Responses && apiType != ChatCompletions {
		return nil, errors.New("CHAT_AI_API_TYPE must be auto, responses or chat_completions")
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
	session := &Session{
		gateway: g, token: rand.Text(), base: base, auto: apiType == Auto,
		key: cfg.APIKey, model: cfg.Model, client: client, timeout: transport.ResponseHeaderTimeout,
	}
	session.chat.Store(apiType == ChatCompletions)
	return session, nil
}

// NewCodexSession binds the fixed Codex model name to this session's upstream.
func (g *Gateway) NewCodexSession(cfg model.Config) (*Session, error) {
	s, err := g.NewSession(cfg)
	if err != nil {
		return nil, err
	}
	s.codex = true
	return s, nil
}

func (s *Session) BaseURL() string { return s.gateway.baseURL }
func (s *Session) Token() string   { return s.token }

// Codex may report a failed SSE stream without its original error code.
// Keep the local cause on this turn only, even when the process is reused.
func (s *Session) OutputLimitError() error {
	s.gateway.mu.Lock()
	defer s.gateway.mu.Unlock()
	if b := s.gateway.active[s.token]; b != nil {
		return b.outputLimit
	}
	return nil
}

// Activate binds the process credential to the current run. A reused process
// has at most one active turn. Release also cancels requests still in flight.
func (s *Session) Activate(ctx context.Context, fields ...zap.Field) (release func(), err error) {
	return s.ActivateWithRetries(ctx, 0, nil, fields...)
}

// ActivateWithRetries scopes the retry budget and progress callback to one run.
func (s *Session) ActivateWithRetries(ctx context.Context, retries int, onRetry func(int, int, int) error, fields ...zap.Field) (release func(), err error) {
	g := s.gateway
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active[s.token] != nil {
		return nil, errors.New("model session already active")
	}
	ctx, cancel := context.WithCancel(ctx)
	b := &binding{session: s, ctx: ctx, cancel: cancel, logger: g.logger.With(fields...), retries: retries, onRetry: onRetry}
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
	logger := b.logger.With(zap.Uint32("request_index", b.requests.Add(1)))
	defer func() {
		out.log(logger, id, protocol, b.session.model, time.Since(start))
	}()
	body, history := readModelRequest(r, protocol == Responses)
	if b.session.codex && body != nil && len(body) <= maxRequestBytes {
		body = replaceCodexModel(body, b.session.model)
		if body == nil {
			out.writeError(http.StatusBadRequest, "invalid_request_error")
			return
		}
	}
	if body == nil || len(body) > maxRequestBytes {
		http.Error(out, "invalid or oversized model request", http.StatusRequestEntityTooLarge)
		return
	}
	var params struct {
		Model  string
		Stream bool
	}
	if json.Unmarshal(body, &params) != nil || params.Model != b.session.model {
		out.writeError(http.StatusBadRequest, "invalid_request_error")
		return
	}
	out.stream = params.Stream
	out.desktop = history
	converted := false
	for {
		if protocol == ChatCompletions && !converted {
			var err error
			body, err = chatRequest(body)
			if err != nil {
				out.writeError(http.StatusBadRequest, "unsupported_chat_input")
				return
			}
			converted = true
		}
		out.requestBytes = len(body)
		fallback := b.forward(ctx, out, body, r.Header, protocol, id)
		if out.errorCode == "" || out.errorCode == model.OutputLimitCode {
			return // The response has already been delivered. Never replay it.
		}
		elapsed := time.Since(start)
		attempt := out.attempt
		if !fallback {
			attempt++
			if !b.waitRetry(ctx, attempt, out.status) {
				out.writeError(out.status, out.errorCode)
				return
			}
		}
		out.log(logger, id, protocol, b.session.model, elapsed)
		if fallback {
			protocol = ChatCompletions
		}
		clear(w.Header())
		out = &responseWriter{ResponseWriter: w, stream: params.Stream, attempt: attempt, desktop: out.desktop}
		start = time.Now()
	}
}

// Replace exactly one top-level model value. Preserve other wire bytes, including
// nested model fields, opaque extensions and numbers beyond float64 precision.
func replaceCodexModel(body []byte, upstream string) []byte {
	dec := json.NewDecoder(bytes.NewReader(body))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil
	}
	var start, end int
	var raw json.RawMessage
	for dec.More() {
		key, err := dec.Token()
		if err != nil || dec.Decode(&raw) != nil {
			return nil
		}
		name, _ := key.(string)
		if !strings.EqualFold(name, "model") {
			continue
		}
		var alias string
		if name != "model" || end != 0 || json.Unmarshal(raw, &alias) != nil || alias != CodexModel {
			return nil
		}
		end = int(dec.InputOffset())
		start = end - len(raw)
	}
	if end == 0 {
		return nil
	}
	encoded, _ := json.Marshal(upstream)
	return slices.Replace(body, start, end, encoded...)
}

func (b *binding) waitRetry(ctx context.Context, attempt, status int) bool {
	if attempt > b.retries || ctx.Err() != nil {
		return false
	}
	switch status {
	case http.StatusRequestTimeout, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
	default:
		return false
	}
	if b.onRetry != nil && b.onRetry(attempt, b.retries, status) != nil {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(500 * time.Millisecond << min(attempt-1, 3)):
		return ctx.Err() == nil
	}
}

// forward returns true only when auto detection should try Chat Completions.
func (b *binding) forward(ctx context.Context, w *responseWriter, body []byte, headers http.Header, protocol, requestID string) bool {
	s := b.session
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
	req.Header.Set("X-Client-Request-Id", requestID)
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
		var certErr *tls.CertificateVerificationError
		if errors.As(err, &certErr) {
			http.Error(w, "model certificate verification failed", http.StatusBadGateway)
			return false
		}
		w.status, w.errorCode = http.StatusBadGateway, "upstream_unavailable"
		if errors.Is(err, context.DeadlineExceeded) {
			w.status, w.errorCode = http.StatusGatewayTimeout, "upstream_timeout"
		}
		return false
	}
	defer resp.Body.Close()
	w.upstreamStatus = resp.StatusCode
	w.upstreamID = upstreamRequestID(resp.Header, s)
	var failure struct {
		Error upstreamFailure
	}
	if resp.StatusCode != http.StatusOK {
		const limit = 32 << 10
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		truncated := len(data) > limit || readErr != nil
		data = data[:min(len(data), limit)]
		_ = json.Unmarshal(data, &failure)
		w.diagnostics = rejectionFields(data, truncated, failure.Error)
		if failure.Error.Message == "" {
			// Some providers use plain text or a top-level "detail" field.
			failure.Error.Message = string(data)
		}
		if s.auto && protocol == Responses && unsupportedEndpoint(resp.StatusCode, failure.Error.Code, failure.Error.Message) {
			w.status = resp.StatusCode
			w.errorCode = "unsupported_endpoint"
			return true
		}
	}
	for _, name := range []string{"X-Request-Id", "Retry-After"} {
		if v := resp.Header.Get(name); v != "" {
			w.Header().Set(name, v)
		}
	}
	if resp.StatusCode != http.StatusOK {
		w.status, w.errorCode = resp.StatusCode, upstreamErrorCode(failure.Error.Code, failure.Error.Type)
		feature := RejectedFeature(resp.StatusCode, failure.Error.Message, failure.Error.Code, failure.Error.Param)
		if feature != "" && w.errorCode != "context_length_exceeded" && (feature != "unsupported_responses" || protocol == Responses) {
			w.errorCode = feature
		}
		return false
	}
	var input io.Reader = resp.Body
	chat := protocol == ChatCompletions
	if !chat && (s.auto || w.stream) {
		// Codex's stream idle timeout only applies after we send headers.
		timer := time.AfterFunc(s.timeout, func() { _ = resp.Body.Close() })
		var isChat bool
		input, isChat = inspectResponse(resp.Body, w.stream)
		if !timer.Stop() {
			w.status, w.errorCode = http.StatusGatewayTimeout, "response_start_timeout"
			return false
		}
		if input == nil {
			w.status, w.errorCode = http.StatusBadGateway, "stream_interrupted"
			return false
		}
		chat = s.auto && isChat
	}
	if state := resp.Header.Get("X-Codex-Turn-State"); state != "" {
		w.Header().Set("X-Codex-Turn-State", state)
	}
	if chat {
		w.converted = true
		out := newChatOutput(w, w.stream)
		err = out.read(input)
		var providerErr *model.ProviderError
		if errors.As(err, &providerErr) && providerErr.Kind == model.ErrorOutputLimitExceeded {
			s.gateway.mu.Lock()
			b.outputLimit = err
			s.gateway.mu.Unlock()
			w.failed, w.errorCode = true, model.OutputLimitCode
			if w.stream {
				out.fail(w.errorCode, providerErr.Message)
			} else {
				w.writeError(http.StatusUnprocessableEntity, w.errorCode)
			}
			return false
		}
		if err == nil && protocol == ChatCompletions {
			s.chat.Store(true)
		}
	} else {
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		_, err = io.Copy(w, input)
		// Codex may close the stream immediately after the final event, while
		// the gateway is still reading the upstream connection.
		if w.terminal == "response.completed" && errors.Is(err, context.Canceled) {
			err = nil
		}
	}
	if err != nil || w.status == 0 {
		w.failed = true
		if w.status == 0 && errors.Is(err, io.ErrUnexpectedEOF) {
			w.status, w.errorCode = http.StatusBadGateway, "stream_interrupted"
		} else if w.status == 0 {
			http.Error(w, "invalid model response", http.StatusBadGateway)
		}
	}
	return false
}

// Match an explicit refusal of the feature. An HTTP status or the occurrence of
// a feature name in an unrelated error or request URL provides no such evidence.
func unsupportedFeature(feature string) *regexp.Regexp {
	const refusal = `(?:not supported|unsupported|not implemented|not allowed)`
	return regexp.MustCompile(`(?i)(?:\b(?:does not support|doesn't support|cannot accept|unsupported(?: (?:parameter|value|type|content type))?)[ :]+(?:the )?['"\x60]?` + feature + `(?:$|[\s'"\x60,:;!?)]|\.(?:\s|$))|` + feature + `['"\x60]? (?:is |are )?(?:currently )?` + refusal + `\b)`)
}

var desktopToolsRefused = unsupportedFeature(`\b(?:(?:custom |function )?tools?|tool calling|function calling)`)
var desktopImageRefused = unsupportedFeature(`\b(?:input[_ ]images?|image[_ ]inputs?|image_url|images?|vision)`)
var responsesRefused = unsupportedFeature(`(?:\bresponses (?:api|endpoint)|(?:/v1)?/responses)`)
var responsesRouteMissing = regexp.MustCompile(`(?i)(?:\bcannot post (?:/v1)?/responses\b|(?:/v1)?/responses['"]? (?:endpoint )?(?:not found|does not exist)|\bunknown (?:endpoint|route)[: ]+['"]?(?:post )?(?:/v1)?/responses\b)`)
var imageValueRejected = regexp.MustCompile(`(?i)\binvalid (?:value|content type)[: ]+['"\x60]input_image['"\x60]`)

func endpointRefused(code string) bool {
	switch strings.ToLower(code) {
	case "unsupported_endpoint", "unsupported_api", "endpoint_not_supported":
		return true
	}
	return false
}

// RejectedFeature preserves only a known capability error when the gateway
// redacts the provider body. Codex can also report these errors directly.
func RejectedFeature(status int, text, code, param string) string {
	switch status {
	case 0, 400, 404, 405, 415, 422, 501:
	default:
		return ""
	}
	if code == "unsupported_responses" || endpointRefused(code) || responsesRefused.MatchString(text) || responsesRouteMissing.MatchString(text) {
		return "unsupported_responses"
	}
	if status == 404 || status == 405 || status == 501 {
		return ""
	}
	if code == "unsupported_images" || desktopImageRefused.MatchString(text) || imageValueRejected.MatchString(text) || code == "invalid_image" || code == "invalid_image_format" || code == "unsupported_image_media_type" {
		return "unsupported_images"
	}
	if code == "unsupported_tools" || desktopToolsRefused.MatchString(text) || (param == "tools" && (code == "unsupported_parameter" || code == "unknown_parameter")) {
		return "unsupported_tools"
	}
	return ""
}

func upstreamErrorCode(code, kind string) string {
	for _, value := range []string{code, kind} {
		switch value {
		case "context_length_exceeded", "model_not_found", "invalid_request_error",
			"invalid_value", "missing_required_parameter", "unsupported_parameter",
			"unsupported_value", "invalid_tool_call", "invalid_function_parameters",
			"invalid_api_key", "rate_limit_exceeded", "insufficient_quota":
			return value
		}
	}
	return "upstream_error"
}

func (w *responseWriter) writeError(status int, code string) {
	// For HTTP 400 Codex may only pass the JSON body to turn/completed.
	w.errorCode = code
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":{"code":%q,"http_status":%d,"message":"model request failed"}}`, code, status)
}

// Hold only the bounded SSE startup events. A disconnect here can use the
// HTTP retry budget. Once output, a tool or an error starts, relay it verbatim.
func inspectResponse(body io.Reader, stream bool) (io.Reader, bool) {
	r := bufio.NewReaderSize(body, 64<<10)
	type header struct {
		Type    string
		Object  string
		Choices json.RawMessage
	}
	isChat := func(h header) bool {
		return h.Object == "chat.completion" || h.Object == "chat.completion.chunk" || len(h.Choices) > 0
	}
	if !stream {
		data, _ := r.Peek(r.Size())
		var h header
		return r, json.Unmarshal(data, &h) == nil && isChat(h)
	}
	var prefix bytes.Buffer
	var chat bool
	for prefix.Len() < r.Size() {
		line, err := r.ReadSlice('\n')
		prefix.Write(line)
		line = bytes.TrimSpace(line)
		if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			var h header
			if json.Unmarshal(data, &h) != nil {
				break
			}
			chat = isChat(h)
			if chat || (h.Type != "response.created" && h.Type != "response.in_progress") {
				break
			}
		} else if name, ok := bytes.CutPrefix(line, []byte("event:")); ok {
			if kind := string(bytes.TrimSpace(name)); kind != "response.created" && kind != "response.in_progress" {
				break
			}
		} else if len(line) != 0 && line[0] != ':' {
			break
		}
		if err != nil {
			if err == bufio.ErrBufferFull {
				break
			}
			return nil, false
		}
	}
	return io.MultiReader(&prefix, r), chat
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
	}
	if endpointRefused(code) {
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
