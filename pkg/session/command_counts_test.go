package session

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/service"
)

func isolateCommandReports(t *testing.T) {
	t.Helper()
	original, items := checkpoints, pendingReports.items
	pendingReports.items = make(map[string]commandReport)
	t.Cleanup(func() {
		checkpoints, pendingReports.items = original, items
		pendingReports.next, pendingReports.backoff = time.Time{}, 0
	})
}

func retryReportsAt(client *service.JMService, now time.Time) {
	retryCommandReports(client, func() time.Time { return now }, func(time.Duration) {})
}

func TestCommandReportBackoff(t *testing.T) {
	isolateCommandReports(t)
	dir := t.TempDir()
	InitCommandReports(dir)
	RetryCommandReports(nil)
	for range reportBatchLimit - 1 {
		SaveCommandAmount(common.UUID(), 1)
	}
	InitCommandReports(dir)

	var requests atomic.Int32
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch n := requests.Add(1); {
		case n == 1:
			w.WriteHeader(http.StatusTooManyRequests)
		case n <= 6:
			w.WriteHeader(http.StatusBadGateway)
		default:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": path.Base(r.URL.Path), "is_finished": true, "has_command": true})
		}
	}))
	defer core.Close()
	client, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for i, seconds := range []time.Duration{30, 60, 120, 240, 300, 300} {
		retryReportsAt(client, now)
		now = now.Add(seconds * time.Second)
		retryReportsAt(client, now.Add(-time.Millisecond)) // Reconnect during backoff.
		if requests.Load() != int32(i+1) || !pendingReports.next.Equal(now) {
			t.Fatalf("unexpected retry at step %d: %d requests, next %v", i, requests.Load(), pendingReports.next)
		}
	}

	for range reportBatchLimit {
		pendingReports.items[common.UUID()] = commandReport{amount: 1}
	}
	retryReportsAt(client, now)
	retryReportsAt(client, now.Add(29*time.Second))
	if requests.Load() != 6+reportBatchLimit || pendingReports.backoff != 0 {
		t.Fatal("recovery did not share one rate limit across disk and memory")
	}
	retryReportsAt(client, now.Add(30*time.Second))
	if files, err := os.ReadDir(checkpoints.dir); err != nil || len(files) != 0 || hasCommandReports() {
		t.Fatal("interrupted recovery failed to drain", files, err)
	}
}

func TestCommandReportOverflow(t *testing.T) {
	isolateCommandReports(t)
	InitCommandReports(t.TempDir())
	RetryCommandReports(nil)
	for range maxPendingReports {
		pendingReports.items[common.UUID()] = commandReport{amount: 1}
	}
	id, live := common.UUID(), common.UUID()
	SaveCommandAmount(live, 4)
	var attempts atomic.Int32
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data map[string]any
		if json.NewDecoder(r.Body).Decode(&data) != nil || data["is_finished"] != true || data["date_end"] == nil {
			t.Error("lost close request", data)
		}
		switch attempts.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		case 2:
			// A later write can race with the acknowledgement of an older total.
			if data["command_amount"] != float64(3) || CorrectCommandAmount(nil, id, 5) != nil {
				t.Error("lost buffered correction", data)
			}
		default:
			if data["command_amount"] != float64(5) {
				t.Error("stale command amount", data)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "is_finished": true, "has_command": true})
	}))
	defer core.Close()
	client, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Finish(client, id, 2); err == nil || len(pendingReports.items) != maxPendingReports {
		t.Fatal("expected overflow")
	}
	if err := CorrectCommandAmount(client, id, 3); err != nil {
		t.Fatal(err)
	}
	// Exercise the disk batch while all memory slots are occupied, without
	// actually issuing hundreds of unrelated requests.
	batch := nextCommandReports()
	if len(batch) != reportBatchLimit || !batch[id].overflow {
		t.Fatal("full memory queue starved the overflow retry")
	}
	if _, _, err := batch[id].send(client, id); err != nil {
		t.Fatal(err)
	}
	clear(pendingReports.items)
	if !HasPendingCommandReports() {
		t.Fatal("late correction was lost after the older acknowledgement")
	}
	retryReportsAt(client, time.Now())
	if attempts.Load() != 3 || hasCommandReports() || hasOverflow(id) {
		t.Fatal("overflow did not drain", attempts.Load())
	}
	if _, err := os.Stat(filepath.Join(checkpoints.dir, id)); !os.IsNotExist(err) {
		t.Fatal("confirmed checkpoint remains", err)
	}
	if amount, err := checkpointAmount(live); err != nil || amount != 4 {
		t.Fatal("active session was recovered as closed", err)
	}
}
