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
	"time"

	"github.com/jumpserver/koko/pkg/replay"
)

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

// PrepareReplay packages the session cast and any X11 capture as a V5 replay.
func PrepareReplay(dir string) error {
	m := replay.Manifest{ID: filepath.Base(dir), Type: "asciicast"}
	if _, err := replay.Load(dir); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	raw := filepath.Join(dir, m.ID+".cast")
	f, err := os.Open(raw)
	if err != nil {
		return err
	}
	defer f.Close()
	if s, err := f.Stat(); err != nil {
		return err
	} else if s.Size() == 0 {
		return replay.PrepareVideoReplay(dir)
	}
	h, end, err := compressCast(f, filepath.Join(dir, m.PartName()))
	if err != nil {
		return err
	}
	m.DateStart = time.Unix(h.Timestamp, h.SubsecondNanos).UTC()
	if err := m.Commit(dir, int64(math.Round(end*1000))); err != nil {
		return err
	}
	_ = os.Remove(raw)
	return nil
}

// Publish the archive only after the last complete event is durable.
func compressCast(src io.Reader, path string) (Header, float64, error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".compress-")
	if err != nil {
		return Header{}, 0, err
	}
	defer os.Remove(tmp.Name())
	out := gzip.NewWriter(tmp)
	h, last, err := copyCast(src, out)
	if err = errors.Join(err, out.Close(), tmp.Sync(), tmp.Close()); err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	return h, last, err
}

func copyCast(src io.Reader, out io.Writer) (Header, float64, error) {
	var h Header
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
	if err := json.Unmarshal(scan.Bytes(), &h); err != nil || h.Timestamp <= 0 || h.Version != version ||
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
