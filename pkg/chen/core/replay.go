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

func (k replayKey) isArchive() bool { return k.Path == k.SessionID+".cast.gz" }

// Validate persisted paths before opening or removing them. A date bucket
// itself must never be treated as an undated session directory.
func (r *replayStore) diskPath(k replayKey) (string, error) {
	root := r.legacyDir
	if !replaySessionID.MatchString(k.SessionID) {
		return "", errors.New("invalid_replay_session_id")
	}
	if k.isArchive() || (k.Path == k.SessionID && k.Path != replay.NestedV5Dir && !isReplayDay(k.Path)) {
		return filepath.Join(root, k.Path), nil
	}
	path := k.Path
	if relative, ok := strings.CutPrefix(path, replay.SessionRecordingsDir+"/"); ok {
		root, path = r.recordingsDir, relative
	} else if relative, ok := strings.CutPrefix(path, replay.NestedV5Dir+"/"); ok {
		path = relative
		root = filepath.Join(root, replay.NestedV5Dir)
	}
	if root != r.legacyDir {
		if info, err := os.Lstat(root); err == nil && !info.IsDir() {
			return "", errors.New("invalid_v5_replay_directory")
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	day, id, ok := strings.Cut(path, "/")
	if !ok || !isReplayDay(day) || id != k.SessionID {
		return "", errors.New("invalid_replay_path")
	}
	parent := filepath.Join(root, day)
	info, err := os.Lstat(parent)
	if err == nil && !info.IsDir() {
		return "", errors.New("invalid_replay_date_directory")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return filepath.Join(parent, id), nil
}

func (r *replayStore) start(g *Grant) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Core serializes session starts at whole-second precision for command seeks.
	start := replayStart(g).Truncate(time.Second)
	relative := start.UTC().Format(time.DateOnly) + "/" + g.ID
	key := replayKey{SessionID: g.ID, Path: replay.SessionRecordingsDir + "/" + relative}
	dir, err := r.diskPath(key)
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
	req := &replayRequest{replayKey: replayKey{SessionID: g.ID, Path: replay.SessionRecordingsDir + "/" + g.replayPath}}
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

func (r *replayStore) prepare(key replayKey) (string, error) {
	dir, err := r.diskPath(key)
	if err != nil {
		return "", err
	}
	if key.isArchive() {
		return r.legacyArchive(key.SessionID)
	}
	return dir, asciinema.PrepareReplay(dir)
}

// Older outbox entries recorded only a session ID. They may own an undated V5
// directory instead of a flat archive, but never a dated recording.
func (r *replayStore) resolveOldRequest(req *replayRequest) error {
	id := req.SessionID
	req.Path = id + ".cast.gz"
	archive, err := r.diskPath(req.replayKey)
	if err != nil {
		return err
	}
	for _, file := range []string{archive, strings.TrimSuffix(archive, ".gz")} {
		if _, err := os.Lstat(file); !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if id != replay.NestedV5Dir && !isReplayDay(id) {
		info, err := os.Lstat(filepath.Join(r.legacyDir, id))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if info != nil && info.IsDir() {
			req.Path = id
		}
	}
	return nil
}

// Recover locally durable casts after an unclean process exit. Existing outbox
// entries own their files already; do not enqueue a second upload for them.
func (p *CoreProvider) recoverReplays() error {
	pending := map[replayKey]bool{}
	bindings := map[string]envelope{}
	entries, err := os.ReadDir(p.spool.dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		e, err := readEnvelope(filepath.Join(p.spool.dir, entry.Name()))
		if err != nil {
			return err
		}
		if e.Replay != nil {
			if e.Replay.Path == "" {
				if err := p.replays.resolveOldRequest(e.Replay); err != nil {
					return err
				}
				bindings[entry.Name()] = e
			}
			pending[e.Replay.replayKey] = true
		}
	}
	entries, err = os.ReadDir(p.replays.legacyDir)
	if err != nil {
		return err
	}
	if err := p.spool.claimReplays(entries); err != nil {
		return err
	}
	// Bind old checkpoints only after the full queue and its ownership are verified.
	for name, e := range bindings {
		if err := p.spool.write(name, e); err != nil {
			return err
		}
	}
	enqueue := func(key replayKey) error {
		if pending[key] {
			return nil
		}
		if key.isArchive() {
			if _, err := p.replays.legacyArchive(key.SessionID); err != nil {
				return err
			}
		}
		request := &replayRequest{replayKey: key}
		if err := p.spool.put(envelope{Replay: request, Finish: &finishRequest{SessionID: key.SessionID, DateEnd: time.Now().Unix()}}); err != nil {
			return err
		}
		pending[key] = true
		return nil
	}
	enqueueDay := func(dir, dayPath string) error {
		sessions, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, session := range sessions {
			if session.IsDir() && replaySessionID.MatchString(session.Name()) {
				if err := enqueue(replayKey{SessionID: session.Name(), Path: dayPath + "/" + session.Name()}); err != nil {
					return err
				}
			}
		}
		return nil
	}
	enqueueDays := func(root, prefix string) error {
		days, err := os.ReadDir(root)
		if err != nil {
			return err
		}
		for _, day := range days {
			if day.IsDir() && isReplayDay(day.Name()) {
				if err := enqueueDay(filepath.Join(root, day.Name()), prefix+"/"+day.Name()); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := enqueueDays(p.replays.recordingsDir, replay.SessionRecordingsDir); err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(p.replays.legacyDir, name)
		switch {
		case entry.IsDir() && name == replay.NestedV5Dir:
			if err := enqueueDays(path, name); err != nil {
				return err
			}
		case entry.IsDir() && isReplayDay(name):
			if err := enqueueDay(path, name); err != nil {
				return err
			}
		case entry.IsDir() && replaySessionID.MatchString(name):
			if err := enqueue(replayKey{SessionID: name, Path: name}); err != nil {
				return err
			}
		case entry.Type().IsRegular() && (strings.HasSuffix(name, ".cast") || strings.HasSuffix(name, ".cast.gz")):
			id := strings.TrimSuffix(strings.TrimSuffix(name, ".gz"), ".cast")
			if !replaySessionID.MatchString(id) {
				return errors.New("invalid_replay_session_id")
			}
			if err := enqueue(replayKey{SessionID: id, Path: id + ".cast.gz"}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *replayStore) remove(key replayKey) error {
	path, err := r.diskPath(key)
	if err != nil {
		return err
	}
	if key.isArchive() {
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
