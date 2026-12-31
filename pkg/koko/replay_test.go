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

	"github.com/jumpserver/koko/pkg/common"
	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/proxy/recorderstorage"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/replay"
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

func newReplayTestClient(t *testing.T, handle http.HandlerFunc) (*service.JMService, model.ReplaySigner) {
	t.Helper()
	key, err := common.GeneratePrivateKey(2048)
	if err != nil {
		t.Fatal(err)
	}
	cfg := model.TerminalConfig{HostKey: string(common.EncodePrivateKeyToPEM(key))}
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == service.TerminalConfigURL {
			_ = json.NewEncoder(w).Encode(cfg)
			return
		}
		handle(w, r)
	}))
	t.Cleanup(core.Close)
	client, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	return client, cfg.ReplaySigner()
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
	const part, signature, manifest = id + ".0.part.cast.gz", id + ".replay.sig", id + ".replay.json"
	var uploads []string
	var closed, confirmed bool
	storageDown, failManifest := true, true
	client, sign := newReplayTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			var update map[string]any
			if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
				t.Error(err)
			}
			if update["has_replay"] == true {
				confirmed = len(update) == 2 && update["replay_size"] != nil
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
	})
	// A missing signing key leaves a prepared, unsigned manifest on disk.
	recording := remainingRecording{dir: dir}
	uploadRemainingRecording(client, nil, recording, model.TerminalConfig{}.ReplaySigner())
	withChangedReplayPart(t, dir, part, func() {
		uploadRemainingRecording(client, nil, recording, sign)
	})
	if len(uploads) != 0 || confirmed {
		t.Fatal("published a changed recording on first signature")
	}
	checkLegacyCastRecovery(t, dir, client, sign)
	if len(uploads) != 0 || confirmed {
		t.Fatal("published a corrupt legacy recording")
	}
	uploadRemainReplay(client, time.Now().Add(time.Second), 0)
	if _, err := os.Stat(filepath.Join(dir, manifest)); err != nil || !closed {
		t.Fatal("failed upload must retain the replay and close the session", err)
	}
	if _, err := recoverReplayBundle(client, recorderstorage.NewNullStorage(), dir, sign); err == nil || len(uploads) != 4 {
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
	recordings := collectRemainingRecordings(client, filepath.Dir(filepath.Dir(dir)), time.Now().Add(time.Second))
	if len(recordings) != 1 {
		t.Fatal(recordings)
	}
	withChangedReplayPart(t, dir, part, func() {
		uploadRemainingRecording(client, backend, recordings[0], sign)
	})
	if len(backendFiles) != 0 || len(uploads) != 4 || confirmed {
		t.Fatal("published a changed recording")
	}
	checkChangingReplayUpload(t, dir, part, client, sign)
	if len(uploads) != 4 || confirmed {
		t.Fatal("sent a changed recording to Core or marked it complete")
	}
	uploadRemainingRecording(client, backend, recordings[0], sign)
	if !slices.Equal(backendFiles, []string{part, signature, manifest, manifest, manifest, manifest}) {
		t.Fatal(backendFiles)
	}
	if !slices.Equal(uploads, []string{part, part, part, part, part, signature, manifest, manifest}) {
		t.Fatal(uploads)
	}
	if !confirmed {
		t.Fatal("expected only replay availability and size in the completion request")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("acknowledged bundle was not cleaned up", err)
	}
}

func checkChangingReplayUpload(t *testing.T, dir, part string, client *service.JMService, sign model.ReplaySigner) {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	original, err := root.ReadFile(part)
	if err != nil {
		t.Fatal(err)
	}
	changed := slices.Clone(original)
	changed[4]++ // gzip timestamp, same length and decompressed stream
	for _, tc := range []struct {
		stage   string
		attempt int
	}{{"retry", 1}, {"last attempt", 4}, {"fallback", 4}, {"success", 1}} {
		attempt := 0
		backend := failingManifestStorage(func(file, _ string) error {
			if tc.stage == "fallback" && filepath.Base(file) == part {
				return nil // Change the first part when the signature upload fails.
			}
			attempt++
			if attempt == tc.attempt {
				return changeReplaySource(t, root, part, file, changed, original, tc.stage == "success")
			}
			return errors.New("object storage unavailable")
		})
		uploadRemainingRecording(client, backend, remainingRecording{dir: dir}, sign)
		if got, err := root.ReadFile(part); err != nil || !slices.Equal(got, changed) || attempt != tc.attempt {
			t.Fatal(tc.stage, "continued or discarded the changed recording", err)
		}
		if err := root.WriteFile(part, original, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func changeReplaySource(t *testing.T, root *os.Root, part, snapshot string, changed, original []byte, success bool) error {
	t.Helper()
	if err := root.WriteFile(part, changed, 0600); err != nil {
		t.Fatal(err)
	}
	if !success {
		return errors.New("object storage unavailable")
	}
	name, err := filepath.Rel(root.Name(), snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if sent, err := root.ReadFile(name); err != nil || !slices.Equal(sent, original) {
		t.Fatal("storage read mutable recording bytes", err)
	}
	return nil
}

func checkLegacyCastRecovery(t *testing.T, dir string, client *service.JMService, sign model.ReplaySigner) {
	t.Helper()
	m, err := replay.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	m.Files[0].SHA256 = ""
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, m.Filename()), raw, 0600); err != nil {
		t.Fatal(err)
	}
	withChangedReplayPart(t, dir, m.PartName(), func() {
		uploadRemainingRecording(client, nil, remainingRecording{dir: dir}, sign)
	})
	if _, err := os.Stat(filepath.Join(dir, m.ID+model.SuffixReplaySig)); !os.IsNotExist(err) {
		t.Fatal("signed a corrupt legacy recording", err)
	}
}

func withChangedReplayPart(t *testing.T, dir, part string, recoverUpload func()) {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	data, err := root.ReadFile(part)
	if err != nil {
		t.Fatal(err)
	}
	original := slices.Clone(data)
	data[len(data)-8]++ // gzip CRC, same stored size
	if err := root.WriteFile(part, data, 0600); err != nil {
		t.Fatal(err)
	}
	recoverUpload()
	if got, err := root.ReadFile(part); err != nil || !slices.Equal(got, data) {
		t.Fatal("recovery did not retain the changed recording", err)
	}
	if err := root.WriteFile(part, original, 0600); err != nil {
		t.Fatal(err)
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
	client, _ := newReplayTestClient(t, func(w http.ResponseWriter, r *http.Request) {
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
	})
	uploadRemainReplay(client, time.Now().Add(time.Second), 0)
	slices.Sort(uploads)
	want := []string{
		"2/" + id + ".replay.gz", "3/" + id + ".cast.gz", "3/" + legacy + ".cast.gz", "4/" + id + ".replay.mp4",
		"5/" + id + ".0.part.cast.gz", "5/" + id + ".replay.json", "5/" + id + ".replay.sig",
	}
	if !slices.Equal(uploads, want) {
		t.Fatalf("uploads %v, want %v", uploads, want)
	}
}
