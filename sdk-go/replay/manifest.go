// Package replay packages, signs and uploads V5 recordings for Core and Luna.
// Use Uploader.UploadCastFile for a standalone cast. Recorders with durable
// session directories can prepare a bundle and retry Uploader.Upload in place.
package replay

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/jumpserver/koko/sdk-go/logger"
	"github.com/jumpserver/koko/sdk-go/model"
)

// SessionLabels accompany an offline replay, which has no access to Core.
type SessionLabels struct {
	// Capture can start later than the Core session, including after a certificate rotation.
	SessionStart time.Time `json:"session_start,omitzero"`
	User         string    `json:"user,omitempty"`
	Asset        string    `json:"asset,omitempty"`
	Account      string    `json:"account,omitempty"`
	Protocol     string    `json:"protocol,omitempty"`
}

const (
	replayFileMode os.FileMode = 0o600
	replayDirMode              = replayFileMode | 0o100 // Only the owner may traverse replay directories.
)

func SaveSessionLabels(dir string, session *model.Session) error {
	if session == nil {
		return nil
	}
	if err := os.MkdirAll(dir, replayDirMode); err != nil {
		return err
	}
	data, err := json.Marshal(SessionLabels{
		SessionStart: session.DateStart.UTC(),
		User:         session.User, Asset: session.Asset, Account: session.Account, Protocol: session.Protocol,
	})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "session.json"), data, replayFileMode)
}

// SessionRecordingsDir holds complete recordings and their upload manifests.
const SessionRecordingsDir = "session_recordings"

type Manifest struct {
	SessionLabels
	ID               string    `json:"id"`
	Type             string    `json:"type"`
	DateStart        time.Time `json:"date_start"`
	DateEnd          time.Time `json:"date_end"`
	Files            []Part    `json:"files"`
	SignatureVersion int       `json:"signature_version,omitempty"`
}

type Part struct {
	Name     string `json:"name"`
	Track    string `json:"track,omitempty"`
	Start    int64  `json:"start"`
	End      int64  `json:"end"`
	Duration int64  `json:"duration"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256,omitempty"`
}

func (m *Manifest) Filename() string { return m.ID + model.SuffixReplayJson }

func (m *Manifest) PartName() string {
	if m.Type == "mp4" {
		return m.ID + ".0" + model.SuffixReplayPartMp4
	}
	return m.ID + ".0" + model.SuffixPartCastGz
}

// Both the terminal cast and the optional X11 capture use the same session clock.
func (m *Manifest) commitCast(dir string, durationMS int64, digest string) error {
	name := m.PartName()
	info, err := os.Stat(filepath.Join(dir, name))
	if err != nil {
		return err
	}
	m.Files = []Part{{
		Name: name, Track: "terminal", End: durationMS, Duration: durationMS,
		Size: info.Size(), SHA256: digest,
	}}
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
	return m.publish(dir, nil)
}

func (m *Manifest) publish(dir string, sign model.ReplaySigner) error {
	var end int64
	for i := range m.Files {
		part := &m.Files[i]
		// Compression supplies a digest. Standalone MP4s need one at preparation.
		if part.SHA256 == "" {
			if err := checkPartDigest(dir, part.Name, &part.SHA256, m.SignatureVersion, 0); err != nil {
				return err
			}
		}
		end = max(end, part.End)
	}
	m.DateEnd = m.DateStart.Add(time.Duration(end) * time.Millisecond)
	fmeta, err := os.OpenInRoot(dir, "session.json")
	if err == nil {
		defer fmeta.Close()
		if err = json.NewDecoder(io.LimitReader(fmeta, 1<<20)).Decode(&m.SessionLabels); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if sign != nil {
		m.SignatureVersion = model.ReplaySignatureVersion
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return model.PublishReplayManifest(dir, m.ID, append(raw, '\n'), sign)
}

func Load(dir string) (Manifest, error) {
	m, _, err := loadManifest(dir)
	return m, err
}

func openManifest(dir, id string) (*os.File, error) {
	if !model.ValidReplaySessionID(id) {
		return nil, fmt.Errorf("invalid replay session ID %q", id)
	}
	// The final manifest may still be absent or contain the unsigned Worker
	// input if the process stopped immediately after installing the signature.
	if _, err := os.Lstat(filepath.Join(dir, id+model.SuffixReplaySig)); err == nil {
		f, err := os.OpenInRoot(dir, id+model.SuffixPendingManifest)
		if !errors.Is(err, os.ErrNotExist) {
			return f, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return os.OpenInRoot(dir, id+model.SuffixReplayJson)
}

func readManifest(dir, id string) ([]byte, error) {
	f, err := openManifest(dir, id)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, model.MaxReplayManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > model.MaxReplayManifestBytes {
		return nil, errors.New("replay manifest exceeds size limit")
	}
	return raw, nil
}

func loadManifest(dir string) (Manifest, []byte, error) {
	var m Manifest
	id := filepath.Base(dir)
	raw, err := readManifest(dir, id)
	if err != nil {
		return m, nil, err
	}
	if err = json.Unmarshal(raw, &m); err != nil {
		return m, nil, err
	}
	single := len(m.Files) == 1 && (m.Type == "asciicast" || m.Type == "mp4")
	mixed := len(m.Files) == 2 && m.Type == "" && m.Files[1].Name == id+".1.part.mp4"
	if m.ID != id || m.DateStart.IsZero() || !(single || mixed) || m.Files[0].Name != m.PartName() {
		return m, nil, fmt.Errorf("invalid replay manifest for %s", id)
	}
	return m, raw, nil
}

// LastActivity includes graphical activity after the last terminal output.
func LastActivity(dir string, fallback time.Time) time.Time {
	if m, err := Load(dir); err == nil && !m.DateEnd.IsZero() {
		return m.DateEnd
	}
	id := filepath.Base(dir)
	base := filepath.Join(dir, id)
	var last time.Time
	if raw, err := os.Stat(base + ".cast"); err == nil && raw.Size() > 0 {
		last = raw.ModTime()
	}
	for _, suffix := range []string{".0.part.mp4", ".1.part.mp4"} {
		if part, start, err := videoPart(dir, id+suffix); err == nil {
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
