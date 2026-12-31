package koko

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/session"
	"github.com/jumpserver/koko/sdk-go/model"
)

func TestTerminalTaskRetriesAcknowledgementsInSessionOrder(t *testing.T) {
	var applied, attempts []string
	sess := session.NewSession(&model.Session{ID: "task-replay"}, func(task *model.TerminalTask) error {
		applied = append(applied, task.ID)
		return nil
	})
	session.AddSession(sess)
	defer session.RemoveSession(sess)
	handler := newTerminalTaskHandler(func(id string) error {
		attempts = append(attempts, id)
		if len(attempts) == 1 {
			return errors.New("lost acknowledgement")
		}
		return nil
	}, nil)
	tasks := []model.TerminalTask{
		{ID: "lock", Name: model.TaskLockSession, Args: sess.ID},
		{ID: "unlock", Name: model.TaskUnlockSession, Args: sess.ID},
	}
	handler.handle(tasks)
	handler.handle(tasks)
	session.RemoveSession(sess)
	handler.retry(time.Now())
	handler.handle(tasks)
	if !slices.Equal(applied, []string{"lock", "unlock"}) ||
		!slices.Equal(attempts, []string{"lock", "lock", "unlock"}) || len(handler.pending) != 0 {
		t.Fatalf("applied %v, acknowledgements %v, pending %v", applied, attempts, handler.pending)
	}
}

func TestTerminalTaskRetriesFailedActionAndExpiresReceipts(t *testing.T) {
	attempts, acks := 0, 0
	sess := session.NewSession(&model.Session{ID: "task-retry"}, func(*model.TerminalTask) error {
		attempts++
		if attempts == 1 {
			return errors.New("try again")
		}
		return nil
	})
	session.AddSession(sess)
	defer session.RemoveSession(sess)
	handler := newTerminalTaskHandler(func(string) error {
		acks++
		return errors.New("offline")
	}, nil)
	task := []model.TerminalTask{{ID: "kill", Name: model.TaskKillSession, Args: sess.ID}}
	handler.handle(task)
	handler.handle(task)
	handler.handle(task)
	handler.retry(time.Now().Add(11 * time.Minute))
	if attempts != 2 || acks != 1 || len(handler.applied)+len(handler.pending) != 0 {
		t.Fatalf("attempts %d, acknowledgements %d, handler %+v", attempts, acks, handler)
	}
}

func TestHeartbeatCommandAmounts(t *testing.T) {
	empty := session.NewSession(&model.Session{ID: "empty"}, nil)
	active := session.NewSession(&model.Session{ID: "active"}, nil)
	active.CommandAmount = func() int64 { return 3 }
	session.AddSession(empty)
	defer session.RemoveSession(empty)
	session.AddSession(active)
	defer session.RemoveSession(active)

	data, err := json.Marshal(GetStatusData())
	if err != nil {
		t.Fatal(err)
	}
	var status struct {
		Payload model.HeartbeatData `json:"payload"`
	}
	if err := json.Unmarshal(data, &status); err != nil {
		t.Fatal(err)
	}
	if status.Payload.SessionOnline != 2 || !maps.Equal(status.Payload.CommandAmounts, map[string]int64{"empty": 0, "active": 3}) {
		t.Fatalf("unexpected heartbeat: %s", data)
	}
}

func TestInternalWebProxyTargets(t *testing.T) {
	got := internalWebProxyTargets(config.Config{
		CoreHost:           "http://core:8080",
		VideoWorkerHost:    "http://video-worker:9000",
		RedisHost:          "10.1.2.3",
		RedisPort:          "6379",
		GuaHost:            "127.0.0.1",
		GuaPort:            "4822",
		GuacdAddrs:         "guacd-a:4822,guacd-b:4822",
		RedisSentinelHosts: "mymaster/10.1.2.4:26379,10.1.2.5:26380",
		RedisClusters:      []string{"10.1.2.6:7000"},
	})
	want := []string{
		"http://core:8080",
		"http://video-worker:9000",
		"10.1.2.3:6379",
		"127.0.0.1:4822",
		"guacd-a:4822,guacd-b:4822",
		"10.1.2.4:26379,10.1.2.5:26380",
		"10.1.2.6:7000",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("internalWebProxyTargets() = %q, want %q", got, want)
	}
}
