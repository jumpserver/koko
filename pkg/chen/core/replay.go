package core

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jumpserver/koko/pkg/asciinema"
	"github.com/jumpserver/koko/pkg/replay"
)

// Replay contains the SQL and the masked result content supplied by the
// execution owner. Command audit retains its separate status summary.
type replayStore struct {
	legacyDir     string
	recordingsDir string
	mu            sync.Mutex
	transfer      *replayTransfer // accessed only by the serialized outbox flush
}

var replaySessionID = regexp.MustCompile(`^[a-zA-Z0-9-]{1,64}$`)

func newReplayStore(outboxDir, legacyDir string) (*replayStore, error) {
	root, err := filepath.Abs(outboxDir)
	if err != nil {
		return nil, err
	}
	if legacyDir == "" {
		legacyDir = filepath.Join(root, "replays")
	}
	legacyDir, err = filepath.Abs(legacyDir)
	if err != nil {
		return nil, err
	}
	recordingsDir := filepath.Join(root, replay.SessionRecordingsDir)
	if legacyDir == recordingsDir {
		return nil, errors.New("overlapping_replay_directories")
	}
	for _, path := range []string{legacyDir, recordingsDir} {
		if err := os.MkdirAll(path, 0700); err != nil {
			return nil, err
		}
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() {
			return nil, errors.New("invalid_replay_directory")
		}
		if err := os.Chmod(path, 0700); err != nil {
			return nil, err
		}
	}
	return &replayStore{legacyDir: legacyDir, recordingsDir: recordingsDir}, nil
}

func replayStart(g *Grant) time.Time {
	if g.session != nil && !g.session.DateStart.IsZero() {
		return g.session.DateStart.Time
	}
	return g.created
}

func isReplayDay(name string) bool {
	_, err := time.Parse(time.DateOnly, name)
	return err == nil
}

var errInvalidReplayPath = errors.New("invalid_replay_path")

func (req *replayRequest) isArchive() bool { return req.Path == req.SessionID+".cast.gz" }

// recordingDay validates the session's relative path. Legacy archives have no date directory.
func (req *replayRequest) recordingDay() (string, error) {
	if !replaySessionID.MatchString(req.SessionID) {
		return "", errInvalidReplayPath
	}
	if req.isArchive() {
		return "", nil
	}
	relative, ok := strings.CutPrefix(req.Path, replay.SessionRecordingsDir+"/")
	day, id, dated := strings.Cut(relative, "/")
	if !ok || !dated || !isReplayDay(day) || id != req.SessionID {
		return "", errInvalidReplayPath
	}
	return day, nil
}

