package session

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

func TestCommandAmountRecovery(t *testing.T) {
	isolateCommandReports(t)
	dir, id := t.TempDir(), common.UUID()
	InitCommandReports(dir)
	RetryCommandReports(nil) // Initially empty.
	SaveCommandAmount(id, 10)
	SaveCommandAmount(id, 13)
	InitCommandReports(dir)
	var attempts atomic.Int32
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data map[string]int64
		if r.Method != http.MethodPatch || json.NewDecoder(r.Body).Decode(&data) != nil ||
			len(data) != 1 || data["command_amount"] != 13 {
			t.Errorf("unexpected recovery request: %v", data)
		}
		switch attempts.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 3:
			_, _ = w.Write([]byte("<html>login</html>"))
		case 4:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "is_finished": false, "has_command": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer core.Close()
	client, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "command-counts", id)
	for range 3 {
		retryReportsAt(client, pendingReports.next)
		if _, err := os.Stat(path); err != nil {
			t.Fatal("lost unacknowledged count", err)
		}
	}
	retryReportsAt(client, pendingReports.next)
	if _, err := os.Stat(path); !os.IsNotExist(err) || attempts.Load() != 4 || hasCommandReports() {
		t.Fatalf("count still pending after %d reports: %v", attempts.Load(), err)
	}
	// Persistent 404s release the queue slot but cannot confirm a write.
	if err := CorrectCommandAmount(client, id, 13); err == nil {
		t.Fatal("accepted 404 as a count receipt")
	}
	for range 6 {
		retryReportsAt(client, pendingReports.next)
	}
	if _, err := os.Stat(path); err != nil || hasCommandReports() {
		t.Fatal("missing session must retain only its checkpoint", err)
	}
}

func TestRetryFinishWithLateCommand(t *testing.T) {
	isolateCommandReports(t)
	var attempts atomic.Int32
	reports := make(chan map[string]any, 3)
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
		} else {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"retry","is_finished":true,"has_command":true}`))
		}
		reports <- body
	}))
	defer core.Close()
	client, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = Finish(client, "retry", 0); err == nil {
		t.Fatal("expected initial failure")
	}
	if err = CorrectCommandAmount(client, "retry", 2); err != nil {
		t.Fatal(err)
	}
	retryReportsAt(client, time.Now())
	retryReportsAt(client, pendingReports.next)
	if attempts.Load() != 2 {
		t.Fatalf("expected one retry, got %d requests", attempts.Load())
	}
	first, retry := <-reports, <-reports
	if retry["date_end"] != first["date_end"] || retry["is_finished"] != true || retry["command_amount"] != float64(2) {
		t.Fatalf("unexpected retry: %v", retry)
	}
}

func TestBindConnectionRequiresMonitoringButToleratesTicketFailure(t *testing.T) {
	var monitorStatus atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+service.TicketSessionURL, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "ticket unavailable", http.StatusServiceUnavailable)
	})
	mux.HandleFunc("POST "+service.FaceMonitorContextUrl, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(int(monitorStatus.Load()))
		_, _ = w.Write([]byte(`{}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := service.NewAuthJMService(service.JMSCoreHost(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	token := &model.ConnectToken{Ticket: &model.ObjectId{ID: "ticket"}, FaceMonitorToken: "monitor"}
	for _, status := range []int{http.StatusOK, http.StatusForbidden} {
		monitorStatus.Store(int32(status))
		reported := false
		err := BindConnection(client, "session", token, func(error) { reported = true })
		if !reported || (err != nil) != (status != http.StatusOK) {
			t.Fatalf("monitor status %d: ticket reported=%v, error=%v", status, reported, err)
		}
	}
}

func TestPermissionGrace(t *testing.T) {
	var grace PermissionGrace
	start := time.Now()
	grace.Revoke(start)
	grace.Revoke(start.Add(5 * time.Minute))
	if grace.Expired(start.Add(9*time.Minute)) || !grace.Expired(start.Add(10*time.Minute)) {
		t.Fatal("repeated revocation changed the ten-minute grace period")
	}
	grace.Restore()
	if grace.Revoked() || grace.Expired(start.Add(time.Hour)) {
		t.Fatal("restored permission still expires")
	}
}
