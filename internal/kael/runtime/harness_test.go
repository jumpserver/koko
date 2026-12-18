package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jumpserver/koko/internal/kael/domain"
	"github.com/jumpserver/koko/internal/kael/model"
	"github.com/jumpserver/koko/internal/kael/modelgateway"
)

func TestCompatibleCodexVersion(t *testing.T) {
	tests := map[string]bool{
		"codex-cli 0.144.4":   false,
		"codex-cli 0.153.1":   false,
		"codex-cli 0.153.2":   true,
		"codex-cli 0.153.999": true,
		"codex-cli 0.154.0":   true,
		"codex-cli 1.0.0":     true,
		"codex-cli 0.153":     false,
		"codex-cli 0.153.dev": false,
		"codex 0.153.2":       false,
	}
	for output, want := range tests {
		t.Run(output, func(t *testing.T) {
			if got := compatibleCodexVersion(output); got != want {
				t.Fatalf("compatibleCodexVersion(%q) = %t, want %t", output, got, want)
			}
		})
	}
}

func codexBinary(t *testing.T) string {
	t.Helper()
	binary := os.Getenv("KAEL_TEST_CODEX")
	if binary == "" {
		t.Skip("set KAEL_TEST_CODEX to a compatible Codex binary for the protocol integration test")
	}
	return binary
}

func fixtureHarness(t *testing.T, ctx context.Context, binary, upstream, apiType string) *Harness {
	t.Helper()
	gateway, err := modelgateway.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gateway.Close)
	harness, err := NewHarness(ctx, binary, t.TempDir(), func(context.Context) (model.Config, error) {
		return model.Config{Provider: "openai", Model: "gpt-5.4", APIKey: "fixture-key", BaseURL: upstream + "/v1", APIType: apiType}, nil
	}, gateway)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(harness.Close)
	return harness
}

