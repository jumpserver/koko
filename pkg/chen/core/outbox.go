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
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
	bolt "go.etcd.io/bbolt"
	bolterrors "go.etcd.io/bbolt/errors"
)

// A file represents a recoverable unit. Cleanup operations share one file so a
// process crash cannot persist only half the local intention to close a session.
type envelope struct {
	Version      int               `json:"version"`
	Command      *model.Command    `json:"command,omitempty"`
	CommandSaved bool              `json:"command_saved,omitempty"`
	Progress     *commandProgress  `json:"command_progress,omitempty"`
	Lifecycle    *lifecycleRequest `json:"lifecycle,omitempty"`
	Finish       *finishRequest    `json:"finish,omitempty"`
	Replay       *replayRequest    `json:"replay,omitempty"`
	TicketCancel *model.ReqInfo    `json:"ticket_cancel,omitempty"`
}

// One checkpoint per session. A restart may find both this checkpoint
// and the command file whose upload already succeeded.
type commandProgress struct {
	SessionID string `json:"session_id"`
	Amount    int64  `json:"amount"`
	LastFile  string `json:"last_file"`
	Finished  bool   `json:"finished,omitempty"`
}

type progressRetry struct {
	next     time.Time
	attempts int
}

const progressInterval = 30 * time.Second

func (r *progressRetry) backoff() {
	r.next = time.Now().Add(min(5*time.Minute, progressInterval<<min(r.attempts, 4)))
	r.attempts++
}

func progressFile(id string) string { return "count-" + id + ".json" }

