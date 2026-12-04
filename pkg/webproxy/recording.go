package webproxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jumpserver-dev/sdk-go/model"
	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/pkg/replay"
)

const (
	recordingPathPrefix = "/_jumpserver/web-recordings"
	maxFrameSize        = 2 << 20
	maxRecordingTimeMS  = int64((24 * time.Hour) / time.Millisecond)
)

var (
	errInvalidWebSessionID = errors.New("invalid Web session_id: create a Web session before starting recording")
	errRecordingNotFound   = errors.New("recording not found")
	errEmptyRecording      = errors.New("recording has no frames")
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
	frames        []recordedFrame
	lastHash      [sha256.Size]byte
	hasLastHash   bool
	lastTimestamp int64
	closed        bool
	format        string
	chunkCount    int
	videoBytes    int64
	lastChunkHash [sha256.Size]byte
	resized       bool
}

type recordedFrame struct {
	Name        string `json:"name"`
	TimestampMS int64  `json:"timestamp_ms"`
}

// The closed inputs and these settings are sufficient to repeat an interrupted encode.
type recordingMetadata struct {
	Width     int       `json:"width"`
	Height    int       `json:"height"`
	StartedAt time.Time `json:"started_at"`
	Format    string    `json:"format,omitempty"`
	Resized   bool      `json:"resized,omitempty"`
}

