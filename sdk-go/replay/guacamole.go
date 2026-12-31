package replay

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/model"
)

// GuacamoleManifest retains the session fields and stream timestamps used
// by Guacamole players and the video worker.
type GuacamoleManifest struct {
	model.Session
	DateEnd    common.UTCTime `json:"date_end,omitempty"`
	ReplayType string         `json:"type,omitempty"`

	PartMetas        []GuacamolePart `json:"files,omitempty"`
	SizeBasis        string          `json:"size_basis,omitempty"`
	SignatureVersion int             `json:"signature_version,omitempty"`
}

type GuacamolePart struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256,omitempty"`
	PartMeta
}

// The worker consumes original stream lengths. Final manifests use the stored
// gzip length, covering the same bytes as GuacamolePart.SHA256.
type PartMeta struct {
	StartTime int64 `json:"start,omitempty"`
	EndTime   int64 `json:"end,omitempty"`
	Duration  int64 `json:"duration,omitempty"`
	Size      int64 `json:"size,omitempty"`
}

func (m *GuacamoleManifest) sortAndValidate() error {
	if !model.ValidReplaySessionID(m.ID) || m.DateStart.IsZero() || len(m.PartMetas) == 0 {
		return errors.New("invalid Guacamole replay session")
	}
	// Only the decimal index varies in a valid name. Sort by digit count
	// first so directory listings put part 10 after part 9.
	slices.SortFunc(m.PartMetas, func(a, b GuacamolePart) int {
		return cmp.Or(cmp.Compare(len(a.Name), len(b.Name)), strings.Compare(a.Name, b.Name))
	})
	for i, part := range m.PartMetas {
		if part.Name != fmt.Sprintf("%s.%d%s", m.ID, i, model.SuffixPartReplay) {
			return fmt.Errorf("invalid Guacamole replay part %q", part.Name)
		}
	}
	return nil
}

// Prepare commits the unsigned part list and digests before either the
// Worker or signing can fail. Retries no longer depend on the raw capture.
func (m *GuacamoleManifest) Prepare(source, dir string) error {
	if err := m.sortAndValidate(); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, replayDirMode); err != nil {
		return err
	}
	for i, part := range m.PartMetas {
		path := filepath.Join(source, strings.TrimSuffix(part.Name, model.SuffixGz))
		size, err := partFileSize(path)
		if err != nil {
			return err
		}
		digest, err := common.CompressToGzipFileWithSHA256(path, filepath.Join(dir, part.Name))
		if err != nil {
			return fmt.Errorf("compress %s: %w", part.Name, err)
		}
		m.PartMetas[i].Size, m.PartMetas[i].SHA256 = size, digest
	}
	return m.PublishForWorker(dir)
}

// LoadGuacamole recovers a completed staging directory, including the
// original manifest used for a pending Worker handoff.
func LoadGuacamole(dir, id string) (GuacamoleManifest, error) {
	m, _, err := loadGuacamole(dir, id)
	return m, err
}

func loadGuacamole(dir, id string) (GuacamoleManifest, []byte, error) {
	var m GuacamoleManifest
	raw, err := readManifest(dir, id)
	if err != nil {
		return m, nil, err
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, nil, err
	}
	if m.ID != id || m.ReplayType != "guacamole" {
		return m, nil, errors.New("invalid Guacamole replay manifest")
	}
	return m, raw, m.sortAndValidate()
}

// PublishForWorker keeps the decompressed lengths checked by Video Worker.
func (m GuacamoleManifest) PublishForWorker(dir string) error {
	if err := m.sortAndValidate(); err != nil {
		return err
	}
	if err := checkSigningPolicy(m.SignatureVersion, nil); err != nil {
		return err
	}
	if m.SizeBasis != "" {
		return errors.New("cannot use stored sizes for Video Worker")
	}
	for _, part := range m.PartMetas {
		if part.Size <= 0 {
			return errors.New("missing original Guacamole stream size")
		}
	}
	return m.write(dir, nil)
}

// Publish snapshots the files in final storage order without changing the
// original stream lengths needed for a subsequent worker attempt.
func (m GuacamoleManifest) Publish(dir string, sign model.ReplaySigner) error {
	return m.publish(dir, sign)
}

func (m *GuacamoleManifest) publish(dir string, sign model.ReplaySigner) error {
	if err := m.sortAndValidate(); err != nil {
		return err
	}
	if err := checkSigningPolicy(m.SignatureVersion, sign); err != nil {
		return err
	}
	m.PartMetas = slices.Clone(m.PartMetas)
	for i := range m.PartMetas {
		part := &m.PartMetas[i]
		size, err := partFileSize(filepath.Join(dir, part.Name))
		if err != nil {
			return err
		}
		originalSize := part.Size
		if m.SizeBasis == "stored" {
			if part.Size != size {
				return fmt.Errorf("replay part size changed: %s", part.Name)
			}
			originalSize = 0
		}
		if err := checkPartDigest(dir, part.Name, &part.SHA256, m.SignatureVersion, originalSize); err != nil {
			return err
		}
		part.Size = size
	}
	m.SizeBasis = "stored"
	return m.write(dir, sign)
}

func (m GuacamoleManifest) write(dir string, sign model.ReplaySigner) error {
	m.ReplayType = "guacamole"
	if sign != nil {
		m.SignatureVersion = model.ReplaySignatureVersion
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return model.PublishReplayManifest(dir, m.ID, raw, sign)
}

func (u Uploader) storedGuacamole(dir, id string) (GuacamoleManifest, error) {
	m, raw, err := loadGuacamole(dir, id)
	if err != nil {
		return m, err
	}
	if m.SignatureVersion != model.ReplaySignatureVersion || m.SizeBasis != "stored" {
		return m, errors.New("invalid stored Guacamole signing policy")
	}
	for _, part := range m.PartMetas {
		if err := checkPart(dir, part.Name, part.Size, &part.SHA256, m.SignatureVersion); err != nil {
			return m, err
		}
	}
	return m, u.Sign.ResumeReplayManifest(dir, id, raw)
}

// UploadGuacamole publishes the final recording after any worker hand-off decision.
func (u Uploader) UploadGuacamole(dir string, m GuacamoleManifest) (int64, error) {
	if err := u.checkStorage(); err != nil {
		return 0, err
	}
	if !model.ValidReplaySessionID(m.ID) {
		return 0, errors.New("invalid Guacamole session ID")
	}
	_, err := os.Lstat(filepath.Join(dir, m.ID+model.SuffixReplaySig))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	if err == nil || m.SignatureVersion != 0 {
		m, err = u.storedGuacamole(dir, m.ID)
		if err != nil {
			return 0, err
		}
	} else if err := m.publish(dir, u.Sign); err != nil {
		return 0, err
	}
	parts := make([]Part, 0, len(m.PartMetas)+2)
	for _, part := range m.PartMetas {
		parts = append(parts, Part{Name: part.Name, Size: part.Size, SHA256: part.SHA256})
	}
	return u.uploadFiles(dir, m.DateStart.UTC().Format(time.DateOnly), m.ID, parts, 1)
}
