package asciinema

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/jumpserver/koko/pkg/replay"
)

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
