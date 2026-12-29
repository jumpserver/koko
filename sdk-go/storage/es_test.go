package storage

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

func TestESCommandStorageValidationAndEmptyCommands(t *testing.T) {
	if err := (ESCommandStorage{}).BulkSave(nil); err != nil {
		t.Fatalf("BulkSave(nil) returned error: %v", err)
	}
	for _, hosts := range [][]string{nil, {"", "   "}, {"localhost"}, {"ftp://es.local:9200"}} {
		result, err := UploadCommands(nil, ESCommandStorage{Hosts: hosts, Index: "commands"}, []*model.Command{{Input: "id"}})
		if err == nil || errors.Is(err, service.ErrCommandUnconfirmed) || len(result.Retry) != 1 {
			t.Fatalf("expected retryable error for hosts %v, got result=%+v err=%v", hosts, result, err)
		}
	}

	// Malformed host URLs with embedded credentials must not leak plaintext passwords in errors.
	const secret = "My%SecretPass"
	_, err := (ESCommandStorage{Hosts: []string{"https://elastic:" + secret + "@es.local:9200"}, Index: "commands"}).normalizedHosts()
	if err == nil {
		t.Fatal("expected error for malformed host with invalid percent escape")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("normalizedHosts error leaked plaintext credentials: %v", err)
	}
}

func TestESCommandStorageVersionAndDataStream(t *testing.T) {
	cases := []struct {
		name         string
		version      string
		isDataStream bool
		wantEs8      bool
		wantPath     string
		itemKey      string
	}{
		{name: "ES 10 typeless bulk", version: "10.1.0", wantEs8: true, wantPath: "/commands/_bulk", itemKey: "index"},
		{name: "ES 7 data stream omits doc type", version: "7.17.10", isDataStream: true, wantEs8: false, wantPath: "/commands/_bulk", itemKey: "create"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var bulkPath atomic.Value
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Elastic-Product", "Elasticsearch")
				if r.Method == http.MethodGet && r.URL.Path == "/" {
					_ = json.NewEncoder(w).Encode(InfoResponse{Version: Version{Number: tc.version}})
					return
				}
				bulkPath.Store(r.URL.Path)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errors": false,
					"items":  []map[string]any{{tc.itemKey: map[string]int{"status": 201}}},
				})
			}))
			defer server.Close()

			store := ESCommandStorage{Hosts: []string{server.URL}, Index: "commands", DocType: "_doc", IsDataStream: tc.isDataStream}
			if store.IsEs8() != tc.wantEs8 {
				t.Fatalf("IsEs8() = %v, want %v", store.IsEs8(), tc.wantEs8)
			}
			if err := store.BulkSave([]*model.Command{{Input: "ls"}}); err != nil {
				t.Fatalf("BulkSave failed: %v", err)
			}
			if got, _ := bulkPath.Load().(string); got != tc.wantPath {
				t.Fatalf("bulk path = %q, want %q", got, tc.wantPath)
			}
		})
	}
}

func TestESCommandStorageProbeErrorsAbortBeforePost(t *testing.T) {
	for _, code := range []int{
		http.StatusServiceUnavailable,
		http.StatusTooManyRequests,
		http.StatusRequestTimeout,
		http.StatusInsufficientStorage,
	} {
		var posts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				posts.Add(1)
			}
			w.WriteHeader(code)
		}))
		result, err := UploadCommands(nil, ESCommandStorage{Hosts: []string{server.URL}, Index: "commands"}, []*model.Command{{Input: "ls"}})
		server.Close()
		if err == nil || errors.Is(err, service.ErrCommandUnconfirmed) || len(result.Retry) != 1 || posts.Load() != 0 {
			t.Fatalf("probe HTTP %d: result=%+v posts=%d err=%v", code, result, posts.Load(), err)
		}
	}

	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer tlsServer.Close()
	result, err := UploadCommands(nil, ESCommandStorage{Hosts: []string{tlsServer.URL}, Index: "commands"}, []*model.Command{{Input: "id"}})
	if err == nil || errors.Is(err, service.ErrCommandUnconfirmed) || len(result.Retry) != 1 {
		t.Fatalf("strict TLS verification should fail before write: result=%+v err=%v", result, err)
	}
}

