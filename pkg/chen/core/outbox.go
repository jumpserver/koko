package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jumpserver-dev/sdk-go/model"
	bolt "go.etcd.io/bbolt"
	bolterrors "go.etcd.io/bbolt/errors"
)

// A file represents a recoverable unit. Cleanup operations share one file so a
// process crash cannot persist only half the local intention to close a session.
type envelope struct {
	Version      int               `json:"version"`
	Command      *model.Command    `json:"command,omitempty"`
	CommandSaved bool              `json:"command_saved,omitempty"`
	Lifecycle    *lifecycleRequest `json:"lifecycle,omitempty"`
	Finish       *finishRequest    `json:"finish,omitempty"`
	Replay       *replayRequest    `json:"replay,omitempty"`
	TicketCancel *model.ReqInfo    `json:"ticket_cancel,omitempty"`
}

type lifecycleRequest struct {
	SessionID string               `json:"session_id"`
	Event     model.LifecycleEvent `json:"event"`
	Reason    string               `json:"reason,omitempty"`
}

type finishRequest struct {
	Recovered        bool   `json:"recovered,omitempty"`
	SessionID        string `json:"session_id"`
	DateEnd          int64  `json:"date_end"`
	Connected        bool   `json:"connected"`
	ConnectionFailed bool   `json:"connection_failed,omitempty"`
}

type replayRequest struct {
	SessionID string `json:"session_id"`
	// V5 directories start with session_recordings/. Legacy archives use their filename.
	Path      string `json:"path,omitempty"`
	Uploaded  bool   `json:"uploaded,omitempty"`
	Confirmed bool   `json:"confirmed,omitempty"`
	Size      int64  `json:"size,omitempty"`
}

const nativeOutboxVersion = 2

// The unchanged envelope owns both legacy files while held. With the worker
// stopped, remove only this suffix to return the record to ordinary delivery.
const heldReplaySuffix = ".session-not-visible"

func (e *envelope) isRecoveredArchiveConfirmation() bool {
	r, f := e.Replay, e.Finish
	if r == nil || !r.Uploaded || r.Confirmed || !r.isArchive() ||
		f == nil || !f.Recovered || f.Connected || f.ConnectionFailed || f.SessionID != r.SessionID ||
		e.Command != nil || e.CommandSaved || e.Lifecycle != nil || e.TicketCancel != nil {
		return false
	}
	id, err := uuid.Parse(r.SessionID)
	return err == nil && id != uuid.Nil && id.String() == r.SessionID
}

var errLegacyOutbox = errors.New("existing Chen audit data belongs to an earlier deployment. Drain its pending commands, replays and session cleanup using that deployment before reusing CHEN_STATE_DIR")

type outbox struct {
	owner *bolt.DB
	dir   string
	mu    sync.Mutex
}

func newOutbox(dir string) (*outbox, error) {
	if err := PrepareAuditDirectory(dir); err != nil {
		return nil, err
	}
	ownerPath := filepath.Join(dir, ".koko-owner.db")
	if info, err := os.Lstat(ownerPath); err == nil && !info.Mode().IsRegular() {
		return nil, errors.New("invalid_audit_spool_owner_file")
	}
	// The existing bbolt store supplies a crash-released exclusive file lock
	// and a durable marker distinguishing native replays from pre-migration casts.
	owner, err := bolt.Open(ownerPath, 0600, &bolt.Options{Timeout: 100 * time.Millisecond})
	if errors.Is(err, bolterrors.ErrTimeout) {
		return nil, errors.New("Chen audit state is already in use by another KoKo instance")
	}
	if err != nil {
		return nil, errors.Join(ErrAuditDisk, err)
	}
	return &outbox{dir: dir, owner: owner}, nil
}

// PrepareAuditDirectory ensures the audit store is private and can persist records
// before a provider starts accepting queries.
func PrepareAuditDirectory(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return errors.New("audit_spool_directory_required")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return errors.Join(ErrAuditDisk, err)
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("invalid_audit_spool_directory")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return errors.Join(ErrAuditDisk, err)
	}
	// Check write/fsync ability at startup, before accepting any query.
	probe, err := os.CreateTemp(dir, ".probe-")
	if err != nil {
		return errors.Join(ErrAuditDisk, err)
	}
	err = probe.Sync()
	err = errors.Join(err, probe.Close(), os.Remove(probe.Name()), syncDirectory(dir))
	if err != nil {
		return errors.Join(ErrAuditDisk, err)
	}
	return nil
}

func (o *outbox) close() error { return o.owner.Close() }

func (o *outbox) claimReplays(replayFiles []os.DirEntry) error {
	return o.owner.Update(func(tx *bolt.Tx) error {
		bucket := []byte("native-outbox-v2")
		if tx.Bucket(bucket) != nil {
			return nil
		}
		for _, file := range replayFiles {
			if strings.HasSuffix(file.Name(), ".cast") || strings.HasSuffix(file.Name(), ".cast.gz") {
				return errLegacyOutbox
			}
		}
		_, err := tx.CreateBucket(bucket)
		return err
	})
}