func (r *replayStore) diskPath(req *replayRequest) (string, error) {
	day, err := req.recordingDay()
	if err != nil {
		return "", err
	}
	if day == "" {
		return filepath.Join(r.legacyDir, req.Path), nil
	}
	if info, err := os.Lstat(r.recordingsDir); err == nil && !info.IsDir() {
		return "", errors.New("invalid_v5_replay_directory")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	parent := filepath.Join(r.recordingsDir, day)
	info, err := os.Lstat(parent)
	if err == nil && !info.IsDir() {
		return "", errors.New("invalid_replay_date_directory")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return filepath.Join(parent, req.SessionID), nil
}

func (r *replayStore) start(g *Grant) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Core serializes session starts at whole-second precision for command seeks.
	start := replayStart(g).Truncate(time.Second)
	relative := start.UTC().Format(time.DateOnly) + "/" + g.ID
	dir, err := r.diskPath(&replayRequest{SessionID: g.ID, Path: replay.SessionRecordingsDir + "/" + relative})
	if err != nil {
		return err
	}
	dayDir := filepath.Dir(dir)
	if err := os.MkdirAll(dayDir, 0700); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	if err := replay.SaveSessionLabels(dir, g.session); err != nil {
		_ = os.RemoveAll(dir)
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, g.ID+".cast"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		_ = os.RemoveAll(dir)
		return err
	}
	g.replayEpoch = start
	var frame bytes.Buffer
	writer := asciinema.NewWriter(&frame, asciinema.WithTimestamp(g.replayEpoch), asciinema.WithWidth(replayWidth),
		asciinema.WithHeight(32), asciinema.WithTitle("Chen session"), asciinema.WithEnvShell("chen"))
	err = writer.WriteHeader()
	if err == nil {
		err = writer.WriteStdout(0, []byte(replayLine(g.replayEpoch, 0, "1", "Session opened  ·  UTC")+"\r\n"))
	}
	if err == nil {
		err = writer.WriteMarker(0, "Session opened")
	}
	if err == nil {
		_, err = f.Write(frame.Bytes())
	}
	err = errors.Join(err, f.Sync(), f.Close(), syncDirectory(dir), syncDirectory(dayDir), syncDirectory(r.recordingsDir), syncDirectory(filepath.Dir(r.recordingsDir)))
	if err != nil {
		_ = os.RemoveAll(dir)
		return err
	}
	g.replayPath = relative
	g.replayOpen = true
	return nil
}

func (r *replayStore) event(g *Grant, record AuditRecord, begin bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !g.replayOpen {
		return errors.Join(ErrAuditDisk, errors.New("replay_not_open"))
	}
	e := record.Replay
	when := record.FinishedAt
	if when.IsZero() || begin {
		when = time.Now()
	}
	record.FinishedAt = when
	// Concurrent workers can complete in a different order from lock acquisition.
	// Never backdate a frame past text already visible in the terminal.
	elapsed := max(g.replayElapsed, when.Sub(g.replayEpoch))
	at := g.replayEpoch.Add(elapsed)
	ref := e.sequence
	if begin {
		ref = g.replaySequence + 1
	}
	text, marker, inline := replayFrame(g, record, at, ref, begin)
	marker = replayExcerpt(strings.Join(strings.Fields(marker), " "), 144, "…")
	if err := r.appendFrame(g, elapsed, text, marker); err != nil {
		return errors.Join(ErrAuditDisk, err)
	}
	g.replayInline = inline
	if begin {
		g.replaySequence, e.sequence, e.started = ref, ref, when
	}
	return nil
}

// Caller holds r.mu. One append writes the text and its optional seek marker
// together. Both have the same session-relative timestamp.
func (r *replayStore) appendFrame(g *Grant, elapsed time.Duration, text, marker string) error {
	var frame bytes.Buffer
	writer := asciinema.NewWriter(&frame)
	text = strings.ReplaceAll(strings.TrimRight(text, "\n"), "\n", "\r\n") + "\r\n"
	if err := writer.WriteStdout(elapsed.Seconds(), []byte(text)); err != nil {
		return err
	}
	if marker != "" {
		if err := writer.WriteMarker(elapsed.Seconds(), marker); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(filepath.Join(r.recordingsDir, g.replayPath, g.ID+".cast"), os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(frame.Bytes())
	if err = errors.Join(err, f.Sync(), f.Close()); err == nil {
		g.replayElapsed = elapsed
	}
	return err
}

// Seal the journal once. The outbox packages it after the close is durable.
func (r *replayStore) disconnect(g *Grant, connected bool, reason string) (*replayRequest, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if g.replayPath == "" {
		return nil, nil
	}
	req := &replayRequest{SessionID: g.ID, Path: replay.SessionRecordingsDir + "/" + g.replayPath}
	if !g.replayOpen {
		return req, nil // Retry after the close envelope could not be persisted.
	}
	label := "Disconnected"
	if !connected {
		label = "Session closed before database connection"
	}
	elapsed := max(g.replayElapsed, time.Since(g.replayEpoch))
	if err := r.appendFrame(g, elapsed, replayLine(g.replayEpoch.Add(elapsed), 0, "1", label+"  "+g.replayText(reason)), ""); err != nil {
		return nil, err
	}
	g.replayOpen = false
	return req, nil
}

// Pre-V5 recordings use one flat archive. Prefer the existing gzip bytes;
// an interrupted legacy session may still need its original compression step.
func (r *replayStore) legacyArchive(id string) (string, error) {
	path := filepath.Join(r.legacyDir, id+".cast")
	archive := path + ".gz"
	if _, err := os.Stat(archive); !errors.Is(err, os.ErrNotExist) {
		return archive, err
	}
	src, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer src.Close()
	dst, err := os.CreateTemp(r.legacyDir, ".compress-")
	if err != nil {
		return "", err
	}
	defer os.Remove(dst.Name())
	w := gzip.NewWriter(dst)
	_, copyErr := io.Copy(w, src)
	if err := errors.Join(copyErr, w.Close(), dst.Sync(), dst.Close()); err != nil {
		return "", err
	}
	if err := os.Rename(dst.Name(), archive); err != nil {
		return "", err
	}
	return archive, syncDirectory(r.legacyDir)
}

func (r *replayStore) prepare(req *replayRequest) (string, error) {
	dir, err := r.diskPath(req)
	if err != nil {
		return "", err
	}
	if req.isArchive() {
		return r.legacyArchive(req.SessionID)
	}
	return dir, asciinema.PrepareReplay(dir)
}

// Recover locally durable casts after an unclean process exit. Existing outbox
// entries own their files already; do not enqueue a second upload for them.
func (p *CoreProvider) recoverReplays() error {
	pending := map[string]bool{}
	entries, err := os.ReadDir(p.spool.dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		held := strings.HasSuffix(entry.Name(), ".json"+heldReplaySuffix)
		if entry.IsDir() || (!held && !strings.HasSuffix(entry.Name(), ".json")) {
			continue
		}
		e, err := readEnvelope(filepath.Join(p.spool.dir, entry.Name()))
		if held && (err != nil || !e.isRecoveredArchiveConfirmation()) {
			// Keep the unreadable record for inspection. Only a valid hold owns
			// a path; ordinary orphan recovery and unrelated audit must continue.
			p.report("audit_held_legacy_replay_invalid")
			continue
		}
		if errors.Is(err, errInvalidReplayPath) {
			p.report("audit_spool_file_invalid")
			continue
		}
		if err != nil {
			return err
		}
		if e.Replay != nil {
			pending[e.Replay.Path] = true
		}
	}
	entries, err = os.ReadDir(p.replays.legacyDir)
	if err != nil {
		return err
	}
	if err := p.spool.claimReplays(entries); err != nil {
		return err
	}
	enqueue := func(id, path string, entry os.DirEntry) error {
		if pending[path] {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		end := info.ModTime()
		req := &replayRequest{SessionID: id, Path: path}
		if req.isArchive() {
			if _, err := p.replays.legacyArchive(id); err != nil {
				return err
			}
		} else {
			end = replay.LastActivity(filepath.Join(p.spool.dir, path), end)
		}
		finish := &finishRequest{SessionID: id, DateEnd: end.Unix(), Recovered: true}
		if err := p.spool.put(envelope{Replay: req, Finish: finish}); err != nil {
			return err
		}
		pending[path] = true
		return nil
	}
	days, err := os.ReadDir(p.replays.recordingsDir)
	if err != nil {
		return err
	}
	for _, day := range days {
		if !day.IsDir() || !isReplayDay(day.Name()) {
			continue
		}
		sessions, err := os.ReadDir(filepath.Join(p.replays.recordingsDir, day.Name()))
		if err != nil {
			return err
		}
		for _, session := range sessions {
			id := session.Name()
			if session.IsDir() && replaySessionID.MatchString(id) {
				path := replay.SessionRecordingsDir + "/" + day.Name() + "/" + id
				if err := enqueue(id, path, session); err != nil {
					return err
				}
			}
		}
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || (!strings.HasSuffix(name, ".cast") && !strings.HasSuffix(name, ".cast.gz")) {
			continue
		}
		id := strings.TrimSuffix(strings.TrimSuffix(name, ".gz"), ".cast")
		if !replaySessionID.MatchString(id) {
			return errors.New("invalid_replay_session_id")
		}
		if err := enqueue(id, id+".cast.gz", entry); err != nil {
			return err
		}
	}
	return nil
}

func (r *replayStore) remove(req *replayRequest) error {
	path, err := r.diskPath(req)
	if err != nil {
		return err
	}
	if req.isArchive() {
		for _, file := range []string{path, strings.TrimSuffix(path, ".gz")} {
			if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	} else if err := os.RemoveAll(path); err != nil {
		return err
	}
	err = syncDirectory(filepath.Dir(path))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
