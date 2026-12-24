package storage

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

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
	var requests atomic.Int32
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		w.Header().Set("Content-Type", "application/json")
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	}))
	client, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	store := NewCommandStorage(client, &model.TerminalConfig{})
	commands := []*model.Command{{}, {}}
	result, err := UploadCommands(client, store, commands)
	if err == nil || requests.Load() != 1 || result.Stored != 0 || len(result.Retry) != 2 {
		t.Fatalf("expected one rejected batch: %+v, %v", result, err)
	}
	result, err = UploadCommands(client, store, commands)
	core.Close()
	if !errors.Is(err, service.ErrCommandUnconfirmed) || result.Unknown != len(commands) || len(result.Retry) != 0 {
		t.Fatalf("invalid acknowledgement: %+v, %v", result, err)
	}
	result, err = UploadCommands(client, store, commands)
	if err == nil || result.Stored != 0 || len(result.Retry) != len(commands) {
		t.Fatalf("connection refused: %+v, %v", result, err)
	}
}
