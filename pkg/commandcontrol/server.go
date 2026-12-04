package commandcontrol

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
)

type Session struct {
	conn    net.Conn
	started atomic.Bool
	queued  []uint64 // Original request IDs, in the order Redis confirmed QUEUED.

	reportsConnection bool
}

// Accept verifies the inherited peer before Koko announces a ready session.
// It takes ownership of conn on both success and failure.
func Accept(ctx context.Context, conn net.Conn) (*Session, error) {
	if err := handshake(ctx, conn, false); err != nil {
		return nil, err
	}
	return &Session{conn: conn}, nil
}

// AcceptDatabase negotiates an initial connection result before command processing.
func AcceptDatabase(ctx context.Context, conn net.Conn) (*Session, error) {
	reports, err := negotiateCapabilities(ctx, conn, false, true)
	if err != nil {
		return nil, err
	}
	return &Session{conn: conn, reportsConnection: reports}, nil
}

func (s *Session) ReportsDatabaseConnection() bool { return s.reportsConnection }

func (s *Session) Close() error { return s.conn.Close() }

type progressKey struct{}

// Progress sends a policy prompt or review status to the managed client.
// Call it synchronously from Authorize, using the context supplied by Serve.
func Progress(ctx context.Context, text string) error {
	send, ok := ctx.Value(progressKey{}).(func(string) error)
	if !ok {
		return errors.New("missing command control session")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return send(text)
}

func Serve(ctx context.Context, conn net.Conn, controller Controller) error {
	s, err := Accept(ctx, conn)
	if err != nil {
		return err
	}
	return s.Serve(ctx, controller)
}

// Serve runs exactly once per accepted session and closes it when it returns.
func (s *Session) Serve(ctx context.Context, controller Controller) (err error) {
	if !s.started.CompareAndSwap(false, true) {
		return errors.New("command control session already served")
	}
	defer s.Close()
	defer func() {
		// The database connection closes with us. MULTI on its own never commits.
		reportCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ioTimeout)
		defer cancel()
		err = errors.Join(err, s.settleQueue(reportCtx, controller, 0, Canceled, nil))
	}()
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	defer stop()
	done := make(chan struct{})
	defer close(done)
	msgs := readLoop(s.conn, done)
	var last uint64
	for m := range msgs {
		if m.err != nil {
			return m.err
		}
		// A cancellation can cross a completed denial. End the session without
		// reopening that request or accepting any input queued behind it.
		if last != 0 && m.Type == "cancel" && m.ID == last {
			return s.acknowledgeCancel(last)
		}
		if m.Type == "ready" {
			input, ok := controller.(interface {
				Ready(context.Context, bool, uint64) error
			})
			if !ok || m.ID != 0 || m.ParentID != 0 {
				return errProtocol
			}
			if err := input.Ready(ctx, m.Fresh, m.Consumed); err != nil {
				return err
			}
			if err := writeMessage(s.conn, message{Type: "ready"}); err != nil {
				return err
			}
			continue
		}
		if err := s.acceptRequest(ctx, msgs, controller, m.message, &last, Request{}); err != nil {
			return err
		}
	}
	return net.ErrClosed
}

// Generated operations are authorized inside their running database command.
func (s *Session) acceptRequest(ctx context.Context, msgs <-chan incoming, c Controller, m message, last *uint64, parent Request) error {
	if m.Type != "authorize" || m.ID == 0 || m.ID != *last+1 || m.ParentID != parent.ID {
		return errProtocol
	}
	if !validParent(m.Kind, parent.Kind) {
		return errProtocol
	}
	req := Request{ID: m.ID, ParentID: parent.ID, Kind: m.Kind, Command: m.Command, Raw: m.Raw, Oversized: m.Oversized, Blocked: m.Blocked}
	if err := req.validate(); err != nil {
		return err
	}
	*last = m.ID
	return s.serveRequest(ctx, msgs, c, req, last)
}

func (s *Session) acknowledgeCancel(id uint64) error {
	return errors.Join(ErrSessionCanceled, writeMessage(s.conn, message{Type: "cancel", ID: id}))
}

type authorization struct {
	Decision
	err error
}