func (o *outbox) progress(id string) (*commandProgress, error) {
	if !canonicalSessionID(id) {
		return nil, nil
	}
	entry, err := readEnvelope(filepath.Join(o.dir, progressFile(id)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || entry.Progress == nil || entry.Progress.SessionID != id {
		return nil, errors.New("invalid_command_progress")
	}
	return entry.Progress, nil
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
	CommandAmount    *int64 `json:"command_amount,omitempty"`
	AmountOnly       bool   `json:"amount_only,omitempty"`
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

// A held envelope still owns its recording, if any. With the worker
// stopped, remove only this suffix to return the record to ordinary delivery.
const heldReplaySuffix = ".session-not-visible"
const heldCommandSuffix = ".command-unconfirmed"

func (e *envelope) isRecoveredArchiveConfirmation() bool {
	r, f := e.Replay, e.Finish
	if r == nil || !r.Uploaded || r.Confirmed || !r.isArchive() ||
		f == nil || !f.Recovered || f.Connected || f.ConnectionFailed || f.SessionID != r.SessionID ||
		e.Command != nil || e.CommandSaved || e.Progress != nil || e.Lifecycle != nil || e.TicketCancel != nil {
		return false
	}
	return canonicalSessionID(r.SessionID)
}

func canonicalSessionID(sid string) bool {
	id, err := uuid.Parse(sid)
	return err == nil && id != uuid.Nil && id.String() == sid
}

// Only the remaining close operations of one connected session can share
// absence evidence. A successful step may already have been checkpointed.
func (e *envelope) isConnectedClose() bool {
	if e.Command != nil || e.CommandSaved || e.Progress != nil || e.TicketCancel != nil {
		return false
	}
	var sid string
	if f := e.Finish; f != nil {
		if !f.Connected || f.Recovered || f.ConnectionFailed || f.DateEnd <= 0 {
			return false
		}
		sid = f.SessionID
	}
	if l := e.Lifecycle; l != nil {
		if l.Event != model.AssetConnectFinished || connectionFailed(l.Reason) || (e.Finish != nil && l.SessionID != sid) {
			return false
		}
		sid = l.SessionID
	}
	if r := e.Replay; r != nil {
		if r.isArchive() || r.SessionID != sid || (!r.Confirmed && e.Finish == nil) {
			return false
		}
		if _, err := r.recordingDay(); err != nil {
			return false
		}
	}
	return canonicalSessionID(sid)
}

func (e *envelope) isSessionFinalization() bool {
	return e.isRecoveredArchiveConfirmation() || (e.isConnectedClose() && (e.Replay == nil || e.Replay.Uploaded))
}

var errLegacyOutbox = errors.New("existing Chen audit data belongs to an earlier deployment. Drain its pending commands, replays and session cleanup using that deployment before reusing CHEN_STATE_DIR")

type outbox struct {
	owner            *bolt.DB
	dir              string
	mu               sync.Mutex
	activeCommands   sync.Map // filenames being finalized, released on process exit
	visibilityChecks sync.Map // session IDs with an outstanding Core visibility request
	// Only the serialized flush retries standalone count checkpoints.
	progressRetry progressRetry
	progressAfter string
	rejected      map[string]progressRetry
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
	return &outbox{dir: dir, owner: owner, rejected: make(map[string]progressRetry)}, nil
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

func connectionFailed(reason string) bool {
	return reason == DatabaseTLSErrorCode || reason == model.ReasonErrConnectFailed.String()
}

func closeEnvelope(g *Grant, reason string, connected bool) envelope {
	result := envelope{Finish: &finishRequest{
		SessionID: g.ID, DateEnd: time.Now().Unix(), Connected: connected, CommandAmount: new(g.commandAmount.Load()),
	}}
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
	result.Finish.ConnectionFailed = !connected && connectionFailed(reason)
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

func (o *outbox) hold(path, suffix string) error {
	// The spool owner lock and serialized flush give us a single writer.
	held := path + suffix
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
	const progressLimit = 10
	remaining, after := progressLimit, p.spool.progressAfter
	now := time.Now()
	if now.Before(p.spool.progressRetry.next) {
		remaining = 0
	} else {
		p.spool.progressAfter = ""
	}
	for i, file := range files {
		if ctx.Err() != nil {
			return
		}
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		if _, active := p.spool.activeCommands.Load(file.Name()); active {
			continue
		}
		if strings.HasPrefix(file.Name(), "count-") {
			retry := p.spool.rejected[file.Name()]
			// After six client rejections keep the checkpoint for the next restart.
			if remaining == 0 || file.Name() <= after || retry.attempts >= 6 || now.Before(retry.next) {
				continue
			}
		}
		path := filepath.Join(p.spool.dir, file.Name())
		entry, err := readEnvelope(path)
		if errors.Is(err, os.ErrNotExist) {
			continue // Consumed with the close earlier in this flush.
		}
		if err != nil {
			p.report("audit_spool_file_invalid")
			continue
		}
		// Checkpoints sort after command/close envelopes. Retain the base
		// count until all outstanding commands have been uploaded.
		if c := entry.Progress; c != nil {
			if !canonicalSessionID(c.SessionID) || file.Name() != progressFile(c.SessionID) {
				p.report("audit_spool_file_invalid")
				continue
			}
			if blockedCommands[c.SessionID] {
				continue
			}
			if remaining == progressLimit {
				p.spool.progressRetry.next = time.Now().Add(progressInterval)
			}
			remaining--
		}
		commandSession := ""
		if entry.Command != nil {
			commandSession = entry.Command.SessionID
			if blockedCommands[commandSession] {
				continue
			}
		}
		eligibleForHold := entry.isSessionFinalization()
		lifecycle, finish := entry.Lifecycle, entry.Finish
		confirmed := entry.Replay != nil && entry.Replay.Confirmed
		var checkpoint *commandProgress
		if finish != nil {
			checkpoint, err = p.spool.progress(finish.SessionID)
			if err != nil {
				p.report("audit_spool_file_invalid")
				continue
			}
			if checkpoint != nil && (finish.CommandAmount == nil || *finish.CommandAmount != checkpoint.Amount) {
				// Persist the updated total with any deferred close.
				entry.Finish = new(*finish)
				entry.Finish.CommandAmount = &checkpoint.Amount
			}
		}
		err = p.deliver(ctx, &entry, file.Name(), config)
		if entry.Progress != nil {
			if p.spool.progressRetry.attempts > 0 {
				remaining = 0
			}
			// Resume after a full batch or an outage, even if early IDs keep failing.
			if remaining == 0 && i+1 < len(files) && strings.HasPrefix(files[i+1].Name(), "count-") {
				p.spool.progressAfter = file.Name()
			}
			if err != nil {
				p.report("audit_delivery_deferred")
				continue // The checkpoint itself has not changed.
			}
		}
		if entry.Command != nil && errors.Is(err, service.ErrCommandUnconfirmed) {
			// Keep the original audit file for reconciliation. A blind retry
			// against storage without event receipts could create a duplicate.
			if err := p.spool.hold(path, heldCommandSuffix); err != nil {
				p.report("audit_spool_checkpoint_failed")
				return
			}
			p.report("audit_command_unconfirmed")
			continue
		}
		if finish != nil && canonicalSessionID(finish.SessionID) {
			name := progressFile(finish.SessionID)
			p.spool.activeCommands.Delete(name)
			if f := entry.Finish; err == nil && f != nil && f.AmountOnly {
				// Persist the handoff before retiring the close. Keep LastFile so
				// a recovered command cannot increment the same count twice.
				if checkpoint == nil {
					checkpoint = &commandProgress{SessionID: f.SessionID, Amount: *f.CommandAmount}
				}
				checkpoint.Finished = true
				if err := p.spool.write(name, envelope{Progress: checkpoint}); err != nil {
					p.report("audit_spool_checkpoint_failed")
					return
				}
				entry.Finish = nil
			} else if entry.Finish != nil {
				// An unavailable replay store must not delay count recovery.
				if entry.Replay == nil || entry.Replay.Confirmed {
					blockedCommands[finish.SessionID] = true
				}
			} else if !blockedCommands[finish.SessionID] {
				delete(p.spool.rejected, name)
				if err := os.Remove(filepath.Join(p.spool.dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
					p.report("audit_spool_remove_failed")
				}
			}
		}
		if err != nil {
			// Keep the original bytes when nothing changed (including old
			// archives with omitted paths). Persist progress before any rename.
			progress := lifecycle != entry.Lifecycle || finish != entry.Finish ||
				(entry.Replay != nil && confirmed != entry.Replay.Confirmed)
			if !eligibleForHold || progress {
				p.spool.mu.Lock()
				writeErr := p.spool.write(file.Name(), entry)
				p.spool.mu.Unlock()
				if writeErr != nil {
					p.report("audit_spool_checkpoint_failed")
					eligibleForHold = false
				}
			}
			if eligibleForHold && err == errSessionNotVisible && ctx.Err() == nil {
				if err := p.spool.hold(path, heldReplaySuffix); err != nil {
					p.report("audit_spool_checkpoint_failed")
				} else if entry.isRecoveredArchiveConfirmation() {
					p.report("audit_recovered_legacy_replay_held")
				} else {
					p.report("audit_session_finalization_held")
				}
				continue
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
