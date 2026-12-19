package modelgateway

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestChatToolStream(t *testing.T) {
	stream := `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"first","arguments":"{"}},{"index":1,"id":"b","function":{"name":"second","arguments":"{}"}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}

data: {"choices":[],"usage":{"prompt_tokens":4,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":2},"completion_tokens_details":{"reasoning_tokens":1}}}

`
	w := httptest.NewRecorder()
	if err := newChatOutput(w, true).read(strings.NewReader(stream)); err == nil || strings.Contains(w.Body.String(), "response.output_item.done") {
		t.Fatal("dispatched a truncated tool stream")
	}
	w = httptest.NewRecorder()
	if err := newChatOutput(w, true).read(strings.NewReader(stream + "data: [DONE]\n\n")); err != nil {
		t.Fatal(err)
	}
	_, final, _ := strings.Cut(w.Body.String(), "event: response.completed")
	for _, want := range []string{`"arguments":"{}","call_id":"a"`, `"call_id":"b"`, `"cached_tokens":2`, `"reasoning_tokens":1`, `"total_tokens":7`} {
		if !strings.Contains(final, want) {
			t.Fatalf("missing %s in %s", want, final)
		}
	}
}

func TestChatResponseStatus(t *testing.T) {
	for reason, status := range map[string]string{"stop": "completed", "length": "incomplete", "content_filter": "incomplete"} {
		w := httptest.NewRecorder()
		body := `{"choices":[{"message":{"content":"OK"},"finish_reason":"` + reason + `"}]}`
		if err := newChatOutput(w, false).read(strings.NewReader(body)); err != nil || !strings.Contains(w.Body.String(), `"status":"`+status+`"`) || !strings.Contains(w.Body.String(), `"text":"OK"`) {
			t.Fatalf("%s: %v, %s", reason, err, w.Body.String())
		}
	}
}
