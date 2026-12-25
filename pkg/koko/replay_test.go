package koko

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/proxy/recorderstorage"
	"github.com/jumpserver/koko/pkg/session"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

func replayTestRoot(t *testing.T) string {
	t.Helper()
	cfg := config.GetConf()
	cfg.DataFolderPath = t.TempDir()
	cfg.ReplayFolderPath = filepath.Join(cfg.DataFolderPath, "replays")
	previous := config.GlobalConfig
	config.GlobalConfig = &cfg
	t.Cleanup(func() { config.GlobalConfig = previous })
	return cfg.DataFolderPath
}

type failingManifestStorage func(string, string) error

func (s failingManifestStorage) TypeName() string                 { return "s3" }
func (s failingManifestStorage) Upload(path, target string) error { return s(path, target) }

func TestRecoverCastUploadRetriesBundleAsV5(t *testing.T) {
	const id = "01234567-89ab-4cde-8fab-0123456789ab"
	dir := filepath.Join(replayTestRoot(t), "session_recordings", "1970-01-01", id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".cast"), []byte("{\"version\":2,\"timestamp\":123}\n[1,\"o\",\"ready\"]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const part, manifest = id + ".0.part.cast.gz", id + ".replay.json"
	var uploads []string
	var closed bool
	storageDown, failManifest := true, true
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPatch {
			var update map[string]any
			if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
				t.Error(err)
			}
			if update["is_finished"] == true {
				if r.URL.Query().Get("is_finished") != "false" {
					t.Error("recovery could overwrite an already finished session")
				}
				if closed {
					w.WriteHeader(http.StatusNotFound)
				}
				closed = true
			}
		}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
			file, header, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				return
			}
			file.Close()
			if !closed || r.FormValue("version") != "5" {
				t.Error("expected session close before V5 upload")
			}
			uploads = append(uploads, header.Filename)
			if storageDown || (header.Filename == manifest && failManifest) {
				if header.Filename == manifest {
					failManifest = false
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		}
		fmt.Fprint(w, "{}")
	}))
	defer core.Close()
	client, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	uploadRemainReplay(client, time.Now().Add(time.Second), 0)
	if _, err := os.Stat(filepath.Join(dir, manifest)); err != nil || !closed {
		t.Fatal("failed upload must retain the replay and close the session", err)
	}
	if _, err := recoverReplayBundle(client, recorderstorage.NewNullStorage(), dir); err == nil || len(uploads) != 4 {
		t.Fatal("disabled storage uploaded the recording", uploads, err)
	}
	storageDown = false
	var backendFiles []string
	backend := failingManifestStorage(func(path, _ string) error {
		name := filepath.Base(path)
		backendFiles = append(backendFiles, name)
		if name == manifest {
			return errors.New("object storage unavailable")
		}
		return nil
	})
	recordings := collectRemainingRecordings(client, filepath.Dir(filepath.Dir(dir)), time.Now().Add(time.Second), "")
	if len(recordings) != 1 {
		t.Fatal(recordings)
	}
	uploadRemainingRecording(client, backend, recordings[0])
	if !slices.Equal(backendFiles, []string{part, manifest, manifest, manifest, manifest}) {
		t.Fatal(backendFiles)
	}
	if !slices.Equal(uploads, []string{part, part, part, part, part, manifest, manifest}) {
		t.Fatal(uploads)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("acknowledged bundle was not cleaned up", err)
	}
}

