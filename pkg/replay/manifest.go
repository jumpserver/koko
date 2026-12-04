// Package replay writes the V5 session manifest consumed by Core and Luna.
package replay

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/jumpserver-dev/sdk-go/model"
)

// SessionLabels accompany an offline replay, which has no access to Core.
type SessionLabels struct {
	User     string `json:"user,omitempty"`
	Asset    string `json:"asset,omitempty"`
	Account  string `json:"account,omitempty"`
	Protocol string `json:"protocol,omitempty"`
}

func SaveSessionLabels(dir string, session *model.Session) error {
	if session == nil {
		return nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	data, err := json.Marshal(SessionLabels{User: session.User, Asset: session.Asset, Account: session.Account, Protocol: session.Protocol})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "session.json"), data, 0600)
}

// SessionRecordingsDir holds complete recordings and their upload manifests.
const SessionRecordingsDir = "session_recordings"

// NestedV5Dir was used inside the legacy replay directory by earlier builds.
const NestedV5Dir = "v5"

// MaxParts bounds recovery of recordings created by older multipart writers.
const MaxParts = 16_384

type Manifest struct {
	SessionLabels
	ID        string    `json:"id"`
	Type      string    `json:"type"`
	DateStart time.Time `json:"date_start"`
	DateEnd   time.Time `json:"date_end"`
	Files     []Part    `json:"files"`
}

type Part struct {
	Name     string `json:"name"`
	Start    int64  `json:"start"`
	End      int64  `json:"end"`
	Duration int64  `json:"duration"`
	Size     int64  `json:"size"`
}

func (m *Manifest) Filename() string { return m.ID + ".replay.json" }

func (m *Manifest) PartName(i int) string {
	suffix := "mp4"
	if m.Type == "asciicast" {
		suffix = "cast.gz"
	}
	return fmt.Sprintf("%s.%d.part.%s", m.ID, i, suffix)
}

func (m *Manifest) Add(dir string, start, end int64) error {
	name := m.PartName(len(m.Files))
	info, err := os.Stat(filepath.Join(dir, name))
	if err != nil {
		return err
	}
	m.Files = append(m.Files, Part{Name: name, Start: start, End: end, Duration: end - start, Size: info.Size()})
	m.DateEnd = m.DateStart.Add(time.Duration(end) * time.Millisecond)
	return nil
}

// Commit publishes the manifest only after all part files have been closed.
func (m *Manifest) Commit(dir string) error {
	fmeta, err := os.Open(filepath.Join(dir, "session.json"))
	if err == nil {
		defer fmeta.Close()
		if err = json.NewDecoder(io.LimitReader(fmeta, 1<<20)).Decode(&m.SessionLabels); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	path := filepath.Join(dir, m.Filename())
	f, err := os.OpenFile(path+".tmp", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(f).Encode(m)
	err = errors.Join(err, f.Sync(), f.Close())
	if err != nil {
		return err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return err
	}
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}

// Upload publishes the manifest last. Retry each file on this backend before
// a caller falls back to a different backend with the full recording.
func Upload(dir string, send func(path, target string) error) (int64, error) {
	m, err := Load(dir)
	if err != nil {
		return 0, err
	}
	id := m.ID
	manifestName := m.Filename()
	day := m.DateStart.UTC().Format(time.DateOnly)
	// Core looks up objects by the session start day. Recording can start
	// after midnight even when the session was opened the previous day.
	parent := filepath.Dir(dir)
	if root := filepath.Base(filepath.Dir(parent)); root == SessionRecordingsDir || root == NestedV5Dir {
		bucket := filepath.Base(parent)
		if _, err := time.Parse(time.DateOnly, bucket); err != nil {
			return 0, err
		}
		day = bucket
	}
	targetDir := filepath.Join(day, id)
	uploadFile := func(name string) error {
		path := filepath.Join(dir, name)
		target := filepath.ToSlash(filepath.Join(targetDir, name))
		var err error
		for range 4 {
			if err = send(path, target); err == nil {
				return nil
			}
		}
		return err
	}
	var total int64
	for i, part := range m.Files {
		if part.Name != m.PartName(i) {
			return 0, fmt.Errorf("invalid replay part %d in %s", i, id)
		}
		path := filepath.Join(dir, part.Name)
		stat, err := os.Stat(path)
		if err != nil {
			return 0, err
		}
		if stat.Size() != part.Size {
			return 0, fmt.Errorf("replay part size changed: %s", part.Name)
		}
		if err := uploadFile(part.Name); err != nil {
			return 0, err
		}
		total += stat.Size()
	}
	info, err := os.Stat(filepath.Join(dir, manifestName))
	if err != nil {
		return 0, err
	}
	if err := uploadFile(manifestName); err != nil {
		return 0, err
	}
	return total + info.Size(), nil
}

func Load(dir string) (Manifest, error) {
	var m Manifest
	id := filepath.Base(dir)
	f, err := os.Open(filepath.Join(dir, id+".replay.json"))
	if err != nil {
		return m, err
	}
	defer f.Close()
	if err = json.NewDecoder(io.LimitReader(f, 16<<20)).Decode(&m); err != nil {
		return m, err
	}
	if m.ID != id || (m.Type != "asciicast" && m.Type != "mp4") || m.DateStart.IsZero() || len(m.Files) == 0 {
		return m, fmt.Errorf("invalid replay manifest for %s", id)
	}
	return m, nil
}
