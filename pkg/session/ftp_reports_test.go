package session

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

func TestFTPReportRecovery(t *testing.T) {
	var attempts atomic.Int32
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Logs []model.FTPLog }
		if r.URL.Path != service.FTPLogListURL+"batch/" || json.NewDecoder(r.Body).Decode(&body) != nil || len(body.Logs) != 2 {
			t.Error("expected both logs in one batch")
		}
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer core.Close()
	api, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	q, err := openFTPOutbox(dir, api)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		if err := q.put(model.FTPLog{ID: id, DateStart: common.NewNowUTCTime()}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = q.flush(); err == nil {
		t.Fatal("accepted a failed report")
	}
	if err = q.db.Close(); err != nil {
		t.Fatal(err)
	}
	q, err = openFTPOutbox(dir, api)
	if err != nil {
		t.Fatal(err)
	}
	defer q.db.Close()
	ftpReports.Store(q)
	defer ftpReports.Store(nil)
	if !FTPLogPending("a") {
		t.Fatal("lost the unconfirmed report")
	}
	if more, err := q.flush(); err != nil || more || FTPLogPending("a") {
		t.Fatalf("batch not confirmed: %v", err)
	}
}

func TestFTPReportIsolatesRejectedRow(t *testing.T) {
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Logs []model.FTPLog }
		if r.URL.Path != service.FTPLogListURL+"batch/" || json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("expected the batch endpoint")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		for _, log := range body.Logs {
			if log.ID == "b" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer core.Close()
	api, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	q := ftpOutbox{api: api}
	confirmed, err := q.send([]model.FTPLog{{ID: "a"}, {ID: "b"}, {ID: "c"}})
	if err == nil || len(confirmed) != 2 || confirmed[0].ID != "a" || confirmed[1].ID != "c" {
		t.Fatalf("expected only a and c to be confirmed, got %v, %v", confirmed, err)
	}
}
