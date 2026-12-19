package modelgateway

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jumpserver/koko/internal/kael/domain"
	"github.com/jumpserver/koko/internal/kael/model"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const gatewayInput = `{"model":"m", "input":"private prompt","stream":true}`

func gatewaySession(t *testing.T, logger *zap.Logger, cfg model.Config) *Session {
	t.Helper()
	g, err := New(logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	cfg.APIKey, cfg.Model = "upstream-key", "m"
	s, err := g.NewSession(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func gatewayPost(t *testing.T, s *Session, want int) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, s.BaseURL()+"/responses", strings.NewReader(gatewayInput))
	req.Header.Set("Authorization", "Bearer "+s.Token())
	w := httptest.NewRecorder()
	s.gateway.ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("status=%d want=%d", w.Code, want)
	}
	return w.Body.String()
}

func TestGatewayResponses(t *testing.T) {
	const endpoint = "http://127.0.0.1:1/provider/v1"
	const output = `data: {"type":"response.completed","response":{"output_text":"private reply","usage":{"input_tokens":7,"output_tokens":2}}}` + "\n\n"
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != gatewayInput || r.RequestURI != endpoint+"/responses" || r.Header.Get("Authorization") != "Bearer upstream-key" {
			t.Error("unexpected upstream request")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, output)
	}))
	defer proxy.Close()
	core, logs := observer.New(zap.InfoLevel)
	s := gatewaySession(t, zap.New(core), model.Config{BaseURL: endpoint, Proxy: proxy.URL})
	gatewayPost(t, s, http.StatusUnauthorized)
	release, err := s.Activate(t.Context(), zap.String("run_id", "r"))
	if err != nil {
		t.Fatal(err)
	}
	if gatewayPost(t, s, http.StatusOK) != output {
		t.Error("Responses stream changed")
	}
	release()
	gatewayPost(t, s, http.StatusUnauthorized)
	entries := logs.All()
	if len(entries) != 1 {
		t.Fatalf("got %d model request logs", len(entries))
	}
	fields := entries[0].ContextMap()
	if fields["run_id"] != "r" || fields["success"] != true || fields["stream_event"] != "response.completed" || fields["input_tokens"] != int64(7) || fields["output_tokens"] != int64(2) {
		t.Error("incorrect model request metadata")
	}
	logged := fmt.Sprint(entries[0].Message, fields)
	if strings.Contains(logged, s.Token()) || strings.Contains(logged, "upstream-key") || strings.Contains(logged, "private") {
		t.Error("credential or content logged")
	}
}

func TestGatewayConcurrentStreams(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"x\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()
	s := gatewaySession(t, nil, model.Config{BaseURL: upstream.URL})
	release, err := s.Activate(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	client := http.Client{Timeout: 5 * time.Second}
	// Keep the first eight responses open while starting the ninth.
	for i := range 9 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.BaseURL()+"/responses", strings.NewReader(gatewayInput))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+s.Token())
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("stream %d: status %d", i+1, resp.StatusCode)
		}
	}
}

func TestGatewayReleaseAfterFlush(t *testing.T) {
	for event, success := range map[string]bool{"response.completed": true, "response.output_item.added": false} {
		t.Run(event, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, "data: {\"type\":%q}\n\n", event)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer upstream.Close()
			core, logs := observer.New(zap.InfoLevel)
			s := gatewaySession(t, zap.New(core), model.Config{BaseURL: upstream.URL})
			release, err := s.Activate(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.BaseURL()+"/responses", strings.NewReader(gatewayInput))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+s.Token())
			client := http.Client{Timeout: 3 * time.Second}
			resp, err := client.Do(req)
			release()
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if _, err = io.Copy(io.Discard, resp.Body); err != nil || logs.Len() != 1 || logs.All()[0].ContextMap()["success"] != success {
				t.Fatalf("unexpected outcome after %s: %v", event, err)
			}
		})
	}
}

