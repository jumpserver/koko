package replay

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jumpserver/koko/sdk-go/model"
)

type castHeader struct {
	Version        int   `json:"version"`
	Timestamp      int64 `json:"timestamp"`
	SubsecondNanos int64 `json:"subsecond_nanos"`
}

func rowTime(row []byte) (float64, error) {
	row = bytes.TrimSpace(row)
	i := bytes.IndexByte(row, ',')
	if i < 2 || row[0] != '[' {
		return 0, errors.New("invalid cast event")
	}
	at, err := strconv.ParseFloat(string(bytes.TrimSpace(row[1:i])), 64)
	if err != nil || at < 0 || math.IsNaN(at) || math.IsInf(at, 0) {
		return 0, errors.New("invalid cast event time")
	}
	return at, nil
}

// PrepareCastReplay packages <sessionID>.cast and an optional X11 capture in
// the session directory. It removes the raw cast only after committing the bundle.
func PrepareCastReplay(dir string) error {
	m := Manifest{ID: filepath.Base(dir), Type: "asciicast"}
	if _, err := Load(dir); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	raw := m.ID + ".cast"
	f, err := os.OpenInRoot(dir, raw)
	if err != nil {
		return err
	}
	defer f.Close()
	if s, err := f.Stat(); err != nil {
		return err
	} else if s.Size() == 0 {
		return PrepareVideoReplay(dir)
	}
	if err := m.prepareCast(dir, f); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(dir, raw))
	return nil
}

// UploadCastFile packages a standalone .cast or .cast.gz as V5 without
// modifying the source. Use the Core session date for the object storage key
// and the cast clock for playback, even if recording began after midnight.
func (u Uploader) UploadCastFile(path string, session model.Session) (int64, error) {
	if err := u.checkStorage(); err != nil {
		return 0, err
	}
	if !model.ValidReplaySessionID(session.ID) || session.DateStart.IsZero() {
		return 0, errors.New("missing or invalid replay session")
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var src io.Reader = f
	if strings.HasSuffix(path, model.SuffixGz) {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return 0, err
		}
		defer gz.Close()
		src = gz
	}
	root, err := os.MkdirTemp("", "jms-replay-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(root)
	dir := filepath.Join(root, session.DateStart.UTC().Format(time.DateOnly), session.ID)
	if err := SaveSessionLabels(dir, &session); err != nil {
		return 0, err
	}
	m := Manifest{ID: session.ID, Type: "asciicast"}
	if err := m.prepareCast(dir, src); err != nil {
		return 0, err
	}
	return u.Upload(dir)
}

func (m *Manifest) prepareCast(dir string, src io.Reader) error {
	tmp, err := os.CreateTemp(dir, ".compress-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	digest := sha256.New()
	out := gzip.NewWriter(io.MultiWriter(tmp, digest))
	h, last, err := copyCast(src, out)
	if err = errors.Join(err, out.Close(), tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, m.PartName())); err != nil {
		return err
	}
	m.DateStart = time.Unix(h.Timestamp, h.SubsecondNanos).UTC()
	return m.commitCast(dir, int64(math.Round(last*1000)), hex.EncodeToString(digest.Sum(nil)))
}

func copyCast(src io.Reader, out io.Writer) (castHeader, float64, error) {
	var h castHeader
	scan := bufio.NewScanner(src)
	scan.Buffer(make([]byte, 64<<10), 64<<20)
	// A crash can leave an unterminated JSON row in the active recording.
	scan.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if atEOF && len(data) != 0 && bytes.IndexByte(data, '\n') < 0 && !json.Valid(data) {
			return len(data), nil, nil
		}
		return bufio.ScanLines(data, atEOF)
	})
	if !scan.Scan() {
		return h, 0, errors.Join(io.ErrUnexpectedEOF, scan.Err())
	}
	if err := json.Unmarshal(scan.Bytes(), &h); err != nil || h.Timestamp <= 0 || h.Version != 2 ||
		h.SubsecondNanos < 0 || h.SubsecondNanos >= int64(time.Second) {
		return h, 0, errors.New("invalid cast header")
	}
	if _, err := out.Write(append(scan.Bytes(), '\n')); err != nil {
		return h, 0, err
	}
	var last float64
	for scan.Scan() {
		row := scan.Bytes()
		if !json.Valid(row) {
			return h, 0, errors.New("invalid cast event")
		}
		at, err := rowTime(row)
		if err != nil {
			return h, 0, err
		}
		if _, err = out.Write(append(row, '\n')); err != nil {
			return h, 0, err
		}
		last = max(last, at)
	}
	if err := scan.Err(); err != nil {
		return h, 0, err
	}
	return h, last, nil
}