// A previous Chen deployment used different command and cleanup fields in
// version 1. Reject it before decoding into native SDK models.
func readEnvelope(path string) (envelope, error) {
	var entry envelope
	info, err := os.Lstat(path)
	if err != nil {
		return entry, err
	}
	if !info.Mode().IsRegular() || info.Size() > 16<<20 {
		return entry, errors.New("audit_spool_file_invalid")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return entry, err
	}
	var header struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return entry, err
	}
	switch header.Version {
	case 1:
		return entry, errLegacyOutbox
	case nativeOutboxVersion:
		if err := json.Unmarshal(data, &entry); err != nil {
			return entry, err
		}
	default:
		return entry, fmt.Errorf("unsupported Chen audit outbox version %d", header.Version)
	}
	if req := entry.Replay; req != nil {
		// Before V5 the outbox stored only the session ID for its flat cast archive.
		if req.Path == "" {
			req.Path = req.SessionID + ".cast.gz"
		}
		_, err := req.recordingDay()
		return entry, err
	}
	return entry, nil
}

func closeEnvelope(g *Grant, reason string, connected bool) envelope {
	result := envelope{Finish: &finishRequest{SessionID: g.ID, DateEnd: time.Now().Unix(), Connected: connected}}
	if connected {
		switch reason {
		case ErrRevoked.Error():
			reason = model.ReasonErrPermissionExpired.String()
		case "user_closed":
			reason = model.ReasonErrUserClose.String()
		case "", "server_shutdown", ErrClosed.Error():
			reason = model.ReasonErrConnectDisconnect.String()
		}
	}
	result.Finish.ConnectionFailed = !connected && (reason == DatabaseTLSErrorCode || reason == model.ReasonErrConnectFailed.String())
	if connected || result.Finish.ConnectionFailed {
		result.Lifecycle = &lifecycleRequest{SessionID: g.ID, Event: model.AssetConnectFinished, Reason: reason}
	}
	return result
}

func (o *outbox) put(value envelope) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	id, err := uuid.NewRandom()
	if err != nil {
		return err
	}
	name := fmt.Sprintf("%020d-%s.json", time.Now().UnixNano(), id)
	return o.write(name, value)
}

func (o *outbox) write(name string, value envelope) error {
	value.Version = nativeOutboxVersion
	return WriteAuditJSON(o.dir, name, value)
}

// WriteAuditJSON syncs the private record and its directory before returning.
func WriteAuditJSON(dir, name string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".pending-")
	if err != nil {
		return err
	}
	temp := file.Name()
	defer os.Remove(temp)
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(temp, filepath.Join(dir, name)); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func (o *outbox) holdReplay(path string) error {
	// The spool owner lock and serialized flush give us a single writer.
	held := path + heldReplaySuffix
	if _, err := os.Lstat(held); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return os.ErrExist
		}
		return err
	}
	if err := os.Rename(path, held); err != nil {
		return err
	}
	return syncDirectory(o.dir)
}

func syncDirectory(dir string) error {
	file, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer file.Close()
	return file.Sync()
}

func (p *CoreProvider) flush(ctx context.Context) {
	p.flushMu.Lock()
	defer p.flushMu.Unlock()
	files, err := os.ReadDir(p.spool.dir) // sorted filenames preserve local order.
	if err != nil {
		p.report("audit_spool_read_failed")
		return
	}
	config := sync.OnceValues(p.client.GetTerminalConfig)
	blockedCommands := make(map[string]bool)
	for _, file := range files {
		if ctx.Err() != nil {
			return
		}
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		path := filepath.Join(p.spool.dir, file.Name())
		entry, err := readEnvelope(path)
		if err != nil {
			p.report("audit_spool_file_invalid")
			continue
		}
		commandSession := ""
		if entry.Command != nil {
			commandSession = entry.Command.SessionID
			if blockedCommands[commandSession] {
				continue
			}
		}
		eligibleForHold := entry.isRecoveredArchiveConfirmation()
		if err := p.deliver(ctx, &entry, config); err != nil {
			if eligibleForHold && !entry.Replay.Confirmed {
				// No upload or other audit work was pending. Preserve the exact
				// legacy JSON (including omitted fields) across confirmation retries.
				if !errors.Is(err, errRecoveredSessionNotVisible) {
					p.report("audit_delivery_deferred")
				} else if err := p.spool.holdReplay(path); err != nil {
					p.report("audit_spool_checkpoint_failed")
				} else {
					p.report("audit_recovered_legacy_replay_held")
				}
				continue
			}
			// Successful sub-operations are checkpointed. Unknown remote outcomes
			// may be retried when Core accepted a request but its response was lost.
			p.spool.mu.Lock()
			writeErr := p.spool.write(file.Name(), entry)
			p.spool.mu.Unlock()
			if writeErr != nil {
				p.report("audit_spool_checkpoint_failed")
			}
			p.report("audit_delivery_deferred")
			// Preserve this session's command order while allowing unrelated
			// sessions and resource cleanup to make progress during an outage.
			if commandSession != "" {
				blockedCommands[commandSession] = true
			}
			continue
		}
		if entry.Replay != nil {
			// Commit the remote confirmation before unlinking either replay file.
			// A restart can finish local cleanup even if both files are already gone.
			if err := p.spool.write(file.Name(), entry); err != nil {
				p.report("audit_spool_checkpoint_failed")
				return
			}
			if err := p.replays.remove(entry.Replay); err != nil {
				p.report("audit_replay_cleanup_deferred")
				continue
			}
		}
		if err := os.Remove(path); err != nil {
			p.report("audit_spool_remove_failed")
			return
		}
		if err := syncDirectory(p.spool.dir); err != nil {
			p.report("audit_spool_sync_failed")
			return
		}
	}
}
