package storage

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

func TestBulkSaveEs(t *testing.T) {
	var bulkRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		if r.Method == http.MethodGet && r.URL.Path == "/" {
			_, _ = w.Write([]byte(`{"version":{"number":"7.17.10"}}`))
			return
		}
		bulkRequests.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/commands/_doc/_bulk" {
			t.Errorf("unexpected bulk request: %s %s", r.Method, r.URL.Path)
		}
		decoder := json.NewDecoder(r.Body)
		var action map[string]json.RawMessage
		if err := decoder.Decode(&action); err != nil || action["index"] == nil {
			t.Errorf("unexpected bulk action: %v, error: %v", action, err)
		}
		var command model.Command
		if err := decoder.Decode(&command); err != nil || command.Input != "whoami" {
			t.Errorf("unexpected command: %q, error: %v", command.Input, err)
		}
		_, _ = w.Write([]byte(`{"errors":false,"items":[{"index":{"status":201}}]}`))
	}))
	defer server.Close()

	storage := ESCommandStorage{Hosts: []string{server.URL}, Index: "commands", DocType: "_doc"}
	if err := storage.BulkSave([]*model.Command{{Input: "whoami"}}); err != nil {
		t.Fatal(err)
	}
	if bulkRequests.Load() != 1 {
		t.Fatalf("expected one bulk request, got %d", bulkRequests.Load())
	}
}

func TestESRetryOnlyBeforeBulkWrite(t *testing.T) {
	var probes, writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			writes.Add(1)
			panic(http.ErrAbortHandler) // Lost response after sending the batch.
		}
		if probes.Add(1) == 2 {
			w.WriteHeader(http.StatusServiceUnavailable) // v7 product check.
			return
		}
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		_, _ = w.Write([]byte(`{"version":{"number":"7.17.10"}}`))
	}))
	defer server.Close()
	store := ESCommandStorage{Hosts: []string{server.URL}, Index: "commands", DocType: "_doc"}
	result, err := UploadCommands(nil, store, []*model.Command{{}})
	if err == nil || len(result.Retry) != 1 || writes.Load() != 0 {
		t.Fatalf("expected retry before bulk write: %+v, %v", result, err)
	}
	result, err = UploadCommands(nil, store, result.Retry)
	if err == nil || result.Unknown != 1 || len(result.Retry) != 0 || writes.Load() != 1 {
		t.Fatalf("unexpected retry after bulk write: %+v, %v, writes=%d", result, err, writes.Load())
	}
}

func TestESLegacyFallbackWhenVersionIsHidden(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if requests.Add(1) == 1 && r.URL.Path == "/commands/_bulk" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.URL.Path != "/commands/_doc/_bulk" {
			t.Error(r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"items":[{"index":{"status":201}}]}`))
	}))
	defer server.Close()
	store := ESCommandStorage{Hosts: []string{server.URL}, Index: "commands", DocType: "_doc"}
	if err := store.BulkSave([]*model.Command{{}}); err != nil || requests.Load() != 2 {
		t.Fatalf("legacy fallback: %d bulk requests, %v", requests.Load(), err)
	}
}

func TestPartialBulkRetriesOnlyRejectedCommands(t *testing.T) {
	var bulk, fallback atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		switch r.URL.Path {
		case "/":
			_, _ = w.Write([]byte(`{"version":{"number":"9.0.0"}}`))
		case "/commands/_bulk":
			var action map[string]json.RawMessage
			if json.NewDecoder(r.Body).Decode(&action) != nil || action["create"] == nil {
				t.Error("data streams require create")
			}
			if bulk.Add(1) == 3 {
				_, _ = w.Write([]byte(`{"items":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{"errors":true,"items":[{"create":{"status":201}},{"create":{"status":429}}]}`))
		case service.SessionCommandURL:
			var sent []model.Command
			if json.NewDecoder(r.Body).Decode(&sent) != nil || len(sent) != 1 || sent[0].Input != "second" {
				t.Error("fallback must send only the rejected command")
			}
			if fallback.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`"ok"`))
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
		}
	}))
	defer server.Close()
	client, err := service.NewAuthJMService(service.JMSCoreHost(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	store := NewCommandStorage(client, &model.TerminalConfig{CommandStorage: model.CommandConfig{
		TypeName: "es", Index: "commands", Hosts: []string{server.URL}, Other: &model.OtherMeta{IsIndexDatastream: true},
	}})
	commands := []*model.Command{{Input: "first"}, {Input: "second"}}
	result, err := UploadCommands(client, store, commands)
	if err == nil || result.Stored != 1 || len(result.Retry) != 1 || result.Retry[0] != commands[1] {
		t.Fatalf("failed fallback: %+v, %v", result, err)
	}
	result, err = UploadCommands(client, store, commands)
	if err != nil || result.Stored != 2 || len(result.Retry) != 0 {
		t.Fatalf("successful fallback: %+v, %v", result, err)
	}
	result, err = UploadCommands(client, store, commands)
	if err == nil || result.Unknown != 2 || result.Stored != 0 || len(result.Retry) != 0 || fallback.Load() != 2 || bulk.Load() != 3 {
		t.Fatalf("ambiguous response: %+v, %v", result, err)
	}
}
