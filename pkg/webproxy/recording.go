package webproxy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/replay"
)

const (
	recordingPathPrefix = "/_jumpserver/web-recordings"
	maxRecordingTimeMS  = int64((24 * time.Hour) / time.Millisecond)
)

var (
	errInvalidWebSessionID = errors.New("invalid Web session_id: create a Web session before starting recording")
	errRecordingNotFound   = errors.New("recording not found")
	errEmptyRecording      = errors.New("recording has no video chunks")
)

type recordingManager struct {
	mu         sync.Mutex
	root       string
	ffmpegPath string
	sessions   map[string]*webRecording
}

type webRecording struct {
	session       *model.Session
	mu            sync.Mutex
	id            string
	sessionID     string
	dir           string
	targetURL     string
	width         int
	height        int
	startedAt     time.Time
	closed        bool
	format        string
	chunkCount    int
	videoBytes    int64
	lastChunkHash [sha256.Size]byte
	resized       bool
}

// The closed inputs and these settings are sufficient to repeat an interrupted encode.
type recordingMetadata struct {
	Width     int       `json:"width"`
	Height    int       `json:"height"`
	StartedAt time.Time `json:"started_at"`
	Format    string    `json:"format"`
	Resized   bool      `json:"resized,omitempty"`
}

type recordingResult struct {
	ID         string `json:"id"`
	SessionID  string `json:"-"`
	Path       string `json:"path"`
	DurationMS int64  `json:"duration_ms"`
	ChunkCount int    `json:"chunk_count"`
}

func newRecordingManager(root, ffmpegPath string) (*recordingManager, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("create Web recording root: %w", err)
	}
	manager := &recordingManager{
		root:       root,
		ffmpegPath: ffmpegPath,
		sessions:   make(map[string]*webRecording),
	}
	return manager, nil
}

func (m *recordingManager) start(sessionID, targetURL, format string, width, height int) (*webRecording, error) {
	if _, err := uuid.Parse(sessionID); err != nil {
		return nil, errInvalidWebSessionID
	}
	id, err := randomRecordingID()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(m.root, ".tmp", "web", id, "source")
	if err = os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create Web recording directory: %w", err)
	}
	recording := &webRecording{
		id:        id,
		sessionID: sessionID,
		dir:       dir,
		targetURL: sanitizedRecordingURL(targetURL),
		format:    format,
		width:     width,
		height:    height,
		startedAt: time.Now().UTC(),
	}
	m.mu.Lock()
	m.sessions[id] = recording
	m.mu.Unlock()
	return recording, nil
}

func (m *recordingManager) finish(ctx context.Context, id string, durationMS int64) (recordingResult, error) {
	recording, err := m.lockRecording(id)
	if err != nil {
		return recordingResult{}, err
	}
	recording.closed = true
	metadata := recordingMetadata{Width: recording.width, Height: recording.height,
		StartedAt: recording.startedAt, Format: recording.format, Resized: recording.resized}
	dir, err := recording.publish(m.root, metadata)
	if err == nil || errors.Is(err, errEmptyRecording) {
		m.forget(id)
	}
	recording.mu.Unlock()
	if err != nil {
		return recordingResult{}, err
	}
	if err = metadata.finalize(ctx, dir, m.ffmpegPath); err != nil {
		return recordingResult{}, err
	}
	replayPath := filepath.Join(dir, recording.sessionID+".replay.json")
	return recordingResult{
		ID:         id,
		SessionID:  recording.sessionID,
		Path:       replayPath,
		DurationMS: durationMS,
		ChunkCount: recording.chunkCount,
	}, nil
}

// A failed handoff leaves the closed chunks in staging for another finish attempt.
func (recording *webRecording) publish(root string, metadata recordingMetadata) (string, error) {
	staging := filepath.Dir(recording.dir)
	if recording.chunkCount == 0 {
		_ = os.RemoveAll(staging)
		return "", errEmptyRecording
	}
	metadataJSON, err := json.Marshal(metadata)
	if err != nil {
		return "", err
	}
	if err = os.WriteFile(filepath.Join(recording.dir, "recording.json"), metadataJSON, 0600); err != nil {
		return "", err
	}
	if err = replay.SaveSessionLabels(staging, recording.session); err != nil {
		return "", err
	}
	day := recording.startedAt
	if recording.session != nil && !recording.session.DateStart.IsZero() {
		day = recording.session.DateStart.Time
	}
	replayDir := filepath.Join(root, day.UTC().Format(time.DateOnly))
	if err = os.MkdirAll(replayDir, 0o700); err != nil {
		return "", fmt.Errorf("create Web replay directory: %w", err)
	}
	dir := filepath.Join(replayDir, recording.sessionID)
	// Hand off all closed inputs together. From here startup recovery can repeat
	// encoding and publish the same part even if this process stops.
	if err = os.Rename(staging, dir); err != nil {
		return "", fmt.Errorf("publish Web recording inputs: %w", err)
	}
	return dir, nil
}