func TestESCommandStorageTimeouts(t *testing.T) {
	unblock := make(chan struct{})
	// 0: hang probe, 1: hang v8 bulk POST, 2: hang v7 bulk POST
	var (
		hangMode atomic.Int32
		posts    atomic.Int32
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mode := hangMode.Load()
		if r.Method == http.MethodGet && r.URL.Path == "/" {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Elastic-Product", "Elasticsearch")
			switch mode {
			case 1:
				_ = json.NewEncoder(w).Encode(InfoResponse{Version: Version{Number: "8.14.0"}})
				return
			case 2:
				_ = json.NewEncoder(w).Encode(InfoResponse{Version: Version{Number: "7.17.10"}})
				return
			}
		}
		if r.Method == http.MethodPost {
			posts.Add(1)
		}
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(unblock)
		server.Close()
	}()

	probeStore := ESCommandStorage{
		Hosts:          []string{server.URL},
		Index:          "commands",
		DocType:        "_doc",
		probeTimeout:   100 * time.Millisecond,
		requestTimeout: 120 * time.Millisecond,
	}
	if err := probeStore.BulkSaveEs([]*model.Command{{Input: "whoami"}}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded on hung v7 product probe, got: %v", err)
	}
	if probeStore.IsEs8() {
		t.Fatal("expected IsEs8() to return false on hung probe")
	}
	probeRes, probeErr := UploadCommands(nil, probeStore, []*model.Command{{Input: "whoami"}})
	if !errors.Is(probeErr, context.DeadlineExceeded) || len(probeRes.Retry) != 1 || posts.Load() != 0 {
		t.Fatalf("expected retryable probe timeout before POST, got result=%+v posts=%d err=%v", probeRes, posts.Load(), probeErr)
	}

	// Use generous probeTimeout so GET / never races with the short POST requestTimeout under CI load.
	postStore := ESCommandStorage{
		Hosts:          []string{server.URL},
		Index:          "commands",
		DocType:        "_doc",
		probeTimeout:   2 * time.Second,
		requestTimeout: 150 * time.Millisecond,
	}

	hangMode.Store(1)
	result, err := UploadCommands(nil, postStore, []*model.Command{{Input: "whoami"}})
	if !errors.Is(err, service.ErrCommandUnconfirmed) || result.Unknown != 1 || len(result.Retry) != 0 || posts.Load() != 1 {
		t.Fatalf("expected unconfirmed on hung v8 bulk POST, got result=%+v posts=%d err=%v", result, posts.Load(), err)
	}

	hangMode.Store(2)
	result, err = UploadCommands(nil, postStore, []*model.Command{{Input: "whoami"}})
	if !errors.Is(err, service.ErrCommandUnconfirmed) || result.Unknown != 1 || len(result.Retry) != 0 || posts.Load() != 2 {
		t.Fatalf("expected unconfirmed on hung v7 bulk POST, got result=%+v posts=%d err=%v", result, posts.Load(), err)
	}
}

func TestESCommandStorageHandleRespAmbiguousItems(t *testing.T) {
	var respPayload atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(InfoResponse{Version: Version{Number: "8.14.0"}})
			return
		}
		_ = json.NewEncoder(w).Encode(respPayload.Load())
	}))
	defer server.Close()

	store := ESCommandStorage{Hosts: []string{server.URL}, Index: "commands"}

	respPayload.Store(map[string]any{
		"errors": true,
		"items": []map[string]any{
			{"index": map[string]int{"status": 201}},
			{"index": map[string]int{"status": 504}},
			{"index": map[string]int{"status": 429}},
		},
	})
	cmds := []*model.Command{{Input: "a"}, {Input: "b"}, {Input: "c"}}
	result, err := UploadCommands(nil, store, cmds)
	if err == nil || result.Stored != 1 || result.Unknown != 1 || len(result.Retry) != 1 || result.Retry[0] != cmds[2] {
		t.Fatalf("expected 1 stored, 1 unknown (504), 1 retry (429), got result=%+v err=%v", result, err)
	}

	respPayload.Store(map[string]any{
		"errors": false,
		"items": []map[string]any{
			{"create": map[string]int{"status": 201}},
		},
	})
	if err = store.BulkSave([]*model.Command{{Input: "id"}}); !errors.Is(err, service.ErrCommandUnconfirmed) {
		t.Fatalf("expected ErrCommandUnconfirmed on action mismatch, got %v", err)
	}
}
