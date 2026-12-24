package core

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jumpserver/koko/pkg/proxy"
	"github.com/jumpserver/koko/pkg/proxy/recorderstorage"
	sessionreplay "github.com/jumpserver/koko/pkg/replay"
	"github.com/jumpserver/koko/pkg/session"
	"github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
	"github.com/jumpserver/koko/sdk-go/storage"
)

// The configuration is loaded once per flush so newly selected storage takes
// effect and several commands can be delivered with a single Core config read.
func (p *CoreProvider) deliver(ctx context.Context, e *envelope, name string, config func() (model.TerminalConfig, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c := e.Progress; c != nil {
		resp, err := p.reportCommandProgress(c)
		if err != nil && (resp == nil || resp.StatusCode < 400 || resp.StatusCode >= 500 ||
			resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout) {
			p.spool.progressRetry.backoff()
			return errFinalizationDeferred
		}
		p.spool.progressRetry.attempts = 0
		if err != nil {
			// A missing session must not slow down recovery of other counts.
			retry := p.spool.rejected[name]
			retry.backoff()
			p.spool.rejected[name] = retry
			return errFinalizationDeferred
		}
		delete(p.spool.rejected, name)
		return nil
	}
	var pending error
	connectedClose := e.isConnectedClose()
	if e.Replay != nil && !e.Replay.Confirmed {
		verify := connectedClose || e.isRecoveredArchiveConfirmation()
		uploaded := e.Replay.Uploaded
		// Confirmation and its visibility probe share the original replay
		// wait budget. A timeout must not cancel the independent lifecycle.
		replayCtx, cancel := context.WithTimeout(ctx, p.options.RequestTimeout)
		pending = p.deliverReplay(replayCtx, e.Replay, func(r *replayRequest) error {
			if !verify {
				return p.uploadReplay(r, config)
			}
			if err := p.uploadRecording(r, config); err != nil || r.Confirmed {
				return err
			}
			return p.confirmReplay(r)
		})
		if verify && uploaded && pending == errSessionMissing {
			pending = p.checkMissingSession(replayCtx, e.Replay.SessionID, false)
		}
		cancel()
		if pending == errSessionNotVisible {
			return pending
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if connectedClose && (e.Replay == nil || e.Replay.Uploaded) {
		return p.finalizeSession(ctx, e, pending)
	}
	if e.TicketCancel != nil {
		req := *e.TicketCancel
		if !validTicketRequest(req, false) {
			return errors.New("invalid_ticket_cancel_request")
		}
		if _, err := p.client.Call(req.Method, req.URL, nil, nil); err != nil {
			pending = errors.Join(pending, err)
		} else {
			e.TicketCancel = nil
		}
	}
	if e.Command != nil {
		commands := []*model.Command{e.Command}
		if !e.CommandSaved {
			if err := p.saveCommand(e.Command, name, config); err != nil {
				return err
			}
			e.CommandSaved = true
		}
		if risk := e.Command.RiskLevel; risk >= model.WarningLevel && risk <= model.ReviewReject {
			if err := p.client.NotifyCommand(commands); err != nil {
				return err
			}
		}
		e.Command = nil
	}
	if e.Lifecycle != nil {
		event := e.Lifecycle
		if err := p.client.RecordSessionLifecycleLog(event.SessionID, event.Event, model.SessionLifecycleLog{Reason: event.Reason}); err != nil {
			pending = errors.Join(pending, err)
		} else {
			e.Lifecycle = nil
		}
	}
	if e.Finish != nil && (e.Replay == nil || e.Replay.Confirmed) {
		f := e.Finish
		if f.CommandAmount != nil {
			return p.finalizeFinish(ctx, e, pending)
		}
		if err := session.FinishIfOpen(p.client, f.SessionID, f.fields()); err != nil {
			pending = errors.Join(pending, err)
		} else {
			e.Finish = nil
		}
	}
	return pending
}

func (p *CoreProvider) saveCommand(cmd *model.Command, name string, config func() (model.TerminalConfig, error)) error {
	id := cmd.SessionID
	progress, err := p.spool.progress(id)
	if err != nil {
		return err
	}
	if progress == nil {
		progress = &commandProgress{SessionID: id}
	} else if progress.LastFile == name {
		return nil
	}
	conf, err := config()
	if err != nil {
		return err
	}
	store := storage.NewCommandStorage(p.client, &conf)
	var stored bool
	if store.TypeName() == "server" && canonicalSessionID(id) {
		// The file UUID survives a lost acknowledgement and process restart.
		if p.receipts == nil {
			p.receipts = storage.NewCommandReceiptStorage(p.client)
		}
		_, eventID, _ := strings.Cut(strings.TrimSuffix(name, ".json"), "-")
		stored, err = p.receipts.Save([]storage.CommandEvent{{Command: cmd, ID: eventID}})
	} else {
		result, uploadErr := storage.UploadCommands(p.client, store, []*model.Command{cmd})
		stored, err = result.Stored > 0, uploadErr
	}
	if err != nil || !stored || !canonicalSessionID(id) {
		return err
	}
	progress.Amount++
	progress.LastFile = name
	if err := p.spool.write(progressFile(id), envelope{Progress: progress}); err != nil {
		return err
	}
	p.mu.RLock()
	if g := p.grants[id]; g != nil {
		// The heartbeat carries live progress. Keep the checkpoint until
		// flush sees the close, even if the grant goes away mid-flush.
		p.spool.activeCommands.Store(progressFile(id), true)
		g.commandAmount.Store(progress.Amount)
	}
	p.mu.RUnlock()
	return nil
}

func (f *finishRequest) fields() map[string]any {
	data := map[string]any{"date_end": common.ParseUnixTime(f.DateEnd)}
	if f.CommandAmount != nil {
		data["command_amount"] = *f.CommandAmount
	}
	if f.Recovered {
		return data
	}
	data["is_success"] = f.Connected
	if f.ConnectionFailed {
		data["error_reason"] = model.SessionReplayErrConnectFailed
	}
	return data
}

type replayTransfer struct {
	done    chan struct{}
	request replayRequest
	err     error
}

// SDK and object-storage uploads have no request context. A single transfer
// stays owned until its final result is collected, even across flush timeouts.
// A slow upload therefore neither blocks command delivery nor starts copies.
func (p *CoreProvider) deliverReplay(ctx context.Context, replay *replayRequest, send func(*replayRequest) error) error {
	transfer := p.replays.transfer
	if transfer == nil {
		if !p.startRequest() {
			return ErrClosed
		}
		transfer = &replayTransfer{done: make(chan struct{}), request: *replay}
		p.replays.transfer = transfer
		go func() {
			defer p.requests.Done()
			defer close(transfer.done)
			transfer.err = send(&transfer.request)
		}()
	}
	if transfer.request.Path != replay.Path {
		return errors.New("another_replay_upload_in_progress")
	}
	select {
	case <-transfer.done:
		*replay = transfer.request
		p.replays.transfer = nil
		return transfer.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *CoreProvider) uploadRecording(replay *replayRequest, config func() (model.TerminalConfig, error)) error {
	if !replay.Uploaded {
		conf, err := config()
		if err != nil {
			return err
		}
		storage := proxy.NewReplayStorage(p.client, &conf)
		if storage.TypeName() == "null" {
			// With recording disabled Core must not advertise a downloadable file.
			err = p.client.RecordSessionLifecycleLog(replay.SessionID, model.ReplayUploadFailure,
				model.SessionLifecycleLog{Reason: string(model.ReasonErrNullStorage)})
			replay.Confirmed = err == nil
			return err
		}
		path, err := p.replays.prepare(replay)
		if err != nil {
			return err
		}
		size, err := uploadPreparedReplay(path, storage.Upload)
		if err != nil && storage.TypeName() != "server" {
			server := recorderstorage.ServerStorage{StorageType: "server", JmsService: p.client}
			size, err = uploadPreparedReplay(path, server.Upload)
		}
		if err != nil {
			return err
		}
		replay.Uploaded, replay.Size = true, size
	}
	return nil
}

func (p *CoreProvider) uploadReplay(replay *replayRequest, config func() (model.TerminalConfig, error)) error {
	if err := p.uploadRecording(replay, config); err != nil || replay.Confirmed {
		return err
	}
	if _, err := p.client.FinishReplyWithSize(replay.SessionID, replay.Size); err != nil {
		return err
	}
	replay.Confirmed = true
	return nil
}

var (
	errSessionMissing       = errors.New("session_object_missing")
	errSessionNotVisible    = errors.New("session_not_visible")
	errFinalizationDeferred = errors.New("session_finalization_deferred")
)

type sessionAck struct {
	ID         string `json:"id"`
	HasCommand bool   `json:"has_command"`
	Amount     *int64 `json:"command_amount,omitempty"`
	HasReplay  bool   `json:"has_replay"`
	Size       *int64 `json:"replay_size"`
	Finished   bool   `json:"is_finished"`
	Message    string `json:"msg"`
	Code       string `json:"code"`
}

func (ack sessionAck) confirmsFinish(id string, amount *int64) bool {
	if ack.ID != id || !ack.Finished {
		return false
	}
	return amount == nil || ((*amount == 0 || ack.HasCommand) && (ack.Amount == nil || *ack.Amount >= *amount))
}

func (p *CoreProvider) reportCommandProgress(c *commandProgress) (*http.Response, error) {
	if !c.Finished {
		_, resp, err := p.client.ReportSessionCommandAmount(c.SessionID, c.Amount, nil)
		return resp, err
	}
	ack, resp, err := p.sessionMutation(http.MethodPatch, fmt.Sprintf(service.SessionDetailURL, c.SessionID),
		map[string]int64{"command_amount": c.Amount}, map[string]string{"is_finished": "true"})
	if err == nil && !ack.confirmsFinish(c.SessionID, &c.Amount) {
		err = errFinalizationDeferred
	}
	return resp, err
}

// The SDK convenience methods discard the HTTP status or the Core error
// code. Call with a raw buffer so both must match before checking visibility.
func (p *CoreProvider) sessionMutation(method, url string, data any, params ...map[string]string) (sessionAck, *http.Response, error) {
	var ack sessionAck
	var body bytes.Buffer
	resp, err := p.client.Call(method, url, data, &body, params...)
	if err != nil || !directCoreJSON(resp) || json.Unmarshal(body.Bytes(), &ack) != nil {
		return ack, resp, errFinalizationDeferred
	}
	if resp.StatusCode == http.StatusNotFound && ack.Code == "object_does_not_exist" {
		return ack, resp, errSessionMissing
	}
	if resp.StatusCode != http.StatusOK || ack.Code != "" {
		return ack, resp, errFinalizationDeferred
	}
	return ack, resp, nil
}

func (p *CoreProvider) confirmReplay(r *replayRequest) error {
	data := map[string]any{"has_replay": true, "replay_size": r.Size}
	ack, _, err := p.sessionMutation(http.MethodPatch, fmt.Sprintf(service.SessionDetailURL, r.SessionID), data)
	if err != nil {
		return err
	}
	if ack.ID != r.SessionID || !ack.HasReplay || ack.Size == nil || *ack.Size != r.Size {
		return errFinalizationDeferred
	}
	r.Confirmed = true
	return nil
}

// Keep independent close steps moving on transient errors, but never use
// one step's 404 to park a different, unresolved delivery failure.
func (p *CoreProvider) finalizeSession(ctx context.Context, e *envelope, pending error) error {
	if l := e.Lifecycle; l != nil {
		data := map[string]any{"event": l.Event}
		if l.Reason != "" {
			data["reason"] = l.Reason
		}
		ack, _, err := p.sessionMutation(http.MethodPost, fmt.Sprintf(service.SessionLifecycleLogURL, l.SessionID), data)
		if err == errSessionMissing && pending == nil {
			if err := p.checkMissingSession(ctx, l.SessionID, false); err == errSessionNotVisible {
				return err
			}
		}
		// Core returns the new activity log ID here, not the session ID.
		if err != nil || ack.Message != "ok" || ack.ID == "" {
			pending = errFinalizationDeferred
		} else {
			e.Lifecycle = nil
		}
	}
	return p.finalizeFinish(ctx, e, pending)
}

func (p *CoreProvider) finalizeFinish(ctx context.Context, e *envelope, pending error) error {
	f := e.Finish
	if f == nil || (e.Replay != nil && !e.Replay.Confirmed) {
		return pending
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !f.AmountOnly {
		data := f.fields()
		data["is_finished"] = true
		ack, _, err := p.sessionMutation(http.MethodPatch, fmt.Sprintf(service.SessionDetailURL, f.SessionID),
			data, map[string]string{"is_finished": "false"})
		if err == errSessionMissing && pending == nil {
			if err := p.checkMissingSession(ctx, f.SessionID, true); err != nil {
				return err
			}
			f.AmountOnly = f.CommandAmount != nil
		} else if err != nil || !ack.confirmsFinish(f.SessionID, f.CommandAmount) {
			return errFinalizationDeferred
		}
	}
	if f.AmountOnly {
		// Flush transfers this correction to the rate-limited count queue.
		if f.CommandAmount == nil || !canonicalSessionID(f.SessionID) {
			return errFinalizationDeferred
		}
		return pending
	}
	e.Finish = nil
	return pending
}

func (p *CoreProvider) checkMissingSession(ctx context.Context, id string, finish bool) error {
	// Check the exact UUID with the same component, without the open-session
	// filter. An explicit empty page only proves invisibility to this client.
	filter := map[string]string{"id": id, "limit": "1"}
	if finish {
		filter["fields"] = "id,is_finished"
	} else {
		filter["fields_size"] = "mini"
	}
	type sessionPage struct {
		Count   *int         `json:"count"`
		Results []sessionAck `json:"results"`
		Code    string       `json:"code"`
	}
	// The SDK GET can outlive our wait. Bound it with the provider's request
	// pool, suppress concurrent probes for this UUID and discard late pages.
	page, err := callCore(ctx, p, func() (sessionPage, error) {
		var page sessionPage
		if _, busy := p.spool.visibilityChecks.LoadOrStore(id, struct{}{}); busy {
			return page, errFinalizationDeferred
		}
		defer p.spool.visibilityChecks.Delete(id)
		resp, err := p.client.Call(http.MethodGet, service.SessionListURL, nil, &page, filter)
		if err != nil || !directCoreJSON(resp) || resp.StatusCode != http.StatusOK {
			return page, errFinalizationDeferred
		}
		return page, nil
	}, nil)
	if err != nil || ctx.Err() != nil ||
		page.Code != "" || page.Count == nil || page.Results == nil || *page.Count != len(page.Results) {
		return errFinalizationDeferred
	}
	if len(page.Results) == 0 {
		return errSessionNotVisible
	}
	// A conditional PATCH also returns 404 for an already finished session.
	if finish && len(page.Results) == 1 && page.Results[0].ID == id && page.Results[0].Finished {
		return nil
	}
	return errFinalizationDeferred
}

func directCoreJSON(resp *http.Response) bool {
	if resp == nil || resp.Request == nil || resp.Request.Response != nil {
		return false
	}
	media, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	return strings.EqualFold(strings.TrimSpace(media), "application/json")
}

// Core resolves legacy object-storage keys using the UTC session start date.
func uploadPreparedReplay(path string, send func(file, target string) error) (int64, error) {
	if !strings.HasSuffix(path, model.SuffixCastGz) {
		return sessionreplay.Upload(path, send)
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	archive, err := gzip.NewReader(f)
	if err != nil {
		return 0, err
	}
	defer archive.Close()
	var header struct {
		Timestamp int64 `json:"timestamp"`
	}
	if err := json.NewDecoder(io.LimitReader(archive, 8<<10)).Decode(&header); err != nil {
		return 0, err
	}
	if header.Timestamp <= 0 {
		return 0, errors.New("invalid_replay_timestamp")
	}
	day := time.Unix(header.Timestamp, 0).UTC().Format(time.DateOnly)
	return info.Size(), send(path, day+"/"+filepath.Base(path))
}
