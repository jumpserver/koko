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

	"github.com/jumpserver/koko/sdk-go/model"

	"github.com/jumpserver/koko/pkg/logger"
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
	Track    string `json:"track,omitempty"`
	Start    int64  `json:"start"`
	End      int64  `json:"end"`
	Duration int64  `json:"duration"`
	Size     int64  `json:"size"`
}

func (m *Manifest) Filename() string { return m.ID + ".replay.json" }

func (m *Manifest) PartName() string {
	if m.Type == "mp4" {
		return m.ID + ".0.part.mp4"
	}
	return m.ID + ".0.part.cast.gz"
}

// Commit publishes a V5 recording, including a completed X11 capture alongside
// the terminal cast when present. Both parts share the same session clock.
func (m *Manifest) Commit(dir string, durationMS int64) error {
	name := m.PartName()
	info, err := os.Stat(filepath.Join(dir, name))
	if err != nil {
		return err
	}
	m.Files = []Part{{Name: name, End: durationMS, Duration: durationMS, Size: info.Size()}}
	if m.Type == "asciicast" {
		m.Files[0].Track = "terminal"
		video, start, err := x11Part(dir)
		if err == nil {
			// An empty type lets Luna choose the player from each part's suffix.
			m.Type = ""
			video.Track = "x11"
			video.Start = max(0, start.Sub(m.DateStart).Milliseconds())
			video.End = video.Start + video.Duration
			m.Files = append(m.Files, video)
		} else if !errors.Is(err, os.ErrNotExist) {
			if videoIOError(err) {
				return err
			}
			logger.Warnf("Session %s: skipping unreadable X11 replay: %v", m.ID, err)
		}
	}
	return m.publish(dir)
}

func (m *Manifest) publish(dir string) error {
	var end int64
	for _, part := range m.Files {
		end = max(end, part.End)
	}
	m.DateEnd = m.DateStart.Add(time.Duration(end) * time.Millisecond)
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
	// The directory uses the Core session start day even if capture started after midnight.
	day := filepath.Base(filepath.Dir(dir))
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		return 0, err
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
	first := m.Files[0]
	if stat, err := os.Stat(filepath.Join(dir, first.Name)); err != nil {
		return 0, err
	} else if stat.Size() != first.Size {
		return 0, fmt.Errorf("replay part size changed: %s", first.Name)
	}
	// Validate the optional video before uploading either part. If only the
	// video is missing or damaged, preserve the terminal audit trail.
	if len(m.Files) == 2 {
		video := m.Files[1]
		current, _, err := videoPart(filepath.Join(dir, video.Name))
		if err != nil && !errors.Is(err, os.ErrNotExist) && videoIOError(err) {
			return 0, err
		}
		if err != nil || current.Size != video.Size || current.Duration != video.Duration {
			logger.Warnf("Session %s: X11 replay missing or damaged, uploading terminal only", id)
			m.Type, m.Files = "asciicast", m.Files[:1]
			if err := m.publish(dir); err != nil {
				return 0, err
			}
		}
	}
	var size int64
	for _, part := range m.Files {
		if err := uploadFile(part.Name); err != nil {
			return 0, err
		}
		size += part.Size
	}
	info, err := os.Stat(filepath.Join(dir, manifestName))
	if err != nil {
		return 0, err
	}
	if err := uploadFile(manifestName); err != nil {
		return 0, err
	}
	return size + info.Size(), nil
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
	single := len(m.Files) == 1 && (m.Type == "asciicast" || m.Type == "mp4")
	mixed := len(m.Files) == 2 && m.Type == "" && m.Files[1].Name == id+".1.part.mp4"
	if m.ID != id || m.DateStart.IsZero() || !(single || mixed) || m.Files[0].Name != m.PartName() {
		return m, fmt.Errorf("invalid replay manifest for %s", id)
	}
	return m, nil
}

// LastActivity includes graphical activity after the last terminal output.
func LastActivity(dir string, fallback time.Time) time.Time {
	if m, err := Load(dir); err == nil && !m.DateEnd.IsZero() {
		return m.DateEnd
	}
	base := filepath.Join(dir, filepath.Base(dir))
	var last time.Time
	if raw, err := os.Stat(base + ".cast"); err == nil && raw.Size() > 0 {
		last = raw.ModTime()
	}
	for _, suffix := range []string{".0.part.mp4", ".1.part.mp4"} {
		if part, start, err := videoPart(base + suffix); err == nil {
			if end := start.Add(time.Duration(part.Duration) * time.Millisecond); end.After(last) {
				last = end
			}
		}
	}
	if tmp, err := os.Stat(base + ".1.part.mp4.tmp.mp4"); err == nil && tmp.ModTime().After(last) {
		last = tmp.ModTime()
	}
	if !last.IsZero() {
		return last
	}
	return fallback
}
