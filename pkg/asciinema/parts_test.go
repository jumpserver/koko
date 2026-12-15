package asciinema

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jumpserver/koko/pkg/replay"
)

func writeX11Movie(t *testing.T, path string, mtime int64) []byte {
	t.Helper()
	// A two-second movie with a version 0 header and one byte of media.
	movie := make([]byte, 45)
	movie[3] = 36
	copy(movie[4:], "moov")
	copy(movie[12:], "mvhd")
	movie[31], movie[35] = 1, 2 // timescale and duration
	movie[39] = 9
	copy(movie[40:], "mdat")
	if err := os.WriteFile(path, movie, 0600); err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(mtime, 0)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	return movie
}

func TestRecoverX11OnlyReplay(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, filepath.Base(dir))
	if err := os.WriteFile(base+".cast", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := PrepareReplay(dir); !errors.Is(err, replay.ErrEmptyReplay) {
		t.Fatalf("empty session: %v", err)
	}
	writeX11Movie(t, base+".1.part.mp4.tmp.mp4", 103)
	for _, stage := range []string{"temporary", "promoted"} {
		if got := replay.LastActivity(dir, time.Time{}); got.Unix() != 103 {
			t.Fatalf("%s activity: %v", stage, got)
		}
		if err := PrepareReplay(dir); err != nil {
			t.Fatal(err)
		}
		m, err := replay.Load(dir)
		if err != nil || m.Type != "mp4" || m.Files[0].Track != "x11" || m.DateStart.Unix() != 101 || m.DateEnd.Unix() != 103 {
			t.Fatalf("%s replay %+v: %v", stage, m, err)
		}
		if stage == "temporary" {
			if err := os.Remove(base + ".replay.json"); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestCastWithX11Replay(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "2026-12-13", "sid")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	var raw bytes.Buffer
	start := time.UnixMilli(100750)
	w := NewWriter(&raw, WithTimestamp(start))
	if err := w.WriteHeader(); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteStdout(1, []byte("shell>")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sid.cast"), raw.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	video := filepath.Join(dir, "sid.1.part.mp4")
	movie := writeX11Movie(t, video, 101)
	if err := PrepareReplay(dir); err != nil {
		t.Fatal(err)
	}
	m, err := replay.Load(dir)
	if err != nil || m.Type != "" || len(m.Files) != 2 || m.Files[0].Track != "terminal" || m.Files[1].Track != "x11" ||
		!m.DateStart.Equal(start) || m.Files[1].Start != 250 || m.DateEnd.UnixMilli() != 103000 {
		t.Fatalf("mixed replay %+v: %v", m, err)
	}
	var sent []string
	send := func(path, _ string) error { sent = append(sent, filepath.Base(path)); return nil }
	if _, err := replay.Upload(dir, send); err != nil || !slices.Equal(sent, []string{"sid.0.part.cast.gz", "sid.1.part.mp4", m.Filename()}) {
		t.Fatalf("upload order %v: %v", sent, err)
	}
	movie[39]++ // mdat claims one extra byte, file size and duration are unchanged.
	if err := os.WriteFile(video, movie, 0600); err != nil {
		t.Fatal(err)
	}
	sent = nil
	if _, err := replay.Upload(dir, send); err != nil || !slices.Equal(sent, []string{"sid.0.part.cast.gz", m.Filename()}) {
		t.Fatalf("cast recovery %v: %v", sent, err)
	}
	m, err = replay.Load(dir)
	if err != nil || m.Type != "asciicast" || m.Files[0].Track != "terminal" || m.DateEnd.UnixMilli() != 101750 {
		t.Fatalf("terminal fallback %+v: %v", m, err)
	}
}

func TestSingleCastUpload(t *testing.T) {
	dir := t.TempDir()
	// These are complete rows written by the original recorder, including a seek marker.
	raw := []byte("{\"version\":2,\"timestamp\":100}\n[1,\"o\",\"shell>\"]\n[2,\"m\",\"seek\"]\n")
	path := filepath.Join(dir, filepath.Base(dir)+".cast")
	// The same packaging path also recovers a crash during the next event.
	if err := os.WriteFile(path, append(raw, "[3,"...), 0600); err != nil {
		t.Fatal(err)
	}
	if err := PrepareReplay(dir); err != nil {
		t.Fatal(err)
	}
	m, err := replay.Load(dir)
	if err != nil || len(m.Files) != 1 || m.Files[0].Start != 0 || m.Files[0].End != 2000 {
		t.Fatalf("manifest %+v: %v", m, err)
	}
	f, err := os.Open(filepath.Join(dir, m.Files[0].Name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	got, err := io.ReadAll(gz)
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("archived cast %q: %v", got, err)
	}
	if err := PrepareReplay(dir); err != nil {
		t.Fatalf("retry with a committed manifest: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, m.Filename())); err != nil {
		t.Fatal(err)
	}
	if err := PrepareReplay(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected missing source cast, got %v", err)
	}
}
