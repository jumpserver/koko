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

func TestGatewayCodexModel(t *testing.T) {
	const prefix = `{"input":{"model":"kael-agent","value":9007199254740993}, "model" : `
	const modelID = `vendor/model-"v2"`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != prefix+`"vendor/model-\"v2\""}` {
			t.Errorf("unexpected upstream body: %s", body)
		}
		_, _ = io.WriteString(w, `{"status":"completed"}`)
	}))
	defer upstream.Close()
	core, logs := observer.New(zap.InfoLevel)
	g, err := New(zap.New(core))
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	s, err := g.NewCodexSession(model.Config{BaseURL: upstream.URL, APIKey: "key", Model: modelID, APIType: Responses})
	if err != nil {
		t.Fatal(err)
	}
	release, err := s.Activate(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for input, want := range map[string]int{
		prefix + `"kael-agent"}`:                      http.StatusOK,
		`{"model":"vendor/model-\"v2\""}`:             http.StatusBadRequest,
		`{"model":"kael-agent","model":"kael-agent"}`: http.StatusBadRequest,
		`{"MODEL":"other","model":"kael-agent"}`:      http.StatusBadRequest,
		`{"input":{"model":"kael-agent"}}`:            http.StatusBadRequest,
	} {
		req := httptest.NewRequest(http.MethodPost, s.BaseURL()+"/responses", strings.NewReader(input))
		req.Header.Set("Authorization", "Bearer "+s.Token())
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)
		entries := logs.TakeAll()
		if w.Code != want || len(entries) != 1 || entries[0].ContextMap()["model"] != modelID {
			t.Errorf("incorrect status or logged model for %s: status %d", input, w.Code)
		}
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
	var clientID atomic.Value
	const upstreamID = "req_0123456789abcdef0123456789abcdef"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clientID.Store(r.Header.Get("X-Client-Request-Id"))
		w.Header().Set("X-Request-Id", upstreamID)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":"private-code","type":"invalid_request_error","param":"input[1].private","message":"invalid type for tool_call_id: private prompt"}}`)
	}))
	defer upstream.Close()
	core, logs := observer.New(zap.InfoLevel)
	s := gatewaySession(t, zap.New(core), model.Config{BaseURL: upstream.URL})
	release, err := s.ActivateWithRetries(t.Context(), 5, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	body := gatewayPost(t, s, http.StatusBadRequest)
	if logs.Len() != 1 || !strings.Contains(body, `"http_status":400`) {
		t.Fatal("expected one rejected request with its HTTP status")
	}
	fields := logs.All()[0].ContextMap()
	if clientID.Load() == "" || clientID.Load() != fields["request_id"] || fields["upstream_request_id"] != upstreamID {
		t.Fatal("missing upstream correlation id")
	}
	if fields["failure_stage"] != "upstream_http" || fields["upstream_status"] != int64(400) ||
		fields["error_format"] != "json_error" || fields["error_reason_hint"] != "invalid type" || fields["request_index"] != uint32(1) {
		t.Fatalf("missing failure details: %#v", fields)
	}
	if fields["error_code"] != "invalid_request_error" || fields["error_param"] != "input" || fields["error_hint"] != "tool_call_id" ||
		fields["request_bytes"] != int64(len(gatewayInput)) || fields["desktop_screens_before"] != int64(0) ||
		strings.Contains(fmt.Sprint(body, fields), "private") {
		t.Fatal("incorrect or unsafe upstream diagnostics")
	}
}