func TestRemainingReplayFormats(t *testing.T) {
	root := replayTestRoot(t)
	const id = "01234567-89ab-4cde-8fab-0123456789ab"
	const nested = "01234567-89ab-4cde-8fab-0123456789ad"
	const legacy = "01234567-89ab-4cde-8fab-0123456789ae"
	const empty = "01234567-89ab-4cde-8fab-0123456789ac"
	const cast = "{\"version\":2,\"timestamp\":123}\n[1,\"o\",\"recorded\"]\n"
	for path, data := range map[string]string{
		"replays/1970-01-01/" + id:                                       "{}",
		"replays/1970-01-01/" + id + ".cast":                             cast,
		"replays/1970-01-01/" + id + ".replay.mp4":                       "video",
		"replays/archive/1970-01-01/" + legacy + ".cast":                 cast,
		"replays/v5/1970-01-01/" + nested + "/" + nested + ".cast":       cast,
		"session_recordings/1970-01-01/" + id + "/" + id + ".cast":       cast,
		"session_recordings/1970-01-01/" + empty + "/" + empty + ".cast": "",
		"session_recordings/.tmp/web/" + id + "/" + id + ".cast":         cast,
	} {
		file := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var uploads []string
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPatch {
			var update map[string]any
			if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
				t.Error(err)
			}
			if update["is_finished"] == true {
				if r.URL.Query().Get("is_finished") != "false" {
					t.Error("unconditional close during recovery", r.URL)
				}
				w.WriteHeader(http.StatusNotFound) // Already closed; still upload.
			}
		}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
			f, h, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
			} else {
				f.Close()
				uploads = append(uploads, r.FormValue("version")+"/"+h.Filename)
			}
		}
		fmt.Fprint(w, "{}")
	}))
	defer core.Close()
	client, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	uploadRemainReplay(client, time.Now().Add(time.Second), 0)
	slices.Sort(uploads)
	want := []string{"2/" + id + ".replay.gz", "3/" + id + ".cast.gz", "3/" + legacy + ".cast.gz", "4/" + id + ".replay.mp4", "5/" + id + ".0.part.cast.gz", "5/" + id + ".replay.json"}
	if !slices.Equal(uploads, want) {
		t.Fatalf("uploads %v, want %v", uploads, want)
	}
}

func TestReplayRecoverySkipsOtherTerminalAndLocalActive(t *testing.T) {
	root := replayTestRoot(t)
	cfg := config.GetConf()
	cfg.Name = "[KoKo]-random-restart-name"
	config.GlobalConfig = &cfg

	const otherID = "11111111-1111-4111-8111-111111111111"
	const mineID = "22222222-2222-4222-8222-222222222222"
	const localID = "33333333-3333-4333-8333-333333333333"
	for _, id := range []string{otherID, mineID, localID} {
		file := filepath.Join(root, "replays", "1970-01-01", id+".cast")
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("{\"version\":2,\"timestamp\":1}\n[1,\"o\",\"x\"]\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	active := session.NewSession(&model.Session{ID: localID}, nil)
	session.AddSession(active)
	t.Cleanup(func() { session.RemoveSession(active) })

	var patched []string
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == service.UserProfileURL {
			fmt.Fprint(w, `{"name":"[KoKo]-pod-1"}`)
			return
		}
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, otherID) {
			fmt.Fprintf(w, `{"id":"%s","is_finished":false,"terminal":{"id":"t0","name":"[KoKo]-pod-0"}}`, otherID)
			return
		}
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, mineID) {
			fmt.Fprintf(w, `{"id":"%s","is_finished":false,"terminal":{"id":"t1","name":"[KoKo]-pod-1"}}`, mineID)
			return
		}
		if r.Method == http.MethodPatch {
			patched = append(patched, r.URL.Path)
		}
		fmt.Fprint(w, "{}")
	}))
	defer core.Close()
	client, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	ownName := resolveOwnTerminalName(client)
	if ownName != "[KoKo]-pod-1" {
		t.Fatalf("resolveOwnTerminalName() = %q, want [KoKo]-pod-1", ownName)
	}
	files := collectLegacyReplayFiles(client, filepath.Join(root, "replays"), filepath.Join(root, "session_recordings"), time.Now().Add(time.Second), ownName)
	if len(files) != 1 || len(patched) != 1 || !strings.Contains(patched[0], mineID) {
		t.Fatalf("files=%v patched=%v; expected only %s recovered", files, patched, mineID)
	}
}