func (m *recordingManager) lookup(id string) *webRecording {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[id]
}

func (m *recordingManager) sessionID(id string) string {
	if recording := m.lookup(id); recording != nil {
		return recording.sessionID
	}
	return ""
}

// Serialize finish and cancel for this recording without blocking other sessions.
func (m *recordingManager) lockRecording(id string) (*webRecording, error) {
	recording := m.lookup(id)
	if recording == nil {
		return nil, errRecordingNotFound
	}
	recording.mu.Lock()
	if m.lookup(id) != recording {
		// A preceding finish or cancel removed it while we waited.
		recording.mu.Unlock()
		return nil, errRecordingNotFound
	}
	return recording, nil
}

func (m *recordingManager) forget(id string) {
	m.mu.Lock()
	delete(m.sessions, id)
	m.mu.Unlock()
}

func (m *recordingManager) cancel(id string) (string, error) {
	recording, err := m.lockRecording(id)
	if err != nil {
		return "", err
	}
	if recording.closed {
		recording.mu.Unlock()
		return "", errRecordingNotFound
	}
	recording.closed = true
	m.forget(id)
	recording.mu.Unlock()
	return recording.sessionID, os.RemoveAll(filepath.Dir(recording.dir))
}

func (s *Server) serveRecording(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	auth := s.authenticateProxy(r)
	if auth == nil {
		requireProxyAuth(w)
		return
	}
	if s.recordings == nil {
		http.Error(w, "Web recording is disabled", http.StatusNotFound)
		return
	}
	if s.coreService == nil {
		http.Error(w, "Core Web session service is disabled", http.StatusServiceUnavailable)
		return
	}

	path := strings.Trim(strings.TrimPrefix(r.URL.Path, recordingPathPrefix), "/")
	parts := strings.Split(path, "/")
	sessionID := auth.id
	if sessionID == "" || (path != "" && s.recordings.sessionID(parts[0]) != sessionID) {
		http.Error(w, "recording does not belong to this proxy session", http.StatusForbidden)
		return
	}
	switch {
	case path == "" && r.Method == http.MethodPost:
		s.startRecording(w, r, sessionID)
	case len(parts) == 2 && parts[1] == "chunks" && r.Method == http.MethodPost:
		s.addRecordingVideoChunk(w, r, parts[0])
	case len(parts) == 2 && parts[1] == "finish" && r.Method == http.MethodPost:
		s.finishRecording(w, r, parts[0])
	case len(parts) == 1 && r.Method == http.MethodDelete:
		s.cancelRecording(w, parts[0])
	default:
		http.Error(w, "recording endpoint not found", http.StatusNotFound)
	}
}

func (s *Server) cancelRecording(w http.ResponseWriter, id string) {
	sessionID, err := s.recordings.cancel(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}

	s.releaseRecording(sessionID, id)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) releaseRecording(sessionID, id string) {
	s.auth.mu.Lock()
	defer s.auth.mu.Unlock()
	if owner := s.auth.sessions[sessionID]; owner != nil && owner.recordingID == id {
		owner.recordingID = ""
	}
}

func (s *Server) startRecording(w http.ResponseWriter, r *http.Request, sessionID string) {
	setting, err := s.coreService.GetPublicSetting()
	if err != nil {
		http.Error(w, "Unable to validate Web recording license", http.StatusServiceUnavailable)
		return
	}
	if !setting.ValidLicense {
		http.Error(w, "Web recording requires a valid enterprise license", http.StatusForbidden)
		return
	}
	var request struct {
		SessionID string `json:"session_id"`
		TargetURL string `json:"target_url"`
		Width     int    `json:"width"`
		Height    int    `json:"height"`
		Format    string `json:"format"`
	}
	if err := decodeLimitedJSON(w, r, &request); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := validateVideoFormat(request.Format, request.Width, request.Height); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if request.SessionID != sessionID {
		http.Error(w, "recording session_id does not belong to this proxy session", http.StatusForbidden)
		return
	}
	s.auth.mu.Lock()
	owner := s.auth.sessions[sessionID]
	if owner == nil {
		s.auth.mu.Unlock()
		requireProxyAuth(w)
		return
	}
	if owner.recordingID != "" {
		s.auth.mu.Unlock()
		http.Error(w, "this proxy session already has a recording", http.StatusConflict)
		return
	}
	recording, err := s.recordings.start(request.SessionID, request.TargetURL, request.Format, request.Width, request.Height)
	if err == nil {
		recording.session = &owner.session
		owner.recordingID = recording.id
	}
	s.auth.mu.Unlock()
	if err != nil {
		if errors.Is(err, errInvalidWebSessionID) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		logger.Errorf("Start Web recording failed: %s", err)
		http.Error(w, "unable to start recording", http.StatusInternalServerError)
		return
	}
	logger.Infof("Web recording %s started for %s", recording.id, recording.targetURL)
	writeRecordingJSON(w, http.StatusCreated, map[string]string{"id": recording.id, "format": recording.format})
}

