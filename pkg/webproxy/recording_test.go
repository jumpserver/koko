package webproxy

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jumpserver-dev/sdk-go/model"
)

type licensedRecordingService struct{ webProxyService }

func (licensedRecordingService) GetPublicSetting() (model.PublicSetting, error) {
	return model.PublicSetting{ValidLicense: true}, nil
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
