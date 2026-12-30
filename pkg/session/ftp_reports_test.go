package session

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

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
	if !FTPLogPending("a") || WaitFTPLog("a", 0) {
		t.Fatal("lost the unconfirmed report")
	}
	if len(q.confirmed.Load().urgent) != 1 {
		t.Fatal("waiting file did not request an immediate flush")
	}
	flushed := make(chan error, 1)
	go func() {
		_, err := q.flush()
		flushed <- err
	}()
	if !WaitFTPLog("a", time.Second) {
		t.Fatal("file still waiting after log confirmation")
	}
	if len(q.confirmed.Load().urgent) != 0 {
		t.Fatal("flush request leaked into the next batch")
	}
	if err := q.put(model.FTPLog{ID: "c", DateStart: common.NewNowUTCTime()}); err != nil {
		t.Fatal(err)
	}
	if err := <-flushed; err != nil || FTPLogPending("a") || FTPLogPending("b") || !FTPLogPending("c") {
		t.Fatalf("expected only the next report to remain: %v", err)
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
	q, err := openFTPOutbox(t.TempDir(), api)
	if err != nil {
		t.Fatal(err)
	}
	defer q.db.Close()
	ftpReports.Store(q)
	defer ftpReports.Store(nil)
	for _, id := range []string{"a", "b", "c"} {
		if err := q.put(model.FTPLog{ID: id, DateStart: common.NewNowUTCTime()}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := q.flush(); err == nil || !WaitFTPLog("a", 0) || WaitFTPLog("b", 0) || !WaitFTPLog("c", 0) {
		t.Fatal("only accepted logs should release their files")
	}
}