func (s *Session) serveRequest(ctx context.Context, msgs <-chan incoming, controller Controller, req Request, last *uint64) (err error) {
	result := Result{ID: req.ID, Status: Canceled}
	var items []ExecutionStatus
	command, _, _ := strings.Cut(req.Command, "\n")
	exec := req.Kind == KindRedis && command == "EXEC"
	defer func() {
		// Losing the PTY or canceling an approval must still settle its audit.
		reportCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ioTimeout)
		defer cancel()
		err = errors.Join(err, controller.Report(reportCtx, result))
		if req.Kind != KindRedis {
			return
		}
		switch {
		case result.Status == Queued:
			s.queued = append(s.queued, req.ID)
		case exec && result.Status == Unknown:
			err = errors.Join(err, s.settleQueue(reportCtx, controller, req.ID, Unknown, nil))
		case exec || command == "DISCARD" || result.Status != Succeeded:
			err = errors.Join(err, s.settleQueue(reportCtx, controller, req.ID, Canceled, items))
		}
	}()

	authCtx, cancel := context.WithTimeout(ctx, authorizationTimeout)
	defer cancel()
	authCtx = context.WithValue(authCtx, progressKey{}, func(text string) error {
		return writeMessage(s.conn, message{Type: "progress", ID: req.ID, Message: text})
	})
	decision := make(chan authorization, 1)
	go func() {
		d, e := controller.Authorize(authCtx, req)
		decision <- authorization{d, e}
	}()

	var d authorization
	select {
	case d = <-decision:
		if authCtx.Err() != nil {
			d.err = authCtx.Err()
		}
		cancel()
	case <-authCtx.Done():
		cancel()
		<-decision
		if ctx.Err() != nil {
			return ctx.Err()
		}
		d.err = context.DeadlineExceeded
	case m := <-msgs:
		cancel()
		<-decision
		if err := checkID(m, req.ID); err != nil {
			return err
		}
		if m.Type != "cancel" {
			return errProtocol
		}
		return s.acknowledgeCancel(req.ID)
	}
	switch {
	case errors.Is(d.err, context.Canceled), errors.Is(d.err, context.DeadlineExceeded):
		d.Decision = Decision{ID: req.ID, Action: Abort}
	case d.err != nil:
		d.Decision = Decision{ID: req.ID, Action: Deny}
	}
	if d.ID != req.ID {
		return errProtocol
	}
	if req.Blocked && d.Action == Allow {
		d.Action = Deny
	}
	switch d.Action {
	case Deny:
		result.Status = Denied
	case Allow:
		result.Status = Unknown
	case Abort:
		result.Status = Canceled
	default:
		return errProtocol
	}
	err = writeMessage(s.conn, message{Type: "decision", ID: req.ID, Action: d.Action, Message: d.Message})
	if d.Action == Abort {
		return errors.Join(ErrSessionCanceled, err)
	}
	if d.Action == Deny || err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case m := <-msgs:
			if m.err == nil && m.Type == "authorize" {
				if err := s.acceptRequest(ctx, msgs, controller, m.message, last, req); err != nil {
					return err
				}
				continue
			}
			if err := checkID(m, req.ID); err != nil {
				return err
			}
			switch m.Type {
			case "cancel":
				// Client canceled while waiting for this allow, before running.
				result.Status = Canceled
				return s.acknowledgeCancel(req.ID)
			case "result":
				if (m.RowsReturned != nil && *m.RowsReturned < 0) || (m.RowsAffected != nil && *m.RowsAffected < 0) {
					return errProtocol
				}
				if m.Duration < 0 || !s.validOutcome(req.Kind, exec, command, m) {
					return errProtocol
				}
				items = m.TxItems
				result = Result{
					ID: req.ID, Status: m.Status, Duration: m.Duration, Summary: m.Summary,
					RowsAffected: m.RowsAffected, RowsReturned: m.RowsReturned,
				}
				return nil
			default:
				return errProtocol
			}
		}
	}
}

// Validate the complete EXEC reply before settling any queued operation. A
// malformed or missing reply leaves an authorized EXEC's outcome unknown.
func (s *Session) validOutcome(kind CommandKind, exec bool, command string, m incoming) bool {
	if len(m.TxItems) != 0 || exec && m.Status == Succeeded {
		if !exec || len(m.TxItems) != len(s.queued) {
			return false
		}
		status := Succeeded
		for _, item := range m.TxItems {
			switch item {
			case Failed:
				status = Failed
			case Succeeded:
			default:
				return false
			}
		}
		return m.Status == status
	}
	switch m.Status {
	case Succeeded, Failed, Canceled:
		return true
	case Unknown:
		return kind == KindRedis
	case Queued:
		// Even the shortest command occupies at least three bytes in the
		// managed client's transaction buffer (command plus two separators).
		return kind == KindRedis && !exec && command != "DISCARD" && len(s.queued) < MaxCommandBytes/3
	}
	return false
}

func (s *Session) settleQueue(ctx context.Context, controller Controller, id uint64, fallback ExecutionStatus, items []ExecutionStatus) error {
	queued := s.queued
	s.queued = nil
	var err error
	for i, original := range queued {
		status := fallback
		if len(items) != 0 {
			status = items[i]
		}
		if e := controller.Report(ctx, Result{ID: original, Status: status, SettledBy: id}); e != nil && err == nil {
			err = e
		}
	}
	return err
}
