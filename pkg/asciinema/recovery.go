package asciinema

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jumpserver/koko/pkg/replay"
)

var packagingSlots = make(chan struct{}, 2)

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

// PrepareReplay packages one complete cast for V5. Previously queued recordings
// with multiple V5 files retain their original layout.
func PrepareReplay(dir string) error {
	packagingSlots <- struct{}{}
	defer func() { <-packagingSlots }()
	m := replay.Manifest{ID: filepath.Base(dir), Type: "asciicast"}
	if _, err := replay.Load(dir); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	raw := filepath.Join(dir, m.ID+".cast")
	f, err := os.Open(raw)
	if errors.Is(err, os.ErrNotExist) {
		return recoverParts(dir, &m)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	h, end, err := compressCast(f, filepath.Join(dir, m.PartName(0)))
	if err != nil {
		return err
	}
	m.DateStart = time.Unix(h.Timestamp, 0).UTC()
	if err := m.Add(dir, 0, int64(math.Round(end*1000))); err != nil {
		return err
	}
	if err := m.Commit(dir); err != nil {
		return err
	}
	_ = os.Remove(raw)
	return nil
}

func recoverParts(dir string, m *replay.Manifest) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	names := make(map[string]bool)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".part.cast.gz") || strings.HasSuffix(e.Name(), ".part.cast.gz.open") {
			names[strings.TrimSuffix(e.Name(), ".open")] = true
		}
	}
	count := len(names)
	if count == 0 || count > replay.MaxParts {
		return errors.New("invalid number of cast parts")
	}
	var start float64
	for i := 0; i < count; i++ {
		path := filepath.Join(dir, m.PartName(i))
		_, err := os.Stat(path)
		open := errors.Is(err, os.ErrNotExist) && i == count-1
		if err != nil && !open {
			return err
		}
		h, end, err := readPart(path, open)
		if err != nil {
			return err
		}
		if i == 0 {
			m.DateStart = time.Unix(h.Timestamp, 0).UTC()
		}
		if err = m.Add(dir, int64(math.Round(start*1000)), int64(math.Round((start+end)*1000))); err != nil {
			return err
		}
		start += end
	}
	return m.Commit(dir)
}

func readPart(path string, open bool) (Header, float64, error) {
	var h Header
	source := path
	if open {
		source += ".open"
	}
	f, err := os.Open(source)
	if err != nil {
		return h, 0, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return h, 0, err
	}
	defer gz.Close()
	if !open {
		return scanCast(gz, nil)
	}
	h, last, err := compressCast(gz, path)
	if err == nil {
		err = os.Remove(source)
	}
	return h, last, err
}

// Publish the archive only after the last complete event is durable.
func compressCast(src io.Reader, path string) (Header, float64, error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".compress-")
	if err != nil {
		return Header{}, 0, err
	}
	defer os.Remove(tmp.Name())
	out := gzip.NewWriter(tmp)
	h, last, err := scanCast(src, out)
	if err = errors.Join(err, out.Close(), tmp.Sync(), tmp.Close()); err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	return h, last, err
}

func scanCast(src io.Reader, out io.Writer) (Header, float64, error) {
	var h Header
	scan := bufio.NewScanner(src)
	scan.Buffer(make([]byte, 64<<10), 64<<20)
	if out != nil {
		// A crash can leave an unterminated JSON row in the active recording.
		scan.Split(func(data []byte, atEOF bool) (int, []byte, error) {
			if atEOF && len(data) != 0 && bytes.IndexByte(data, '\n') < 0 && !json.Valid(data) {
				return len(data), nil, nil
			}
			return bufio.ScanLines(data, atEOF)
		})
	}
	if !scan.Scan() {
		return h, 0, errors.Join(io.ErrUnexpectedEOF, scan.Err())
	}
	if err := json.Unmarshal(scan.Bytes(), &h); err != nil || h.Timestamp <= 0 || h.Version != version {
		return h, 0, errors.New("invalid cast header")
	}
	if out != nil {
		if _, err := out.Write(append(scan.Bytes(), '\n')); err != nil {
			return h, 0, err
		}
	}
	var last float64
	for scan.Scan() {
		row := scan.Bytes()
		if out != nil && !json.Valid(row) {
			return h, 0, errors.New("invalid cast event")
		}
		at, err := rowTime(row)
		if err != nil {
			return h, 0, err
		}
		if out != nil {
			if _, err = out.Write(append(row, '\n')); err != nil {
				return h, 0, err
			}
		}
		last = max(last, at)
	}
	if err := scan.Err(); err != nil && !(out != nil && errors.Is(err, io.ErrUnexpectedEOF)) {
		return h, 0, err
	}
	return h, last, nil
}
