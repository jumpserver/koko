package storage

import (
	"encoding/base64"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/replay"
)

type replayFallbackCore struct {
	offline bool
	files   []string
}

func (c *replayFallbackCore) UploadReplay(_, path string, _ model.ReplayVersion) error {
	if c.offline {
		return errors.New("Core unavailable")
	}
	c.files = append(c.files, filepath.Base(path))
	return nil
}

func TestAzureReplayInvalidEndpointFallback(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "2026-12-31", "sid")
	if err := replay.SaveSessionLabels(dir, &model.Session{ID: "sid"}); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "sid.cast")
	if err := os.WriteFile(src, []byte("{\"version\":2,\"timestamp\":123}\n[1,\"o\",\"ready\"]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	azure := AzureReplayStorage{AccountName: "test", AccountKey: base64.StdEncoding.EncodeToString([]byte("test")),
		ContainerName: "replay", EndpointSuffix: "core.windows.net "}
	var parseErr *url.Error
	if err := azure.Upload(src, "sid.cast"); !errors.As(err, &parseErr) {
		t.Fatal("expected endpoint parse error", err)
	}
	if err := replay.PrepareCastReplay(dir); err != nil {
		t.Fatal(err)
	}
	core := &replayFallbackCore{offline: true}
	u := replay.Uploader{Storage: azure, Core: core, Sign: func(string, []byte, []byte) ([]byte, error) {
		return []byte("signature"), nil
	}}
	if _, err := u.Upload(dir); err == nil {
		t.Fatal("both destinations unavailable")
	}
	core.offline = false
	if _, err := u.Upload(dir); err != nil || !slices.Equal(core.files, []string{"sid.0.part.cast.gz", "sid.replay.sig", "sid.replay.json"}) {
		t.Fatal("expected the retained recording to fall back to Core", core.files, err)
	}
}
