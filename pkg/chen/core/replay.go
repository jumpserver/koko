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
)

// Replay contains the SQL and the masked result content supplied by the
// execution owner. Command audit retains its separate status summary.
type replayStore struct {
	dir      string
	mu       sync.Mutex
	transfer *replayTransfer // accessed only by the serialized outbox flush
}

var replaySessionID = regexp.MustCompile(`^[a-zA-Z0-9-]{1,64}$`)

func newReplayStore(dir string) (*replayStore, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("invalid_replay_directory")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return nil, err
	}
	return &replayStore{dir: dir}, nil
}

func (r *replayStore) start(g *Grant) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !replaySessionID.MatchString(g.ID) {
		return errors.New("invalid_replay_session_id")
	}
	f, err := os.OpenFile(filepath.Join(r.dir, g.ID+".cast"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	// The SDK serializes Core's session start at whole-second precision. Use
	// the same epoch for the header, cast markers and command history seeks.
	g.replayEpoch = g.created.Truncate(time.Second)
	if g.session != nil && !g.session.DateStart.IsZero() {
		g.replayEpoch = g.session.DateStart.Time.Truncate(time.Second)
	}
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
	err = errors.Join(err, f.Sync(), f.Close(), syncDirectory(r.dir))
	g.replayOpen = err == nil
	return err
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
	f, err := os.OpenFile(filepath.Join(r.dir, g.ID+".cast"), os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(frame.Bytes())
	if err = errors.Join(err, f.Sync(), f.Close()); err == nil {
		g.replayElapsed = elapsed
	}
	return err
}

// The close path may retry after compression or outbox persistence fails.
func (r *replayStore) disconnect(g *Grant, connected bool, reason string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !g.replayOpen {
		return nil // Initialization can also fail before a cast exists.
	}
	label := "Disconnected"
	if !connected {
		label = "Session closed before database connection"
	}
	elapsed := max(g.replayElapsed, time.Since(g.replayEpoch))
	if err := r.appendFrame(g, elapsed, replayLine(g.replayEpoch.Add(elapsed), 0, "1", label+"  "+g.replayText(reason)), ""); err != nil {
		return err
	}
	g.replayOpen = false
	return nil
}

func (r *replayStore) finish(id string) (*replayRequest, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !replaySessionID.MatchString(id) {
		return nil, errors.New("invalid_replay_session_id")
	}
	path := filepath.Join(r.dir, id+".cast")
	gzPath := path + ".gz"
	if _, err := os.Stat(gzPath); err == nil {
		return &replayRequest{SessionID: id}, nil
	}
	src, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} // Failed before replay initialization.
	if err != nil {
		return nil, err
	}
	defer src.Close()
	dst, err := os.CreateTemp(r.dir, ".compress-")
	if err != nil {
		return nil, err
	}
	defer os.Remove(dst.Name())
	w := gzip.NewWriter(dst)
	_, copyErr := io.Copy(w, src)
	err = errors.Join(copyErr, w.Close(), dst.Sync(), dst.Close())
	if err != nil {
		return nil, err
	}
	if err := os.Rename(dst.Name(), gzPath); err != nil {
		return nil, err
	}
	if err := syncDirectory(r.dir); err != nil {
		return nil, err
	}
	// Keep both files until Core acknowledges the uploaded replay.
	return &replayRequest{SessionID: id}, nil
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
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		e, err := readEnvelope(filepath.Join(p.spool.dir, entry.Name()))
		if err != nil {
			return err
		}
		if e.Replay != nil {
			pending[e.Replay.SessionID] = true
		}
	}
	entries, err = os.ReadDir(p.replays.dir)
	if err != nil {
		return err
	}
	if err := p.spool.claimReplays(entries); err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || (!strings.HasSuffix(name, ".cast") && !strings.HasSuffix(name, ".cast.gz")) {
			continue
		}
		id := strings.TrimSuffix(strings.TrimSuffix(name, ".gz"), ".cast")
		if pending[id] {
			continue
		}
		request, err := p.replays.finish(id)
		if err != nil {
			return err
		}
		if request == nil {
			continue
		}
		if err := p.spool.put(envelope{Replay: request, Finish: &finishRequest{SessionID: id, DateEnd: time.Now().Unix()}}); err != nil {
			return err
		}
		pending[id] = true
	}
	return nil
}

func (r *replayStore) remove(id string) error {
	if !replaySessionID.MatchString(id) {
		return errors.New("invalid_replay_session_id")
	}
	for _, suffix := range []string{".cast.gz", ".cast"} {
		if err := os.Remove(filepath.Join(r.dir, id+suffix)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return syncDirectory(r.dir)
}