func TestGatewayStreamStartTimeout(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data: {\"type\":\"response.created\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()
	s := gatewaySession(t, nil, model.Config{BaseURL: upstream.URL})
	s.timeout = 50 * time.Millisecond
	release, err := s.Activate(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if !strings.Contains(gatewayPost(t, s, http.StatusGatewayTimeout), "response_start_timeout") {
		t.Fatal("expected a retryable failure before the first output")
	}
}

func TestGatewayCancelRetry(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer upstream.Close()
	s := gatewaySession(t, nil, model.Config{BaseURL: upstream.URL})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release, err := s.ActivateWithRetries(ctx, 5, func(int, int, int) error {
		cancel()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	gatewayPost(t, s, http.StatusServiceUnavailable)
	if ctx.Err() == nil || requests.Load() != 1 {
		t.Fatal("cancelled retry reached the upstream")
	}
}

func TestGatewayChatOutputLimit(t *testing.T) {
	oversized := strings.Repeat("a", domain.MaxMessageBytes+1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") == "text/event-stream" {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", oversized)
			return
		}
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q},"finish_reason":"stop"}]}`, oversized)
	}))
	defer upstream.Close()
	s := gatewaySession(t, nil, model.Config{BaseURL: upstream.URL, APIType: ChatCompletions})
	for _, stream := range []bool{true, false} {
		release, err := s.ActivateWithRetries(t.Context(), 5, func(int, int, int) error {
			t.Fatal("output limit triggered a retry")
			return nil
		})
		if err != nil || s.OutputLimitError() != nil {
			t.Fatalf("unexpected new turn error: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, s.BaseURL()+"/responses", strings.NewReader(fmt.Sprintf(`{"model":"m","input":"hello","stream":%t}`, stream)))
		req.Header.Set("Authorization", "Bearer "+s.Token())
		w := httptest.NewRecorder()
		s.gateway.ServeHTTP(w, req)
		body := w.Body.String()
		if s.OutputLimitError() == nil || !strings.Contains(body, model.OutputLimitCode) ||
			stream && (w.Code != http.StatusOK || !strings.Contains(body, "event: response.failed")) ||
			!stream && w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("missing output limit failure: stream=%t status=%d", stream, w.Code)
		}
		release()
	}
}

func TestGatewayRejectedRequest(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":"private-code","type":"invalid_request_error","param":"input[1].private","message":"invalid tool_call_id: private prompt"}}`)
	}))
	defer upstream.Close()
	core, logs := observer.New(zap.InfoLevel)
	s := gatewaySession(t, zap.New(core), model.Config{BaseURL: upstream.URL})
	release, err := s.Activate(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	body := gatewayPost(t, s, http.StatusBadRequest)
	if logs.Len() != 1 || !strings.Contains(body, `"http_status":400`) {
		t.Fatal("expected one rejected request with its HTTP status")
	}
	fields := logs.All()[0].ContextMap()
	if fields["error_code"] != "invalid_request_error" || fields["error_param"] != "input" || fields["error_hint"] != "tool_call_id" ||
		strings.Contains(fmt.Sprint(body, fields), "private") {
		t.Fatal("incorrect or unsafe upstream diagnostics")
	}
}

func TestGatewayTLSVerification(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	for _, cfg := range []model.Config{
		{BaseURL: server.URL},
		{BaseURL: "http://127.0.0.1:1/v1", Proxy: server.URL},
	} {
		for ignore, status := range map[bool]int{false: http.StatusBadGateway, true: http.StatusOK} {
			cfg.IgnoreVerifyCerts = ignore
			s := gatewaySession(t, nil, cfg)
			release, err := s.Activate(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			gatewayPost(t, s, status)
			release()
		}
	}
}

func TestModelEndpointSelection(t *testing.T) {
	g := &Gateway{}
	for _, tc := range []struct {
		mode, provider, path string
		chat                 bool
	}{
		{Auto, "compatible", "/v1", false},
		{Auto, "deepseek", "/v1", false},
		{Auto, "chat_completions", "/v1", true},
		{Auto, "compatible", "/v1/chat/completions", true},
		{Responses, "chat_completions", "/v1/chat/completions", false},
		{ChatCompletions, "compatible", "/v1/responses", true},
	} {
		s, err := g.NewSession(model.Config{APIType: tc.mode, Provider: tc.provider, BaseURL: "https://provider.test" + tc.path, Model: "m", APIKey: "key"})
		if err != nil || s.base != "https://provider.test/v1" || s.chat.Load() != tc.chat {
			t.Fatalf("unexpected endpoint for %v: %v", tc, err)
		}
	}
}

func TestInvalidModelSettings(t *testing.T) {
	for _, cfg := range []model.Config{
		{BaseURL: "https://key@provider.test/v1"},
		{BaseURL: "https://provider.test", APIType: "other"},
		{BaseURL: "https://provider.test", Proxy: "http://proxy:65536"},
		{BaseURL: "https://provider.test", Proxy: "http://proxy/path"},
		{BaseURL: "https://provider.test", Proxy: "http://user@proxy"},
	} {
		cfg.Model, cfg.APIKey = "m", "key"
		if _, err := (&Gateway{}).NewSession(cfg); err == nil {
			t.Fatal("accepted invalid model settings")
		}
	}
}

func TestAutoFallback(t *testing.T) {
	for _, tc := range []struct {
		status        int
		code, message string
		retry         bool
	}{
		{400, "unsupported_endpoint", "", true},
		{404, "", "This model does not support /responses", true},
		{405, "", "", true}, {501, "", "", true},
		{400, "invalid_request", "", false}, {401, "", "", false}, {403, "", "", false},
		{404, "model_not_found", "", false}, {404, "", "Model not found", false},
		{404, "previous_response_not_found", "", false}, {429, "", "", false}, {503, "", "", false},
	} {
		if unsupportedEndpoint(tc.status, tc.code, tc.message) != tc.retry {
			t.Fatalf("unexpected fallback decision for %v", tc)
		}
	}
}

func TestAutoChatReplyOnResponsesEndpoint(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			t.Error("unexpected second endpoint")
		}
		_, _ = io.WriteString(w, ": ping\n\ndata: "+`{"object":"chat.completion.chunk","choices":[{"delta":{"content":"hello"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer upstream.Close()
	s := gatewaySession(t, nil, model.Config{BaseURL: upstream.URL})
	release, err := s.Activate(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	body := gatewayPost(t, s, http.StatusOK)
	if !strings.Contains(body, "event: response.completed") || !strings.Contains(body, `"delta":"hello"`) {
		t.Fatal("failed to normalize Chat stream")
	}
}
