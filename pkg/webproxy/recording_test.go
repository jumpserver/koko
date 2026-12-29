package webproxy

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jumpserver/koko/sdk-go/model"
)

type licensedRecordingService struct{ webProxyService }

func (licensedRecordingService) GetPublicSetting() (model.PublicSetting, error) {
	return model.PublicSetting{ValidLicense: true}, nil
}

type recordingConfigCore struct {
	targetTestCore
	requests int
}

func (c *recordingConfigCore) GetTerminalConfig() (model.TerminalConfig, error) {
	c.requests++
	return model.TerminalConfig{}, os.ErrPermission
}

func TestRecordingUploadRetriesTerminalConfig(t *testing.T) {
	core := &recordingConfigCore{}
	s := Server{coreService: core}
	result := recordingResult{SessionID: "sid", Path: filepath.Join(t.TempDir(), "sid.0.part.mp4")}
	if err := os.WriteFile(result.Path, []byte("media"), 0600); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		if err := s.uploadRecording(result); !errors.Is(err, os.ErrPermission) || core.requests != attempt {
			t.Fatalf("terminal config requests %d on attempt %d: %v", core.requests, attempt, err)
		}
	}
	if _, err := os.Stat(result.Path); err != nil {
		t.Fatal(err)
	}
}

func TestProxySessionOwnsOneRecording(t *testing.T) {
	const sessionID = "01234567-89ab-4cde-8fab-0123456789ab"
	root := t.TempDir()
	manager, err := newRecordingManager(root, filepath.Join(root, "missing-ffmpeg"))
	if err != nil {
		t.Fatal(err)
	}
	owner := &proxySession{id: sessionID}
	s := Server{recordings: manager, coreService: licensedRecordingService{}, auth: proxyAuth{sessions: map[string]*proxySession{sessionID: owner}}}
	start := func(format string) int {
		req := httptest.NewRequest(http.MethodPost, recordingPathPrefix, strings.NewReader(`{"session_id":"`+sessionID+`","width":10,"height":10,"format":"`+format+`"}`))
		w := httptest.NewRecorder()
		s.startRecording(w, req, sessionID)
		return w.Code
	}
	if code := start(""); code != http.StatusBadRequest {
		t.Fatalf("start without a video format returned %d", code)
	}
	results := make(chan int, 2)
	for range 2 {
		go func() { results <- start("mp4") }()
	}
	first, second := <-results, <-results
	if min(first, second) != http.StatusCreated || max(first, second) != http.StatusConflict {
		t.Fatalf("concurrent starts returned %d and %d", first, second)
	}
	s.cancelRecording(httptest.NewRecorder(), owner.recordingID)
	if code := start("mp4"); code != http.StatusCreated {
		t.Fatalf("start after cancellation returned %d", code)
	}
	current := manager.sessions[owner.recordingID]
	if _, err := current.addVideoChunk(0, []byte("....ftyp...."), false); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.finish(t.Context(), current.id, 1000); err == nil {
		t.Fatal("expected encoder failure")
	}
	if code := start("mp4"); code != http.StatusConflict {
		t.Fatalf("start while recovery is pending returned %d", code)
	}
	if _, err := os.Stat(filepath.Join(root, current.startedAt.Format("2006-01-02"), sessionID, "source", "video.mp4")); err != nil {
		t.Fatal("recoverable inputs were lost", err)
	}
}

func TestFinishRetriesAfterMetadataWriteFailure(t *testing.T) {
	root := t.TempDir()
	manager, err := newRecordingManager(root, filepath.Join(root, "missing-ffmpeg"))
	if err != nil {
		t.Fatal(err)
	}
	recording, err := manager.start("01234567-89ab-4cde-8fab-0123456789ab", "", "mp4", 10, 10)
	if err != nil {
		t.Fatal(err)
	}
	const chunk = "....ftyp...."
	if _, err := recording.addVideoChunk(0, []byte(chunk), false); err != nil {
		t.Fatal(err)
	}
	failRecordingMetadataWrite(t, manager, recording)
	// The retry must hand the original video to recovery before attempting FFmpeg.
	_, err = manager.finish(t.Context(), recording.id, 1000)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retry should reach the missing encoder, got %v", err)
	}
	video := filepath.Join(root, recording.startedAt.Format(time.DateOnly), recording.sessionID, "source", "video.mp4")
	if data, err := os.ReadFile(video); err != nil || string(data) != chunk {
		t.Fatalf("published video = %q, err = %v", data, err)
	}
}

func failRecordingMetadataWrite(t *testing.T, manager *recordingManager, recording *webRecording) {
	t.Helper()
	metadata := filepath.Join(recording.dir, "recording.json")
	if err := os.Mkdir(metadata, 0700); err != nil {
		t.Fatal(err)
	}
	_, err := manager.finish(t.Context(), recording.id, 1000)
	var writeErr *os.PathError
	if !errors.As(err, &writeErr) || writeErr.Path != metadata {
		t.Fatalf("expected metadata write failure, got %v", err)
	}
	if manager.sessionID(recording.id) != recording.sessionID {
		t.Fatal("finish retry lost its proxy session")
	}
	if err := os.Remove(metadata); err != nil {
		t.Fatal(err)
	}
}
