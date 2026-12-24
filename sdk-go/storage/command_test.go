package storage

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

func TestRejectedBatchKeepsValidEvents(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var events []CommandEvent
		if err := json.NewDecoder(r.Body).Decode(&events); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case len(events) != 1 || events[0].Input == "invalid":
			w.WriteHeader(http.StatusBadRequest)
		case events[0].Input == "pending":
			w.WriteHeader(http.StatusBadGateway)
		case events[0].ID == "":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`"ok"`))
		default:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"audit_protocol":1,"routing":"component","event_ids":["ok"],"disposition":"stored","storage":{"type":"server"}}`))
		}
	}))
	defer server.Close()
	client, err := service.NewAuthJMService(service.JMSCoreHost(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	commands := []*model.Command{{Input: "invalid"}, {Input: "ok"}, {Input: "pending"}, {Input: "unsent"}}
	var events []CommandEvent
	for _, cmd := range commands {
		events = append(events, CommandEvent{ID: cmd.Input, Command: cmd})
	}
	stored, retry, err := NewCommandReceiptStorage(client).SaveBatch(events)
	if err == nil || stored != 1 || len(retry) != 2 || retry[0].ID != "pending" || retry[1].ID != "unsent" {
		t.Fatalf("stored=%d retry=%v err=%v", stored, retry, err)
	}
	// Without stable event IDs the lost receipt cannot be retried.
	result, err := UploadCommands(client, ServerStorage{StorageType: "server", JmsService: client}, commands)
	if !errors.Is(err, service.ErrCommandUnconfirmed) || result.Stored != 1 || result.Unknown != 1 ||
		len(result.Retry) != 1 || result.Retry[0] != commands[3] {
		t.Fatal(result, err)
	}
}

func TestInfluxPartialWrite(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusUnprocessableEntity)
	}))
	defer server.Close()
	store := InfluxdbStorage{ServerURL: server.URL, Measurement: "commands", Bucket: "jumpserver"}
	commands := []*model.Command{{Input: "first"}, {Input: "second"}, {Input: "third"}}
	result, err := UploadCommands(nil, store, commands)
	if err == nil || requests.Load() != 2 || result.Stored != 1 || len(result.Retry) != 2 ||
		result.Retry[0] != commands[1] || result.Retry[1] != commands[2] {
		t.Fatalf("expected rejected and unsent commands only: %+v, %v", result, err)
	}
}

func TestCommandConfirmation(t *testing.T) {
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	}))
	client, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	store := NewCommandStorage(client, &model.TerminalConfig{})
	commands := []*model.Command{{}}
	result, err := UploadCommands(client, store, commands)
	core.Close()
	if !errors.Is(err, service.ErrCommandUnconfirmed) || result.Unknown != 1 || len(result.Retry) != 0 {
		t.Fatalf("invalid acknowledgement: %+v, %v", result, err)
	}
	result, err = UploadCommands(client, store, commands)
	if err == nil || result.Stored != 0 || len(result.Retry) != 1 {
		t.Fatalf("connection refused: %+v, %v", result, err)
	}
}
