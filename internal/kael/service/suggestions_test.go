package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jumpserver/koko/internal/kael/domain"
	"github.com/jumpserver/koko/internal/kael/model"
	"github.com/jumpserver/koko/internal/kael/ports"
	"github.com/jumpserver/koko/internal/kael/store"
)

func TestCommandSuggestions(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer test" || body["model"] != "fast" || body["max_output_tokens"] != float64(512) || body["tools"] != nil {
			t.Error("unexpected provider request")
		}
		if _, err := w.Write([]byte(`{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"[{\"command\":\"pwd\",\"description\":\"Current directory\",\"risk\":\"low\"}]"}]}]}`)); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	svc := Service{store: store.NewMemory(), suggestionModel: "fast",
		modelConfig: func(ctx context.Context) (model.Config, error) {
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) > 8*time.Second {
				t.Fatal("missing deadline")
			}
			return model.Config{BaseURL: server.URL + "/v1", APIKey: "test", Model: "default"}, nil
		},
		commandRisks: func(ctx context.Context, p domain.Principal, id string, commands []string) ([]string, error) {
			return []string{"high"}, nil
		},
	}
	p := domain.Principal{SubjectID: "u", OrganizationID: "o"}
	input := SuggestionRequest{Environment: "Linux", Question: "Where am I? token=secret", SessionID: uuid.NewString()}
	rows, err := svc.CommandSuggestions(context.Background(), p, input)
	if err != nil || len(rows) != 1 || rows[0].Risk != "high" {
		t.Fatalf("unexpected suggestions: %v %v", rows, err)
	}
	err = svc.store.View(context.Background(), func(tx ports.Tx) error {
		records, _, err := tx.ListAudit("o", 0, 10)
		if len(records) != 1 || !strings.Contains(string(records[0].Summary), "Where am I?") || strings.Contains(string(records[0].Summary), "secret") {
			t.Error("expected sanitized question in audit")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestParseSuggestionsRejectsUnusableOutput(t *testing.T) {
	for _, text := range []string{`null`, `{}`, `[{"command":"pwd\n","description":"current directory","risk":"low"}]`, `[{"command":"pwd\u001b","description":"directory","risk":"low"}]`, `[{"command":"pwd"}]`} {
		data, err := json.Marshal(map[string]any{"status": "completed", "output": []any{map[string]any{"type": "message", "content": []any{map[string]string{"type": "output_text", "text": text}}}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parseSuggestions(data, "linux"); err == nil {
			t.Errorf("accepted invalid output %s", text)
		}
	}
}