type recordingResult struct {
	ID         string `json:"id"`
	SessionID  string `json:"-"`
	Path       string `json:"path"`
	FrameCount int    `json:"frame_count"`
	DurationMS int64  `json:"duration_ms"`
	ChunkCount int    `json:"chunk_count,omitempty"`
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

func (m *recordingManager) start(sessionID, targetURL string, width, height int) (*webRecording, error) {
	if _, err := uuid.Parse(sessionID); err != nil {
		return nil, errInvalidWebSessionID
	}
	id, err := randomRecordingID()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(m.root, ".tmp", "web", id, "source")
	if err = os.MkdirAll(filepath.Join(dir, "frames"), 0o700); err != nil {
		return nil, fmt.Errorf("create Web recording directory: %w", err)
	}
	recording := &webRecording{
		id:        id,
		sessionID: sessionID,
		dir:       dir,
		targetURL: sanitizedRecordingURL(targetURL),
		width:     width,
		height:    height,
		startedAt: time.Now().UTC(),
	}
	m.mu.Lock()
	m.sessions[id] = recording
	m.mu.Unlock()
	return recording, nil
}

func (m *recordingManager) frame(id string, timestampMS int64, jpeg []byte) (bool, int, error) {
	m.mu.Lock()
	recording := m.sessions[id]
	m.mu.Unlock()
	if recording == nil {
		return false, 0, errRecordingNotFound
	}
	return recording.addFrame(timestampMS, jpeg)
}

func (m *recordingManager) finish(ctx context.Context, id string, durationMS int64) (recordingResult, error) {
	m.mu.Lock()
	recording := m.sessions[id]
	if recording != nil {
		delete(m.sessions, id)
	}
	m.mu.Unlock()
	if recording == nil {
		return recordingResult{}, errRecordingNotFound
	}

	recording.mu.Lock()
	recording.closed = true
	if durationMS < recording.lastTimestamp {
		durationMS = recording.lastTimestamp
	}
	recording.lastTimestamp = durationMS
	metadata := recordingMetadata{Width: recording.width, Height: recording.height,
		StartedAt: recording.startedAt, Format: recording.format, Resized: recording.resized}
	recording.mu.Unlock()
	staging := filepath.Dir(recording.dir)
	if len(recording.frames) == 0 && recording.chunkCount == 0 {
		_ = os.RemoveAll(staging)
		return recordingResult{}, errEmptyRecording
	}
	if recording.format == "" {
		if err := writeFrameTimeline(recording.dir, recording.frames, durationMS); err != nil {
			return recordingResult{}, err
		}
	}
	metadataJSON, err := json.Marshal(metadata)
	if err != nil {
		return recordingResult{}, err
	}
	if err = os.WriteFile(filepath.Join(recording.dir, "recording.json"), metadataJSON, 0600); err != nil {
		return recordingResult{}, err
	}
	if err = replay.SaveSessionLabels(staging, recording.session); err != nil {
		return recordingResult{}, err
	}
	day := recording.startedAt
	if recording.session != nil && !recording.session.DateStart.IsZero() {
		day = recording.session.DateStart.Time
	}
	replayDir := filepath.Join(m.root, day.UTC().Format(time.DateOnly))
	if err = os.MkdirAll(replayDir, 0o700); err != nil {
		return recordingResult{}, fmt.Errorf("create Web replay directory: %w", err)
	}
	dir := filepath.Join(replayDir, recording.sessionID)
	// Hand off all closed inputs together. From here startup recovery can repeat
	// encoding and publish the same part even if this process stops.
	if err = os.Rename(staging, dir); err != nil {
		return recordingResult{}, fmt.Errorf("publish Web recording inputs: %w", err)
	}
	if err = metadata.finalize(ctx, dir, m.ffmpegPath); err != nil {
		return recordingResult{}, err
	}
	replayPath := filepath.Join(dir, recording.sessionID+".replay.json")
	return recordingResult{
		ID:         id,
		SessionID:  recording.sessionID,
		Path:       replayPath,
		FrameCount: len(recording.frames),
		DurationMS: durationMS,
		ChunkCount: recording.chunkCount,
	}, nil
}

func (m *recordingManager) sessionID(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if recording := m.sessions[id]; recording != nil {
		return recording.sessionID
	}
	return ""
}

func (m *recordingManager) cancel(id string) (string, error) {
	m.mu.Lock()
	recording := m.sessions[id]
	if recording != nil {
		delete(m.sessions, id)
	}
	m.mu.Unlock()
	if recording == nil {
		return "", errRecordingNotFound
	}
	recording.mu.Lock()
	recording.closed = true
	recording.mu.Unlock()
	return recording.sessionID, os.RemoveAll(filepath.Dir(recording.dir))
}

func (r *webRecording) addFrame(timestampMS int64, frameData []byte) (bool, int, error) {
	if timestampMS < 0 || timestampMS > maxRecordingTimeMS {
		return false, 0, errors.New("invalid frame timestamp")
	}
	if len(frameData) < 4 || frameData[0] != 0xff || frameData[1] != 0xd8 || frameData[len(frameData)-2] != 0xff || frameData[len(frameData)-1] != 0xd9 {
		return false, 0, errors.New("invalid JPEG frame")
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.format != "" {
		return false, 0, errors.New("video recording does not accept JPEG frames")
	}
	if r.closed {
		return false, len(r.frames), errors.New("recording is closed")
	}
	if timestampMS < r.lastTimestamp {
		return false, len(r.frames), errors.New("frame timestamps must be monotonic")
	}
	r.lastTimestamp = timestampMS
	hash := sha256.Sum256(frameData)
	if r.hasLastHash && hash == r.lastHash {
		return false, len(r.frames), nil
	}

	name := fmt.Sprintf("%08d.jpg", len(r.frames)+1)
	if len(r.frames) == 0 {
		if dimensions, err := jpeg.DecodeConfig(bytes.NewReader(frameData)); err == nil {
			r.width = dimensions.Width
			r.height = dimensions.Height
		}
	}
	if err := os.WriteFile(filepath.Join(r.dir, "frames", name), frameData, 0o600); err != nil {
		return false, len(r.frames), fmt.Errorf("write Web recording frame: %w", err)
	}
	r.frames = append(r.frames, recordedFrame{Name: name, TimestampMS: timestampMS})
	r.lastHash = hash
	r.hasLastHash = true
	return true, len(r.frames), nil
}

func writeFrameTimeline(dir string, frames []recordedFrame, durationMS int64) error {
	var concat strings.Builder
	for index, frame := range frames {
		frameDurationMS := durationMS - frame.TimestampMS
		if index+1 < len(frames) {
			frameDurationMS = frames[index+1].TimestampMS - frame.TimestampMS
		}
		if frameDurationMS < 100 {
			frameDurationMS = 100
		}
		fmt.Fprintf(&concat, "file 'frames/%s'\nduration %.3f\n", frame.Name, float64(frameDurationMS)/1000)
	}
	fmt.Fprintf(&concat, "file 'frames/%s'\n", frames[len(frames)-1].Name)
	if err := os.WriteFile(filepath.Join(dir, "frames.ffconcat"), []byte(concat.String()), 0o600); err != nil {
		return fmt.Errorf("write Web recording timeline: %w", err)
	}
	return nil
}

func (m recordingMetadata) encodeMP4(ctx context.Context, dir, ffmpegPath string) error {
	if ffmpegPath == "" {
		ffmpegPath = "ffmpeg"
	}
	if m.Format != "" {
		return m.encodeVideoMP4(ctx, dir, ffmpegPath)
	}

	encodeCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(
		encodeCtx,
		ffmpegPath,
		"-nostdin", "-loglevel", "error", "-y",
		"-threads", "2", "-filter_threads", "1",
		"-f", "concat",
		"-safe", "1",
		"-i", "frames.ffconcat",
		"-an",
		"-vf", "scale=trunc(iw/2)*2:trunc(ih/2)*2",
		"-c:v", "libx264", "-threads", "2",
		"-pix_fmt", "yuv420p",
		"-movflags", "+faststart",
		"recording.mp4",
	)
	cmd.Dir = dir
	var diagnostics recordingErrorBuffer
	cmd.Stderr = &diagnostics
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("generate Web recording MP4: %w: %s", err, diagnostics.data)
	}
	return nil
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
	case len(parts) == 2 && parts[1] == "frames" && r.Method == http.MethodPost:
		s.addRecordingFrame(w, r, parts[0])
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
		Format    string `json:"format,omitempty"`
	}
	if err := decodeLimitedJSON(w, r, &request); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if request.Width < 1 || request.Width > 8192 || request.Height < 1 || request.Height > 8192 {
		http.Error(w, "invalid recording dimensions", http.StatusBadRequest)
		return
	}
	if request.Format != "" && request.Format != "mp4" && request.Format != "webm" {
		http.Error(w, "invalid recording format", http.StatusBadRequest)
		return
	}
	if request.Format != "" && (request.Width > 1920 || request.Height > 1080) {
		http.Error(w, "video recording exceeds 1080p", http.StatusBadRequest)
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
	recording, err := s.recordings.start(request.SessionID, request.TargetURL, request.Width, request.Height)
	if err == nil {
		recording.format = request.Format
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

func (s *Server) addRecordingFrame(w http.ResponseWriter, r *http.Request, id string) {
	if mediaType := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0])); mediaType != "image/jpeg" {
		http.Error(w, "recording frames must use image/jpeg", http.StatusUnsupportedMediaType)
		return
	}
	timestampMS, err := strconv.ParseInt(r.URL.Query().Get("timestamp_ms"), 10, 64)
	if err != nil {
		http.Error(w, "invalid frame timestamp", http.StatusBadRequest)
		return
	}
	body := http.MaxBytesReader(w, r.Body, maxFrameSize)
	jpeg, err := io.ReadAll(body)
	if err != nil {
		http.Error(w, "frame exceeds size limit", http.StatusRequestEntityTooLarge)
		return
	}
	accepted, frameCount, err := s.recordings.frame(id, timestampMS, jpeg)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeRecordingJSON(w, http.StatusOK, map[string]any{"accepted": accepted, "frame_count": frameCount})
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
	logger.Infof("Web recording %s generated at %s (%d frames, %d ms)", result.ID, result.Path, result.FrameCount, result.DurationMS)
	if err = s.uploadRecording(result); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	result.Path = ""
	writeRecordingJSON(w, http.StatusOK, result)
}

// A revoked or abandoned proxy session cannot send a final authenticated request.
// Preserve and upload the frames already received when the shared session closes.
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
	size, err := replay.Upload(dir, func(path, _ string) error { return s.coreService.UploadReplay(result.SessionID, path, model.Version5) })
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
