package replay

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/logger"
	"github.com/jumpserver/koko/sdk-go/model"
)

// Storage is implemented by the SDK storage backends. Packaging a recording
// does not require importing the object storage clients.
type Storage interface {
	Upload(path, target string) error
	TypeName() string
}

// Core accepts individual V5 files through the session replay endpoint.
type Core interface {
	UploadReplay(sessionID, path string, version model.ReplayVersion) error
}

func checkSigningPolicy(version int, sign model.ReplaySigner) error {
	if version != 0 && (sign == nil || version != model.ReplaySignatureVersion) {
		return errors.New("cannot upload a signed replay without its signing policy")
	}
	return nil
}

// Uploader publishes a complete V5 recording. Core is the destination when
// Storage is nil, or a fallback if an object store fails. Callers confirm the
// returned byte count with Core before removing their local recording.
type Uploader struct {
	Storage Storage
	Core    Core
	Sign    model.ReplaySigner
}

func (u Uploader) checkStorage() error {
	if u.Storage == nil && u.Core == nil {
		return errors.New("missing replay storage")
	}
	if u.Storage != nil && u.Storage.TypeName() == "null" {
		return errors.New("replay storage is disabled")
	}
	return nil
}

func partFileSize(path string) (int64, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return 0, fmt.Errorf("invalid replay part %q", filepath.Base(path))
	}
	return info.Size(), nil
}

// Prepared parts may have been waiting for a signing key or a worker. Verify
// recorded hashes even before the first signature. Only legacy unsigned
// recordings without a digest can have one filled in at publication time.
func checkPartDigest(dir, name string, expected *string, version int, originalSize int64) error {
	path := filepath.Join(dir, name)
	backfill := *expected == "" && version == 0
	var digest string
	var err error
	if backfill && strings.HasSuffix(name, model.SuffixGz) {
		digest, err = common.GzipFileSHA256(path, originalSize)
	} else {
		digest, err = common.FileSHA256(path)
	}
	if err != nil {
		return fmt.Errorf("check replay part %s: %w", name, err)
	}
	if backfill {
		*expected = digest
		return nil
	}
	if digest != *expected {
		return fmt.Errorf("replay part SHA-256 changed: %s", name)
	}
	return nil
}

func checkPart(dir, name string, size int64, digest *string, version int) error {
	actual, err := partFileSize(filepath.Join(dir, name))
	if err != nil {
		return err
	}
	if actual != size {
		return fmt.Errorf("replay part size changed: %s", name)
	}
	return checkPartDigest(dir, name, digest, version, 0)
}

func (m *Manifest) checkParts(dir string) error {
	for i := range m.Files {
		part := &m.Files[i]
		if err := checkPart(dir, part.Name, part.Size, &part.SHA256, m.SignatureVersion); err != nil {
			return err
		}
	}
	return nil
}

// Upload signs and transfers a prepared Cast or MP4 directory (YYYY-MM-DD/sessionID).
func (u Uploader) Upload(dir string) (int64, error) {
	if err := u.checkStorage(); err != nil {
		return 0, err
	}
	dir = filepath.Clean(dir)
	m, raw, err := loadManifest(dir)
	if err != nil {
		return 0, err
	}
	id := m.ID
	sign := u.Sign
	// The directory uses the Core session start day even if capture started after midnight.
	day := filepath.Base(filepath.Dir(dir))
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		return 0, err
	}
	if err := checkSigningPolicy(m.SignatureVersion, sign); err != nil {
		return 0, err
	}
	// Backfill unsigned recordings created before per-part hashes were added.
	republish := m.SignatureVersion == 0 && (sign != nil || slices.ContainsFunc(m.Files, func(p Part) bool {
		return p.SHA256 == ""
	}))
	// Validate the optional video before uploading either part. If only the
	// video is missing or damaged, preserve the terminal audit trail.
	if len(m.Files) == 2 && m.SignatureVersion == 0 {
		video := m.Files[1]
		current, _, err := videoPart(dir, video.Name)
		if err != nil && !errors.Is(err, os.ErrNotExist) && videoIOError(err) {
			return 0, err
		}
		if err != nil || current.Size != video.Size || current.Duration != video.Duration {
			logger.Warnf("Session %s: X11 replay missing or damaged, uploading terminal only", id)
			m.Type, m.Files = "asciicast", m.Files[:1]
			republish = true
		}
	}
	if err := m.checkParts(dir); err != nil {
		return 0, err
	}
	if republish {
		err = m.publish(dir, sign)
	} else if sign != nil {
		// Preserve the exact bytes (including any fields from an older recorder) on retry.
		err = sign.ResumeReplayManifest(dir, id, raw)
	}
	if err != nil {
		return 0, err
	}
	parts := make([]string, 0, len(m.Files)+2)
	for _, part := range m.Files {
		parts = append(parts, part.Name)
	}
	return u.uploadFiles(dir, day, id, parts, 4)
}

// The manifest commits the recording, so send it last on each backend.
// Retrying the whole bundle uses the same signature and exact manifest bytes.
func (u Uploader) uploadFiles(dir, day, id string, parts []string, attempts int) (int64, error) {
	if u.Sign != nil {
		parts = append(parts, id+model.SuffixReplaySig)
	}
	files := append(parts, id+model.SuffixReplayJson)
	var total int64
	for _, name := range files {
		size, err := partFileSize(filepath.Join(dir, name))
		if err != nil {
			return 0, err
		}
		total += size
	}
	upload := func(send func(path, target string) error) error {
		for _, name := range files {
			path := filepath.Join(dir, name)
			target := filepath.ToSlash(filepath.Join(day, id, name))
			var err error
			for range attempts {
				if err = send(path, target); err == nil {
					break
				}
			}
			if err != nil {
				return fmt.Errorf("upload %s: %w", name, err)
			}
		}
		return nil
	}
	if u.Storage != nil {
		err := upload(u.Storage.Upload)
		if err == nil {
			return total, nil
		}
		if u.Storage.TypeName() == "server" || u.Core == nil {
			return 0, err
		}
		logger.Warnf("Session %s: replay storage %s failed, falling back to Core: %v", id, u.Storage.TypeName(), err)
	}
	if err := upload(func(path, _ string) error {
		return u.Core.UploadReplay(id, path, model.Version5)
	}); err != nil {
		return 0, err
	}
	return total, nil
}