func TestGatewayEndpointRefusal(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"code":"endpoint_not_supported"}}`, http.StatusBadRequest)
	}))
	defer upstream.Close()
	for _, protocol := range []string{Responses, ChatCompletions} {
		s := gatewaySession(t, nil, model.Config{BaseURL: upstream.URL, APIType: protocol})
		release, err := s.Activate(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		body := gatewayPost(t, s, http.StatusBadRequest)
		release()
		if strings.Contains(body, `"code":"unsupported_responses"`) != (protocol == Responses) {
			t.Errorf("incorrect endpoint diagnostic for %s: %s", protocol, body)
		}
	}
}

func TestGatewayStreamDiagnostics(t *testing.T) {
	const event = `data: {"type":"response.failed","response":{"error":{"code":"invalid_value","param":"input[3].output[1].image_url","message":"private content"}}}` + "\n\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-Id", "private-header")
		_, _ = io.WriteString(w, event)
	}))
	defer upstream.Close()
	core, logs := observer.New(zap.InfoLevel)
	s := gatewaySession(t, zap.New(core), model.Config{BaseURL: upstream.URL, APIType: Responses})
	release, err := s.ActivateWithRetries(t.Context(), 5, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if gatewayPost(t, s, http.StatusOK) != event || logs.Len() != 1 {
		t.Fatal("diagnostics altered or replayed the response")
	}
	fields := logs.All()[0].ContextMap()
	if fields["stream_error_code"] != "invalid_value" || fields["error_param"] != "input[3].output[1].image_url" ||
		fields["failure_stage"] != "stream" || strings.Contains(fmt.Sprint(fields), "private") {
		t.Fatal("incorrect or unsafe stream diagnostics")
	}
}

func TestDesktopScreens(t *testing.T) {
	const old = `{"type":"input_image","image_url":"data:image/png;base64,AA=="}`
	const latest = `{"type":"input_image","image_url":"data:image/jpeg;base64,AQ=="}`
	const expired = `{"type":"input_text","text":"This screenshot expired."}`
	const body = `{"model":"m","extra":9007199254740993,"input":[
		{"role":"user","content":[` + old + `]},
		{"type":"function_call","call_id":"a","name":"kael_desktop_read_screen"},
		{"type":"function_call_output","call_id":"a","extra":true,"output":[{"type":"input_text","text":"frame 1"},` + old + `]},
		{"type":"function_call","call_id":"b","name":"kael_desktop_act"},
		{"type":"function_call_output","call_id":"b","output":[{"type":"input_text","text":"frame 2"},` + latest + `]},
		{"type":"function_call","call_id":"c","name":"other"},
		{"type":"function_call_output","call_id":"c","output":[{"type":"input_text","text":"other"},` + old + `]}
	]}`
	want := strings.Replace(body, `"frame 1"},`+old, `"frame 1"},`+expired, 1)
	read := func(input string) ([]byte, desktopHistory) {
		return readModelRequest(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(input)), true)
	}
	got, history := read(body)
	if history != (desktopHistory{screens: 2, sent: 1, items: 7, outputs: 3, lastTool: "other"}) || string(got) != want {
		t.Fatalf("unexpected compacted history: %s", got)
	}
	const next = `{"type":"message","role":"user","content":[` + old + `]}`
	followup := strings.TrimSuffix(want, "]}") + "," + next + "]}"
	if got, history := read(followup); history.sent != 0 || string(got) != strings.Replace(followup, latest, expired, 1) {
		t.Errorf("stale desktop image or missing receipt on follow-up: %s", got)
	}
	const action = `{"type":"function_call","call_id":"b"`
	withTurn := func(s string) string { return strings.Replace(s, action, next+","+action, 1) }
	if got, history := read(withTurn(body)); history.sent != 1 || string(got) != withTurn(want) {
		t.Errorf("current turn screenshot changed: %s", got)
	}
	for _, input := range []string{
		want,
		strings.Replace(body, `"input":`, `"previous_response_id":"r","input":`, 1),
		strings.TrimSuffix(body, "}") + `,"conversation":"thread"}`,
		strings.Replace(body, `"call_id":"b"`, `"call_id":"a"`, 1),
		strings.Replace(body, `"call_id":"a"`, `"call_id":"missing"`, 1),
	} {
		if got, _ := read(input); string(got) != input {
			t.Fatalf("changed partial or single-frame history: %s", got)
		}
	}
}

func TestGatewayDesktopRequestLimit(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || strings.Count(string(body), "input_image") != 1 || strings.Count(string(body), "This screenshot expired.") != 20 ||
			!strings.Contains(string(body), "data:image/png;base64,AQ==") {
			t.Error("expected only the latest desktop image and the earlier receipts")
		}
		_, _ = io.WriteString(w, `{"status":"completed"}`)
	}))
	defer upstream.Close()
	s := gatewaySession(t, nil, model.Config{BaseURL: upstream.URL, APIType: Responses})
	release, err := s.Activate(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	const frame = `{"type":"function_call","call_id":"%[1]d","name":"kael_desktop_read_screen"},{"type":"function_call_output","call_id":"%[1]d","output":[{"type":"input_text","text":"frame"},{"type":"input_image","image_url":"data:image/png;base64,`
	block := strings.Repeat("A", 1<<20)
	for _, tc := range []struct {
		frames, padding int
		chunked         bool
		want            int
	}{
		{21, 0, false, 200}, {21, 0, true, 200},
		{0, 16, true, 413}, {1, 16, false, 413}, {2, 16, true, 413},
	} {
		parts := []string{`{"model":"m","input":[`}
		for i := range tc.frames {
			data, end := block, `"}]},`
			if i == tc.frames-1 {
				data, end = "AQ==", `"}]}`
			}
			parts = append(parts, fmt.Sprintf(frame, i), data, end)
		}
		parts = append(parts, `],"extra":"`)
		for range tc.padding {
			parts = append(parts, block)
		}
		var readers []io.Reader
		var size int64
		for _, chunk := range append(parts, `"}`) {
			readers = append(readers, strings.NewReader(chunk))
			size += int64(len(chunk))
		}
		req := httptest.NewRequest(http.MethodPost, s.BaseURL()+"/responses", io.MultiReader(readers...))
		if !tc.chunked {
			req.ContentLength = size
		}
		req.Header.Set("Authorization", "Bearer "+s.Token())
		w := httptest.NewRecorder()
		s.gateway.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Errorf("%d frames, %d MiB padding, chunked=%t: status %d, want %d", tc.frames, tc.padding, tc.chunked, w.Code, tc.want)
		}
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
		{"", "compatible", "/v1", false},
		{"", "compatible", "/v1/chat/completions/", true},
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
