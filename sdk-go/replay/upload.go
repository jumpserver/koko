package replay

import (
	"errors"
	"fmt"
	"io"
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

func (p Part) validateVideo(dir string) error {
	current, _, err := videoPart(dir, p.Name)
	if err != nil {
		return err
	}
	if current.Size != p.Size || current.Duration != p.Duration {
		return fmt.Errorf("MP4 size or duration changed: %s", p.Name)
	}
	return nil
}

func (m *Manifest) checkParts(dir string) error {
	// A newly computed digest alone cannot tell if a legacy standalone movie is intact.
	legacyVideo := m.Type == "mp4" && m.SignatureVersion == 0 && m.Files[0].SHA256 == ""
	for i := range m.Files {
		part := &m.Files[i]
		if err := checkPart(dir, part.Name, part.Size, &part.SHA256, m.SignatureVersion); err != nil {
			return err
		}
	}
	if legacyVideo {
		return m.Files[0].validateVideo(dir)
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
		err := m.Files[1].validateVideo(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) && videoIOError(err) {
			return 0, err
		}
		if err != nil {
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
	return u.uploadFiles(dir, day, id, m.Files, 4)
}

var errUploadChanged = errors.New("replay changed during upload")

func (p Part) verifyUpload(dir string) error {
	if err := checkPart(dir, p.Name, p.Size, &p.SHA256, model.ReplaySignatureVersion); err != nil {
		return fmt.Errorf("%w: %w", errUploadChanged, err)
	}
	return nil
}

// Storage clients open a path themselves. Keep one private, read-only copy
// while sending this file so a change to the recording cannot alter the upload.
func (p Part) snapshot(dir, tmp string) (os.FileInfo, error) {
	source, err := os.OpenInRoot(dir, p.Name)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != p.Size {
		return nil, errUploadChanged
	}
	root, err := os.OpenRoot(tmp)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	file, err := root.OpenFile(p.Name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0400)
	if err != nil {
		return nil, err
	}
	_, err = io.CopyN(file, source, p.Size)
	return info, errors.Join(err, file.Close())
}

func (p Part) send(dir, target string, attempts int, upload func(string, string) error) error {
	tmp, err := os.MkdirTemp(dir, ".replay-upload-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	original, err := p.snapshot(dir, tmp)
	if err != nil {
		return fmt.Errorf("stage %s: %w", p.Name, err)
	}
	path := filepath.Join(tmp, p.Name)
	for range attempts {
		if changed := p.verifyUpload(tmp); changed != nil {
			return changed
		}
		err = upload(path, target)
		// A retry must not silently discard a changed source on confirmation.
		current, statErr := os.Lstat(filepath.Join(dir, p.Name))
		if err != nil || statErr != nil || !os.SameFile(original, current) ||
			current.Size() != p.Size || !current.ModTime().Equal(original.ModTime()) {
			if changed := p.verifyUpload(dir); changed != nil {
				return changed
			}
		}
		if err == nil {
			return nil
		}
	}
	return fmt.Errorf("upload %s: %w", p.Name, err)
}

// Pin the exact signature and manifest bytes for retries on either backend.
func (u Uploader) uploadMetadata(dir, id string) ([]Part, error) {
	var names []string
	if u.Sign != nil {
		names = append(names, id+model.SuffixReplaySig)
	}
	names = append(names, id+model.SuffixReplayJson)
	files := make([]Part, 0, len(names))
	for _, name := range names {
		path := filepath.Join(dir, name)
		size, err := partFileSize(path)
		if err != nil {
			return nil, err
		}
		digest, err := common.FileSHA256(path)
		if err != nil {
			return nil, err
		}
		files = append(files, Part{Name: name, Size: size, SHA256: digest})
	}
	return files, nil
}

// The manifest commits the recording, so send it last on each backend.
func (u Uploader) uploadFiles(dir, day, id string, parts []Part, attempts int) (int64, error) {
	metadata, err := u.uploadMetadata(dir, id)
	if err != nil {
		return 0, err
	}
	files := append(parts, metadata...)
	var total int64
	for _, file := range files {
		total += file.Size
	}
	upload := func(send func(path, target string) error) error {
		for _, file := range files {
			target := filepath.ToSlash(filepath.Join(day, id, file.Name))
			if err := file.send(dir, target, attempts, send); err != nil {
				return err
			}
		}
		return nil
	}
	if u.Storage != nil {
		err = upload(u.Storage.Upload)
		if err == nil {
			return total, nil
		}
		if errors.Is(err, errUploadChanged) || u.Storage.TypeName() == "server" || u.Core == nil {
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
