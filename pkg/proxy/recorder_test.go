package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jumpserver/koko/pkg/common"
	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/proxy/recorderstorage"
	sdkcommon "github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

func TestCommandRecorderDatabaseReceiptRetry(t *testing.T) {
	batches := make(chan []recorderstorage.CommandEvent, 12)
	alerts := make(chan []model.Command, 12)
	stored := make(chan struct{})
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case service.NotificationCommandURL:
			var commands []model.Command
			if err := json.NewDecoder(r.Body).Decode(&commands); err != nil {
				t.Error(err)
			}
			alerts <- commands
			if len(alerts) == 1 {
				// Hold the first failure until the audit upload is confirmed.
				select {
				case <-stored:
				case <-time.After(5 * time.Second):
					t.Error("alert delivery blocked command storage")
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		case service.SessionCommandURL:
			var events []recorderstorage.CommandEvent
			if err := json.NewDecoder(r.Body).Decode(&events); err != nil {
				t.Error(err)
			}
			batches <- events
			if r.Header.Get("X-JMS-Audit-Protocol") != "1" {
				t.Error("missing audit protocol")
			}
			var ids []string
			for _, event := range events {
				ids = append(ids, event.ID)
			}
			if len(batches) == 1 && len(ids) > 0 {
				ids[0] = common.UUID()
			} else if len(batches) == 2 {
				close(stored)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"audit_protocol": 1, "routing": "component", "event_ids": ids,
				"disposition": "stored", "storage": map[string]string{"type": "server"},
			})
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	defer core.Close()
	api, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	recorder := CommandRecorder{jmsService: api, nativeDatabase: true, storage: recorderstorage.ServerStorage{StorageType: "server"},
		queue: make(chan *model.Command, 3), closed: make(chan struct{})}
	local := &model.Command{SessionID: common.UUID(), Input: "SELECT 1", RiskLevel: model.RejectLevel}
	acl := &model.Command{SessionID: local.SessionID, Input: "SELECT 2", RiskLevel: model.WarningLevel,
		CmdFilterAclId: common.UUID(), CmdGroupId: common.UUID()}
	recorder.Record(local)
	recorder.Record(local)
	recorder.Record(acl)
	recorder.End()
	recorder.record()

	if len(alerts) != 2 {
		t.Fatalf("got %d alert batches", len(alerts))
	}
	<-alerts
	if commands := <-alerts; len(commands) != 1 || commands[0].CmdFilterAclId != acl.CmdFilterAclId {
		t.Fatalf("expected only the ACL warning, got %+v", commands)
	}
	if len(batches) != 2 {
		t.Fatalf("got %d command uploads", len(batches))
	}
	first, retry := <-batches, <-batches
	if len(first) != 3 || len(retry) != 3 || first[0].ID == first[1].ID || retry[2].CmdGroupId != acl.CmdGroupId {
		t.Fatal("retry lost distinct executions or rule metadata")
	}
	for i, event := range first {
		if !common.ValidUUIDString(event.ID) || event.ID != retry[i].ID {
			t.Fatal("event ID changed after an unconfirmed write")
		}
	}
}

func TestTerminalCastKeepsOriginalRows(t *testing.T) {
	cfg := config.GetConf()
	cfg.DataFolderPath = t.TempDir()
	cfg.ReplayFolderPath = filepath.Join(cfg.DataFolderPath, "replays")
	previous := config.GlobalConfig
	config.GlobalConfig = &cfg
	t.Cleanup(func() { config.GlobalConfig = previous })

	start := time.Now()
	sessionStart := sdkcommon.NewUTCTime(start.AddDate(0, 0, -1))
	info := &ReplyInfo{TimeStamp: start, Width: 80, Height: 24, Session: &model.Session{DateStart: sessionStart}}
	const id = "01234567-89ab-4cde-8fab-0123456789ab"
	r, err := NewReplayRecord(id, nil, recorderstorage.ServerStorage{StorageType: "server"}, info)
	if err != nil {
		t.Fatal(err)
	}
	defer r.file.Close()
	path := filepath.Join(cfg.DataFolderPath, "session_recordings", sessionStart.Format(time.DateOnly), id, id+".cast")
	if stat, err := os.Stat(path); err != nil || stat.Size() != 0 {
		t.Fatalf("expected an empty file before the first terminal output: %v", err)
	}
	output := bytes.Repeat([]byte("x"), 70<<10)
	r.Record(output)
	raw, err := os.ReadFile(path)
	if err != nil || bytes.Count(raw, []byte{'\n'}) != 2 || !bytes.Contains(raw, output) || r.Writer.Timestamp != start {
		t.Fatalf("expected one header and one complete event on the recorder's original clock: %v", err)
	}
}
