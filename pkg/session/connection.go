package session

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

// NewConnectionInfo assigns the Core identity before any remote creation, so
// callers can track and compensate a creation whose response is lost.
func NewConnectionInfo(token *model.ConnectToken, remoteAddr string, loginFrom, kind model.LabelField) (model.Session, error) {
	id, err := uuid.NewRandom()
	if err != nil {
		return model.Session{}, errors.New("secure_random_unavailable")
	}
	info := token.CreateSession(remoteAddr, loginFrom, kind)
	info.ID = id.String()
	return info, nil
}

// BindConnection attaches the connection's login approval and required face
// monitor to an existing Core session. Ticket association remains best effort,
// while failure to join required monitoring must stop the connection. The caller
// owns session registration and cleanup, including durable cleanup when needed.
func BindConnection(client *service.JMService, sessionID string, token *model.ConnectToken, onTicketError func(error)) error {
	if token.Ticket != nil {
		if err := client.CreateSessionTicketRelation(sessionID, token.Ticket.ID); err != nil && onTicketError != nil {
			onTicketError(err)
		}
	}
	if token.FaceMonitorToken == "" {
		return nil
	}
	return client.JoinFaceMonitor(service.JoinFaceMonitorRequest{
		FaceMonitorToken: token.FaceMonitorToken,
		SessionId:        sessionID,
	})
}

type commandReport struct {
	end      *common.UTCTime
	amount   int64
	attempts int
	overflow bool
}

// Failed closes are retried separately from the active session list. They must
// not keep a disconnected session alive while Core is unreachable.
var pendingReports = struct {
	sync.Mutex
	running bool
	items   map[string]commandReport
	next    time.Time
	backoff time.Duration
}{items: make(map[string]commandReport)}

// Called only on error. A missing session must not slow down other sessions.
func transientReportFailure(resp *http.Response) bool {
	return resp == nil || resp.StatusCode < 400 || resp.StatusCode >= 500 ||
		resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout
}

func (r commandReport) send(client *service.JMService, id string) (model.Session, *http.Response, error) {
	result, resp, err := client.ReportSessionCommandAmount(id, r.amount, r.end)
	pendingReports.Lock()
	defer pendingReports.Unlock()
	delete(checkpoints.ready, id)
	// Keep a correction that arrived while this request was in flight.
	if pendingReports.items[id].amount > r.amount {
		return result, resp, err
	}
	if r.overflow {
		if amount, readErr := checkpointAmount(id); readErr != nil || amount > r.amount {
			checkpoints.rescan = true
			return result, resp, err
		}
	}
	delete(pendingReports.items, id)
	// A proxy can also return 404. Retry briefly, then retain the checkpoint
	// without blocking the retry queue for a session that no longer exists.
	if err == nil {
		if r.amount > 0 || r.overflow {
			clearCommandAmount(id)
		}
	} else if transientReportFailure(resp) || (resp.StatusCode == http.StatusNotFound && r.attempts < 5) {
		r.attempts++
		switch {
		case r.amount == 0 && r.attempts >= 6:
			logger.Errorf("Session %s: command report retry limit reached", id)
		case r.overflow || len(pendingReports.items) >= maxPendingReports:
			spillCommandReport(id, r)
			return result, resp, err
		default:
			pendingReports.items[id] = r
		}
	}
	if r.overflow {
		clearOverflow(id)
	}
	return result, resp, err
}

// Finish reports the final number of recorded commands, including an explicit zero.
func Finish(client *service.JMService, id string, commandAmount int64) (model.Session, error) {
	result, _, err := (commandReport{end: new(common.NewNowUTCTime()), amount: commandAmount}).send(client, id)
	return result, err
}

func CorrectCommandAmount(client *service.JMService, id string, amount int64) error {
	pendingReports.Lock()
	// Serialize a late write with the ACK of a retried close.
	report, pending := pendingReports.items[id]
	if pending {
		amount = max(report.amount, amount)
		report.amount = amount
		pendingReports.items[id] = report
	} else if hasOverflow(id) {
		if previous, err := checkpointAmount(id); err == nil {
			amount = max(previous, amount)
		}
		pending, checkpoints.rescan = true, true
	}
	SaveCommandAmount(id, amount)
	pendingReports.Unlock()
	if pending {
		return nil
	}
	_, _, err := (commandReport{amount: amount}).send(client, id)
	return err
}

// Skip spawning a retry worker on idle heartbeats.
func HasPendingCommandReports() bool {
	pendingReports.Lock()
	defer pendingReports.Unlock()
	return !pendingReports.running && !time.Now().Before(pendingReports.next) && hasCommandReports()
}

// RetryCommandReports runs at most one worker, including after a reconnect.
func RetryCommandReports(client *service.JMService) {
	retryCommandReports(client, time.Now, time.Sleep)
}

func retryCommandReports(client *service.JMService, now func() time.Time, wait func(time.Duration)) {
	const interval = 30 * time.Second
	pendingReports.Lock()
	start := now()
	if pendingReports.running || start.Before(pendingReports.next) || !hasCommandReports() {
		pendingReports.Unlock()
		return
	}
	batch := nextCommandReports()
	if len(batch) == 0 {
		pendingReports.Unlock()
		return
	}
	pendingReports.running = true
	pendingReports.next = start.Add(interval)
	pendingReports.Unlock()

	// Spread reconnects across components without delaying the heartbeat itself.
	delay := rand.N(5 * time.Second)
	var unavailable bool
	for id, report := range batch {
		wait(delay)
		delay = time.Second
		_, resp, err := report.send(client, id)
		if err != nil {
			logger.Warnf("Session %s: command report retry failed: %s", id, err)
			if transientReportFailure(resp) {
				unavailable = true
				break
			}
		}
	}
	pendingReports.Lock()
	if unavailable {
		pendingReports.backoff = min(5*time.Minute, max(interval, 2*pendingReports.backoff))
		pendingReports.next = now().Add(pendingReports.backoff)
	} else {
		pendingReports.backoff = 0
	}
	pendingReports.running = false
	pendingReports.Unlock()
}

// FinishIfOpen applies the close only while Core still considers the session open.
func FinishIfOpen(client *service.JMService, id string, fields map[string]any) error {
	fields["is_finished"] = true
	resp, err := client.Call(http.MethodPatch, fmt.Sprintf(service.SessionDetailURL, id), fields, nil, map[string]string{"is_finished": "false"})
	if resp != nil && resp.StatusCode == http.StatusNotFound {
		return nil // Already closed or absent.
	}
	return err
}
