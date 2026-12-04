package webproxy

import (
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jumpserver-dev/sdk-go/model"
)

func TestRecordingWithSlimFFmpeg(t *testing.T) {
	ffmpeg := os.Getenv("KOKO_TEST_FFMPEG")
	if ffmpeg == "" {
		t.Skip("set KOKO_TEST_FFMPEG to the built slim FFmpeg executable")
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "frames"), 0700); err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"00000001.jpg", "00000002.jpg"} {
		frame := image.NewRGBA(image.Rect(0, 0, 65, 49))
		for y := 0; y < 49; y++ {
			for x := 0; x < 65; x++ {
				frame.Set(x, y, color.RGBA{R: uint8(x*3 + i*20), G: uint8(y * 5), B: 100, A: 255})
			}
		}
		f, err := os.Create(filepath.Join(dir, "frames", name))
		if err != nil {
			t.Fatal(err)
		}
		err = jpeg.Encode(f, frame, nil)
		_ = f.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := writeFrameTimeline(dir, []recordedFrame{{Name: "00000001.jpg", TimestampMS: 0}, {Name: "00000002.jpg", TimestampMS: 400}}, 1000); err != nil {
		t.Fatal(err)
	}
	if err := (recordingMetadata{}).encodeMP4(context.Background(), dir, ffmpeg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "recording.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	moov, mdat := -1, -1
	for offset := 0; offset+8 <= len(data); {
		size := int(binary.BigEndian.Uint32(data[offset : offset+4]))
		kind := string(data[offset+4 : offset+8])
		if size < 8 || size > len(data)-offset {
			t.Fatal("invalid MP4 box")
		}
		if kind == "moov" {
			moov = offset
		}
		if kind == "mdat" {
			mdat = offset
		}
		offset += size
	}
	if moov < 0 || mdat < 0 || moov > mdat {
		t.Fatal("recording is missing MP4 faststart metadata or video data")
	}
}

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
	start := func() int {
		req := httptest.NewRequest(http.MethodPost, recordingPathPrefix, strings.NewReader(`{"session_id":"`+sessionID+`","width":10,"height":10,"format":"mp4"}`))
		w := httptest.NewRecorder()
		s.startRecording(w, req, sessionID)
		return w.Code
	}
	results := make(chan int, 2)
	for range 2 {
		go func() { results <- start() }()
	}
	first, second := <-results, <-results
	if min(first, second) != http.StatusCreated || max(first, second) != http.StatusConflict {
		t.Fatalf("concurrent starts returned %d and %d", first, second)
	}
	s.cancelRecording(httptest.NewRecorder(), owner.recordingID)
	if code := start(); code != http.StatusCreated {
		t.Fatalf("start after cancellation returned %d", code)
	}
	current := manager.sessions[owner.recordingID]
	if _, err := current.addVideoChunk(0, []byte("....ftyp...."), false); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.finish(t.Context(), current.id, 1000); err == nil {
		t.Fatal("expected encoder failure")
	}
	if code := start(); code != http.StatusConflict {
		t.Fatalf("start while recovery is pending returned %d", code)
	}
	if _, err := os.Stat(filepath.Join(root, current.startedAt.Format("2006-01-02"), sessionID, "source", "video.mp4")); err != nil {
		t.Fatal("recoverable inputs were lost", err)
	}
}