func (s *Server) finishRecording(w http.ResponseWriter, r *http.Request, id string) {
	var request struct {
		DurationMS int64 `json:"duration_ms"`
	}
	if err := decodeLimitedJSON(w, r, &request); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if request.DurationMS < 0 || request.DurationMS > maxRecordingTimeMS {
		http.Error(w, "invalid recording duration", http.StatusBadRequest)
		return
	}
	sessionID := s.recordings.sessionID(id)
	if sessionID == "" {
		http.Error(w, "recording not found", http.StatusNotFound)
		return
	}

	result, err := s.recordings.finish(r.Context(), id, request.DurationMS)
	if errors.Is(err, errRecordingNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		if errors.Is(err, errEmptyRecording) {
			s.releaseRecording(sessionID, id)
		}
		logger.Errorf("Finish Web recording %s for session %s failed: %s", id, sessionID, err)
		_, _ = s.coreService.SessionReplayFailed(sessionID, model.SessionReplayErrConvertFailed)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	logger.Infof("Web recording %s generated at %s (%d chunks, %d ms)", result.ID, result.Path, result.ChunkCount, result.DurationMS)
	if err = s.uploadRecording(result); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	result.Path = ""
	writeRecordingJSON(w, http.StatusOK, result)
}

// A revoked or abandoned proxy session cannot send a final authenticated request.
// Preserve and upload the video chunks already received when the shared session closes.
func (s *Server) finishSessionRecording(sessionID, id string) {
	if id == "" || s.recordings == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	result, err := s.recordings.finish(ctx, id, 0)
	cancel()
	if errors.Is(err, errRecordingNotFound) {
		return // The client already claimed finalization or cancelled the recording.
	}
	if err != nil {
		// The proxy session is gone, so no client can retry this recording.
		s.recordings.forget(id)
		_, _ = s.coreService.SessionReplayFailed(sessionID, model.SessionReplayErrConvertFailed)
	} else {
		err = s.uploadRecording(result)
	}
	if err != nil {
		logger.Errorf("Finish Web recording %s on session close failed: %s", id, err)
	}
}

func (s *Server) uploadRecording(result recordingResult) error {
	dir := filepath.Dir(result.Path)
	s.recordReplayLifecycle(result.SessionID, model.ReplayUploadStart, "")
	// A short Web session can start and finish before the SSH config refreshes after a key rotation.
	cfg, err := s.coreService.GetTerminalConfig()
	if err != nil {
		s.recordReplayUploadFailure(result.SessionID, err)
		return fmt.Errorf("get terminal config for Web replay: %w", err)
	}
	uploader := replay.Uploader{Core: s.coreService, Sign: cfg.ReplaySignerWithRefresh(s.coreService.GetTerminalConfig)}
	size, err := uploader.Upload(dir)
	if err != nil {
		s.recordReplayUploadFailure(result.SessionID, err)
		return fmt.Errorf("upload Web replay to Core: %w", err)
	}
	if _, err = s.coreService.FinishReplyWithSize(result.SessionID, size); err != nil {
		s.recordReplayUploadFailure(result.SessionID, err)
		return fmt.Errorf("finish Core Web replay: %w", err)
	}
	s.recordReplayLifecycle(result.SessionID, model.ReplayUploadSuccess, "")
	if err = os.RemoveAll(dir); err != nil {
		logger.Warnf("Remove uploaded Web replay %s failed: %s", result.Path, err)
	}
	logger.Infof("Web recording %s uploaded to Core for session %s", result.ID, result.SessionID)
	return nil
}

func (s *Server) recordReplayUploadFailure(sessionID string, err error) {
	_, _ = s.coreService.SessionReplayFailed(sessionID, model.SessionReplayErrUploadFailed)
	s.recordReplayLifecycle(sessionID, model.ReplayUploadFailure, strings.ReplaceAll(err.Error(), ",", " "))
}

func (s *Server) recordReplayLifecycle(sessionID string, event model.LifecycleEvent, reason string) {
	if err := s.coreService.RecordSessionLifecycleLog(sessionID, event, model.SessionLifecycleLog{Reason: reason}); err != nil {
		logger.Errorf("Record Web session %s lifecycle %s failed: %s", sessionID, event, err)
	}
}

func decodeLimitedJSON(w http.ResponseWriter, r *http.Request, value any) error {
	body := http.MaxBytesReader(w, r.Body, 4096)
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return fmt.Errorf("invalid JSON request: %w", err)
	}
	return nil
}

func writeRecordingJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func randomRecordingID() (string, error) {
	data := make([]byte, 16)
	if _, err := rand.Read(data); err != nil {
		return "", fmt.Errorf("generate recording ID: %w", err)
	}
	return hex.EncodeToString(data), nil
}

func sanitizedRecordingURL(value string) string {
	parsed, err := url.Parse(value)
	if err != nil {
		return ""
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String()
}
