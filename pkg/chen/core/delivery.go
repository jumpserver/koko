package core

import (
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

	"github.com/jumpserver-dev/sdk-go/common"
	"github.com/jumpserver-dev/sdk-go/model"
	"github.com/jumpserver-dev/sdk-go/service"
	"github.com/jumpserver/koko/pkg/proxy"
	"github.com/jumpserver/koko/pkg/proxy/recorderstorage"
	sessionreplay "github.com/jumpserver/koko/pkg/replay"
)

// The configuration is loaded once per flush so newly selected storage takes
// effect and several commands can be delivered with a single Core config read.
func (p *CoreProvider) deliver(ctx context.Context, e *envelope, config func() (model.TerminalConfig, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var pending error
	if e.Replay != nil && !e.Replay.Confirmed {
		pending = p.deliverReplay(ctx, e.Replay, config)
	}
	if err := ctx.Err(); err != nil {
		return err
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
			conf, err := config()
			if err != nil {
				return err
			}
			storage := proxy.NewCommandStorage(p.client, &conf)
			err = storage.BulkSave(commands)
			if err != nil && storage.TypeName() != "server" {
				err = p.client.PushSessionCommand(commands)
			}
			if err != nil {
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
		data := map[string]any{"is_finished": true, "date_end": common.ParseUnixTime(f.DateEnd), "is_success": f.Connected}
		if f.ConnectionFailed {
			data["error_reason"] = model.SessionReplayErrConnectFailed
		}
		resp, err := p.client.Call(http.MethodPatch, fmt.Sprintf(service.SessionDetailURL, f.SessionID), data, nil)
		// A compensating finish is also queued if session creation had an
		// unknown outcome. A missing session has no remaining Core resource.
		if err != nil && (resp == nil || resp.StatusCode != http.StatusNotFound) {
			pending = errors.Join(pending, err)
		} else {
			e.Finish = nil
		}
	}
	return pending
}

type replayTransfer struct {
	done    chan struct{}
	request replayRequest
	err     error
}

// SDK and object-storage uploads have no request context. A single transfer
// stays owned until its final result is collected, even across flush timeouts.
// A slow upload therefore neither blocks command delivery nor starts copies.
func (p *CoreProvider) deliverReplay(ctx context.Context, replay *replayRequest, config func() (model.TerminalConfig, error)) error {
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
			transfer.err = p.uploadReplay(&transfer.request, config)
		}()
	}
	if transfer.request.replayKey != replay.replayKey {
		return errors.New("another_replay_upload_in_progress")
	}
	timeout, cancel := context.WithTimeout(ctx, p.options.RequestTimeout)
	defer cancel()
	select {
	case <-transfer.done:
		*replay = transfer.request
		p.replays.transfer = nil
		return transfer.err
	case <-timeout.Done():
		return timeout.Err()
	}
}

func (p *CoreProvider) uploadReplay(replay *replayRequest, config func() (model.TerminalConfig, error)) error {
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
		path, err := p.replays.prepare(replay.replayKey)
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
	if _, err := p.client.FinishReplyWithSize(replay.SessionID, replay.Size); err != nil {
		return err
	}
	replay.Confirmed = true
	return nil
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