// Runs an actual compatible Codex executable against a local Responses fixture.
// No real model request or external API credential is used.
func TestCodexAppServerIntegration(t *testing.T) {
	binary := codexBinary(t)
	var mu sync.Mutex
	requests := 0
	failedFollowups := 0
	const tail = "脚本结尾"
	script := strings.Repeat("#", 100*1024-len(tail)) + tail
	var firstInput []any
	var firstInstructions any
	releaseCancelledRequest := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || !strings.HasSuffix(r.URL.Path, "/responses") {
			t.Errorf("unexpected provider route: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer fixture-key" {
			t.Error("missing configured provider authentication")
		}
		var body map[string]any
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("invalid model request")
			w.WriteHeader(400)
			return
		}
		for _, raw := range body["tools"].([]any) {
			tool := raw.(map[string]any)
			name, _ := tool["name"].(string)
			if name != "kael_inspect" && name != "update_plan" && name != "request_user_input" && name != "skills" {
				t.Errorf("unexpected environment tool: %v", tool["name"])
			}
		}
		encodedInput, _ := json.Marshal(body["input"])
		if strings.Contains(string(encodedInput), "cancel fixture") {
			select {
			case <-r.Context().Done():
			case <-releaseCancelledRequest:
			}
			return
		}
		mu.Lock()
		if requests == 1 && failedFollowups < 2 {
			failedFollowups++
			attempt := failedFollowups
			mu.Unlock()
			if attempt == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
			} else {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\"}\n\n")
			}
			return
		}
		requests++
		n := requests
		currentInput := body["input"].([]any)
		if n == 1 {
			firstInput, firstInstructions = currentInput, body["instructions"]
			if !strings.Contains(string(encodedInput), script) {
				t.Error("model request did not include the complete 100 KiB attachment")
			}
		}
		if n == 3 && (len(currentInput) < len(firstInput) || !reflect.DeepEqual(firstInput, currentInput[:len(firstInput)]) || !reflect.DeepEqual(firstInstructions, body["instructions"])) {
			t.Error("switching response language changed the existing model request prefix")
		}
		mu.Unlock()
		expectedLanguage := "Simplified Chinese"
		if n > 2 {
			expectedLanguage = "Traditional Chinese"
		}
		preference := strings.LastIndex(string(encodedInput), "Luna response language: ")
		if preference < 0 || !strings.HasPrefix(string(encodedInput)[preference:], "Luna response language: "+expectedLanguage) {
			t.Errorf("model request is missing the current response language: %s", expectedLanguage)
		}
		if n%2 == 0 && !strings.Contains(string(encodedInput), "healthy") {
			t.Error("tool receipt was not returned to the model")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		emit := func(kind string, value map[string]any) {
			value["type"] = kind
			raw, _ := json.Marshal(value)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, raw)
			w.(http.Flusher).Flush()
		}
		responseID := fmt.Sprintf("resp_%d", n)
		base := map[string]any{"id": responseID, "object": "response", "created_at": 1, "status": "in_progress", "model": "gpt-5.4", "output": []any{}}
		emit("response.created", map[string]any{"response": base})
		var item map[string]any
		if n%2 == 1 {
			item = map[string]any{"id": fmt.Sprintf("fc_%d", n), "type": "function_call", "name": "kael_inspect", "call_id": fmt.Sprintf("call_%d", n), "arguments": "{}", "status": "completed"}
			emit("response.output_item.added", map[string]any{"output_index": 0, "item": item})
			emit("response.output_item.done", map[string]any{"output_index": 0, "item": item})
		} else {
			item = map[string]any{"id": fmt.Sprintf("msg_%d", n), "type": "message", "role": "assistant", "phase": "final_answer", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": "Verified healthy.", "annotations": []any{}}}}
			emit("response.output_item.added", map[string]any{"output_index": 0, "item": map[string]any{"id": item["id"], "type": "message", "role": "assistant", "status": "in_progress", "content": []any{}}})
			emit("response.output_text.delta", map[string]any{"item_id": item["id"], "output_index": 0, "content_index": 0, "delta": "Verified healthy."})
			emit("response.output_item.done", map[string]any{"output_index": 0, "item": item})
		}
		base["status"] = "completed"
		base["output"] = []any{item}
		base["usage"] = map[string]any{"input_tokens": 10, "output_tokens": 2, "total_tokens": 12, "input_tokens_details": map[string]any{"cached_tokens": 0}, "output_tokens_details": map[string]any{"reasoning_tokens": 0}}
		emit("response.completed", map[string]any{"response": base})
	}))
	defer server.Close()
	defer close(releaseCancelledRequest)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	harness := fixtureHarness(t, ctx, binary, server.URL, "responses")
	input := Input{Run: domain.Run{SubjectID: "user", OrganizationID: "org", ConversationID: "conversation", PanelSessionID: "panel"}, OutputMessageID: "out-1", Messages: []domain.Message{{ID: "in-1", Role: "user", Content: "Inspect the service and verify health."}}, Registrations: []domain.Registration{{ID: "registration", Name: "inspect", InputSchema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`), AnnotationsJSON: json.RawMessage(`{"readOnlyHint":true}`)}}}
	input.Messages[0].Parts = json.RawMessage(`[{"type":"text","text":"Inspect the service and verify health."},{"type":"artifact","artifact_id":"script"}]`)
	input.Artifacts = map[string][]model.ContentPart{"script": {{Type: "text", Text: script}}}
	calls := 0
	input.Context = &domain.ContextSnapshot{Data: json.RawMessage(`{"response_language":"zh"}`)}
	output := ""
	callbacks := Callbacks{ModelStarted: func(int, model.Info) error { return nil }, ModelCompleted: func(int, model.Result, time.Duration) error { return nil }, MessageDelta: func(text string) error { output += text; return nil }, CallTool: func(_ context.Context, reg domain.Registration, args json.RawMessage, _ int64) (ToolObservation, error) {
		calls++
		if reg.ID != "registration" || string(args) != "{}" {
			t.Error("lost tool binding")
		}
		return ToolObservation{Status: "success", Result: json.RawMessage(`{"healthy":true}`)}, nil
	}}
	result, err := harness.Execute(ctx, input, callbacks)
	if err != nil {
		t.Fatalf("first turn: %v (model requests=%d)", err, requests)
	}
	if result.Answer != "Verified healthy." || output != result.Answer || calls != 1 || result.Usage.InputTokens != 20 {
		t.Fatalf("unexpected turn: %+v, output=%q calls=%d", result, output, calls)
	}
	key := digest([]string{"user", "org", "conversation", "panel"})
	firstThread := harness.sessions[key].thread
	input.Messages = append(input.Messages, domain.Message{ID: "out-1", Role: "assistant", Content: result.Answer}, domain.Message{ID: "in-2", Role: "user", Content: "Verify again."})
	input.OutputMessageID = "out-2"
	input.Context = &domain.ContextSnapshot{Data: json.RawMessage(`{"response_language":"zh_hant"}`)}
	output = ""
	result, err = harness.Execute(ctx, input, callbacks)
	if err != nil {
		t.Fatalf("second turn: %v", err)
	}
	if calls != 2 || harness.sessions[key].thread != firstThread || result.Usage.InputTokens != 20 {
		t.Fatalf("continuation or incremental usage failed: calls=%d usage=%+v", calls, result.Usage)
	}
	input.Messages = append(input.Messages, domain.Message{ID: "out-2", Role: "assistant", Content: result.Answer}, domain.Message{ID: "in-3", Role: "user", Content: "Inspect using the refreshed capability."})
	input.OutputMessageID = "out-3"
	input.Registrations[0].DefinitionVersion = "2"
	result, err = harness.Execute(ctx, input, callbacks)
	if err != nil {
		t.Fatalf("registry refresh: %v", err)
	}
	if harness.sessions[key].thread == firstThread {
		t.Fatal("changed registration reused an old tool snapshot")
	}
	input.Messages = append(input.Messages, domain.Message{ID: "out-3", Role: "assistant", Content: result.Answer}, domain.Message{ID: "in-4", Role: "user", Content: "cancel fixture"})
	input.OutputMessageID = "out-4"
	cancelCtx, cancelTurn := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancelTurn()
	_, err = harness.Execute(cancelCtx, input, callbacks)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("actual process cancellation: %v", err)
	}
	if len(harness.sessions) != 0 {
		t.Fatal("cancelled Codex session retained for reuse")
	}

}

func TestCodexAutoChatCompletions(t *testing.T) {
	binary := codexBinary(t)
	var probes, requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/responses" {
			probes.Add(1)
			http.NotFound(w, r)
			return
		}
		var body struct {
			Stream   bool
			Tools    json.RawMessage
			Messages []struct {
				Role       string
				ToolCallID string `json:"tool_call_id"`
				Content    json.RawMessage
			}
		}
		if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&body) != nil || !body.Stream || len(body.Messages) == 0 {
			t.Error("invalid Chat Completions request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if requests.Add(1) == 1 {
			if !strings.Contains(string(body.Tools), `"kael_inspect"`) {
				t.Error("missing registered tool")
			}
			fmt.Fprint(w, `data: {"id":"chatcmpl-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"kael_inspect","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n")
		} else {
			last := body.Messages[len(body.Messages)-1]
			if last.Role != "tool" || last.ToolCallID != "call_1" || !strings.Contains(string(last.Content), "healthy") {
				t.Error("missing Chat Completions tool result")
			}
			fmt.Fprint(w, `data: {"id":"chatcmpl-2","choices":[{"index":0,"delta":{"content":"Verified."},"finish_reason":"stop"}]}`+"\n\n")
		}
		fmt.Fprint(w, `data: {"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`+"\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	harness := fixtureHarness(t, ctx, binary, server.URL, "auto")
	input := Input{
		Messages:      []domain.Message{{ID: "input", Role: "user", Content: "Inspect the service."}},
		Registrations: []domain.Registration{{ID: "reg", Name: "inspect", InputSchema: json.RawMessage(`{"type":"object","properties":{}}`)}},
	}
	result, err := harness.Execute(ctx, input, callbacksFor(func(context.Context, domain.Registration, json.RawMessage, int64) (ToolObservation, error) {
		return ToolObservation{Status: "success", Result: json.RawMessage(`{"healthy":true}`)}, nil
	}))
	if err != nil || probes.Load() != 1 || requests.Load() != 2 || result.Answer != "Verified." || result.Usage.InputTokens != 20 {
		t.Fatalf("probes=%d requests=%d result=%+v err=%v", probes.Load(), requests.Load(), result, err)
	}
}

func TestCodexChatOutputLimit(t *testing.T) {
	binary := codexBinary(t)
	var requests atomic.Int32
	prefix := strings.Repeat("a", domain.MaxMessageBytes-1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", prefix+"中")
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	harness := fixtureHarness(t, ctx, binary, server.URL, modelgateway.ChatCompletions)
	input := Input{Messages: []domain.Message{{ID: "input", Role: "user", Content: "hello"}}}
	result, err := harness.Execute(ctx, input, callbacksFor(func(context.Context, domain.Registration, json.RawMessage, int64) (ToolObservation, error) {
		t.Fatal("unexpected tool execution")
		return ToolObservation{}, nil
	}))
	var providerErr *model.ProviderError
	if !errors.As(err, &providerErr) || providerErr.Kind != model.ErrorOutputLimitExceeded || requests.Load() != 1 || result.Answer != prefix {
		t.Fatalf("requests=%d answer bytes=%d error=%v", requests.Load(), len(result.Answer), err)
	}
}

func TestCodexModelFailureRetries(t *testing.T) {
	binary := codexBinary(t)
	for _, tc := range []struct {
		name             string
		status, requests int
	}{
		{"persistent 503", http.StatusServiceUnavailable, 1 + modelRequestMaxRetries},
		{"rejected request", http.StatusBadRequest, 1},
		{"rate limited", http.StatusTooManyRequests, 1},
		{"interrupted after output", http.StatusOK, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/responses") {
					http.NotFound(w, r)
					return
				}
				requests.Add(1)
				if tc.status != http.StatusOK {
					http.Error(w, "private provider response", tc.status)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\n")
				fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n")
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			harness := fixtureHarness(t, ctx, binary, server.URL, "auto")
			input := Input{Messages: []domain.Message{{ID: "input", Role: "user", Content: "hello"}}}
			callbacks := callbacksFor(func(context.Context, domain.Registration, json.RawMessage, int64) (ToolObservation, error) {
				t.Fatal("unexpected tool execution")
				return ToolObservation{}, nil
			})
			var progress atomic.Int32
			callbacks.ModelRetrying = func(attempt, maxRetries, status int) error {
				if attempt != int(progress.Add(1)) || maxRetries != 5 || status != tc.status {
					t.Errorf("unexpected retry %d/%d, status %d", attempt, maxRetries, status)
				}
				return nil
			}
			_, err := harness.Execute(ctx, input, callbacks)
			if int(progress.Load()) != tc.requests-1 {
				t.Fatalf("expected %d retries, got %d", tc.requests-1, progress.Load())
			}
			var providerErr *model.ProviderError
			if !errors.As(err, &providerErr) || int(requests.Load()) != tc.requests || strings.Contains(err.Error(), "private provider response") {
				t.Fatalf("requests=%d want=%d, error=%v", requests.Load(), tc.requests, err)
			}
			if tc.status != http.StatusOK && providerErr.Status != tc.status {
				t.Fatalf("missing upstream HTTP status in %v", err)
			}
			if tc.status == http.StatusBadRequest && providerErr.Kind != model.ErrorInvalidRequest {
				t.Fatalf("unexpected provider error kind %s", providerErr.Kind)
			}
		})
	}
}
