package asciinema

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/replay"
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

func newReplayDir(t *testing.T, day string) *os.Root {
	t.Helper()
	tmp, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer tmp.Close()
	name := filepath.Join(day, "sid")
	if err := tmp.MkdirAll(name, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := tmp.OpenRoot(name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}

func TestRecoverX11OnlyReplay(t *testing.T) {
	root := newReplayDir(t, "1970-01-01")
	dir := root.Name()
	if err := root.WriteFile("sid.cast", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := replay.PrepareCastReplay(dir); !errors.Is(err, replay.ErrEmptyReplay) {
		t.Fatalf("empty session: %v", err)
	}
	writeX11Movie(t, filepath.Join(dir, "sid.1.part.mp4.tmp.mp4"), 103)
	for _, stage := range []string{"temporary", "promoted"} {
		if got := replay.LastActivity(dir, time.Time{}); got.Unix() != 103 {
			t.Fatalf("%s activity: %v", stage, got)
		}
		if err := replay.PrepareCastReplay(dir); err != nil {
			t.Fatal(err)
		}
		m, err := replay.Load(dir)
		if err != nil || m.Type != "mp4" || m.Files[0].Track != "x11" || m.DateStart.Unix() != 101 || m.DateEnd.Unix() != 103 {
			t.Fatalf("%s replay %+v: %v", stage, m, err)
		}
		if stage == "temporary" {
			if err := root.Remove("sid.replay.json"); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func checkChangedPart(t *testing.T, root *os.Root, name string, uploader replay.Uploader) {
	t.Helper()
	data, err := root.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	original := slices.Clone(data)
	data[4]++ // gzip timestamp or MP4 header, keeping the stored length
	if err := root.WriteFile(name, data, 0600); err != nil {
		t.Fatal(err)
	}
	var sent uploadedNames
	uploader.Storage = &sent
	if _, err := uploader.Upload(root.Name()); err == nil || len(sent) > 0 {
		t.Fatal("published changed recording", name)
	}
	if err := root.WriteFile(name, original, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestRetryUnsignedCast(t *testing.T) {
	root := newReplayDir(t, "1970-01-01")
	dir := root.Name()
	if err := root.WriteFile("sid.cast", []byte("{\"version\":2,\"timestamp\":123}\n[1,\"o\",\"ok\"]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := replay.PrepareCastReplay(dir); err != nil {
		t.Fatal(err)
	}
	var sent uploadedNames
	u := replay.Uploader{Storage: &sent, Sign: model.TerminalConfig{}.ReplaySigner()}
	if _, err := u.Upload(dir); err == nil || len(sent) > 0 {
		t.Fatal("expected signing failure")
	}
	u.Sign = func(string, []byte, []byte) ([]byte, error) { return []byte("signature"), nil }
	checkChangedPart(t, root, "sid.0.part.cast.gz", u)
	original := removeReplayDigest(t, root)
	if _, err := u.Upload(dir); err != nil {
		t.Fatal(err)
	}
	if m, err := replay.Load(dir); err != nil || m.Files[0].SHA256 != original || m.SignatureVersion != 1 {
		t.Fatal("did not backfill the recording digest", err)
	}
}

func removeReplayDigest(t *testing.T, root *os.Root) string {
	t.Helper()
	m, err := replay.Load(root.Name())
	if err != nil || m.SignatureVersion != 0 {
		t.Fatal("lost unsigned recording", err)
	}
	original := m.Files[0].SHA256
	m.Files[0].SHA256 = "" // old unsigned recordings have no digest
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile(m.Filename(), raw, 0600); err != nil {
		t.Fatal(err)
	}
	return original
}

func TestRetryLegacyVideoReplay(t *testing.T) {
	root := newReplayDir(t, "1970-01-01")
	dir := root.Name()
	const name = "sid.0.part.mp4"
	movie := writeX11Movie(t, filepath.Join(dir, name), 103)
	if err := replay.PrepareVideoReplay(dir); err != nil {
		t.Fatal(err)
	}
	digest := removeReplayDigest(t, root)
	var sent uploadedNames
	u := replay.Uploader{Storage: &sent, Sign: func(string, []byte, []byte) ([]byte, error) {
		return []byte("signature"), nil
	}}
	for _, offset := range []int{39, 4, 35} { // mdat overrun, missing moov, wrong duration
		damaged := slices.Clone(movie)
		damaged[offset]++
		if err := root.WriteFile(name, damaged, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := u.Upload(dir); err == nil || len(sent) != 0 {
			t.Fatal("published damaged legacy MP4", offset)
		}
		if _, err := root.Stat("sid.replay.sig"); !os.IsNotExist(err) {
			t.Fatal("signed damaged legacy MP4", offset)
		}
	}
	if err := root.WriteFile(name, movie, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := u.Upload(dir); err != nil {
		t.Fatal(err)
	}
	if m, err := replay.Load(dir); err != nil || m.Files[0].SHA256 != digest || m.SignatureVersion != 1 {
		t.Fatal("did not recover legacy MP4", err)
	}
}

func TestRetrySignedVideoReplay(t *testing.T) {
	root := newReplayDir(t, "1970-01-01")
	dir := root.Name()
	const name = "sid.0.part.mp4"
	writeX11Movie(t, filepath.Join(dir, name), 103)
	if err := replay.PrepareVideoReplay(dir); err != nil {
		t.Fatal(err)
	}
	var sent uploadedNames
	uploader := replay.Uploader{Storage: &sent, Sign: func(string, []byte, []byte) ([]byte, error) {
		return []byte("signature"), nil
	}}
	checkChangedPart(t, root, name, uploader)
	if _, err := uploader.Upload(dir); err != nil {
		t.Fatal(err)
	}
	if err := replay.PrepareVideoReplay(dir); err != nil {
		t.Fatal(err)
	}
	if m, err := replay.Load(dir); err != nil || m.SignatureVersion != 1 {
		t.Fatal("recovery dropped the signed MP4 manifest", err)
	}
	checkChangedPart(t, root, name, uploader)
}

type uploadedNames []string

func (n *uploadedNames) TypeName() string { return "test" }
func (n *uploadedNames) Upload(path, _ string) error {
	*n = append(*n, filepath.Base(path))
	return nil
}

func TestCastWithX11Replay(t *testing.T) {
	root := newReplayDir(t, "2026-12-13")
	dir := root.Name()
	var raw bytes.Buffer
	start := time.UnixMilli(100750)
	w := NewWriter(&raw, WithTimestamp(start))
	if err := w.WriteHeader(); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteStdout(1, []byte("shell>")); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile("sid.cast", raw.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	movie := writeX11Movie(t, filepath.Join(dir, "sid.1.part.mp4"), 101)
	if err := replay.PrepareCastReplay(dir); err != nil {
		t.Fatal(err)
	}
	m, err := replay.Load(dir)
	if err != nil || m.Type != "" || len(m.Files) != 2 || m.Files[0].Track != "terminal" || m.Files[1].Track != "x11" ||
		!m.DateStart.Equal(start) || m.Files[1].Start != 250 || m.DateEnd.UnixMilli() != 103000 {
		t.Fatalf("mixed replay %+v: %v", m, err)
	}
	for _, part := range m.Files {
		data, err := root.ReadFile(part.Name)
		if err != nil || part.SHA256 != fmt.Sprintf("%x", sha256.Sum256(data)) {
			t.Fatalf("wrong SHA-256 for %s: %v", part.Name, err)
		}
	}
	var sent uploadedNames
	uploader := replay.Uploader{Storage: &sent}
	if _, err := uploader.Upload(dir + string(filepath.Separator)); err != nil || !slices.Equal(sent, []string{"sid.0.part.cast.gz", "sid.1.part.mp4", m.Filename()}) {
		t.Fatalf("upload order %v: %v", sent, err)
	}
	movie[39]++ // mdat claims one extra byte, file size and duration are unchanged.
	if err := root.WriteFile("sid.1.part.mp4", movie, 0600); err != nil {
		t.Fatal(err)
	}
	checkTerminalFallback(t, root, m)
}

func checkTerminalFallback(t *testing.T, root *os.Root, m replay.Manifest) {
	t.Helper()
	dir := root.Name()
	castDigest := m.Files[0].SHA256
	var sent uploadedNames
	uploader := replay.Uploader{Storage: &sent, Sign: model.TerminalConfig{}.ReplaySigner()}
	if _, err := uploader.Upload(dir); err == nil || len(sent) != 0 {
		t.Fatal("failed signing must prevent uploads")
	}
	if original, err := replay.Load(dir); err != nil || original.SignatureVersion != 0 || len(original.Files) != 2 {
		t.Fatal("failed signing changed the pending manifest", err)
	}
	var signed []byte
	uploader.Sign = func(_ string, data, _ []byte) ([]byte, error) {
		signed = data
		return []byte("signature"), nil
	}
	if _, err := uploader.Upload(dir); err != nil || !slices.Equal(sent, []string{"sid.0.part.cast.gz", "sid.replay.sig", m.Filename()}) {
		t.Fatalf("cast recovery %v: %v", sent, err)
	}
	final, err := root.ReadFile(m.Filename())
	if err != nil || !bytes.Equal(signed, final) {
		t.Fatal("signature must cover the final manifest after X11 recovery", err)
	}
	m, err = replay.Load(dir)
	if err != nil || m.SignatureVersion != 1 || m.Type != "asciicast" || m.Files[0].Track != "terminal" ||
		m.Files[0].SHA256 != castDigest || m.DateEnd.UnixMilli() != 101750 {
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
	if err := replay.PrepareCastReplay(dir); err != nil {
		t.Fatal(err)
	}
	m, err := replay.Load(dir)
	if err != nil || len(m.Files) != 1 || m.Files[0].Start != 0 || m.Files[0].End != 2000 {
		t.Fatalf("manifest %+v: %v", m, err)
	}
	f, err := os.OpenInRoot(dir, m.Files[0].Name)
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
	if err := replay.PrepareCastReplay(dir); err != nil {
		t.Fatalf("retry with a committed manifest: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, m.Filename())); err != nil {
		t.Fatal(err)
	}
	if err := replay.PrepareCastReplay(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected missing source cast, got %v", err)
	}
}
