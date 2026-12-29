package replay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/model"
)

type testStorage func(path, target string) error

func (s testStorage) TypeName() string                 { return "test" }
func (s testStorage) Upload(path, target string) error { return s(path, target) }

func TestUploadCastFile(t *testing.T) {
	session := model.Session{ID: "sid", User: "alice", DateStart: common.ParseUnixTime(86399)}
	path := filepath.Join(t.TempDir(), "sid.cast")
	if err := os.WriteFile(path, []byte("{\"version\":2,\"timestamp\":86400}\n[1,\"o\",\"ok\"]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := common.CompressToGzipFile(path, path+".gz"); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{path, path + ".gz"} {
		var targets []string
		var signed, manifest []byte
		var total int64
		uploader := Uploader{
			Sign: func(_ string, raw, _ []byte) ([]byte, error) {
				signed = raw
				return []byte("signature"), nil
			},
			Storage: testStorage(func(file, target string) error {
				data, err := os.ReadFile(file)
				total += int64(len(data))
				targets = append(targets, target)
				manifest = data
				return err
			}),
		}
		size, err := uploader.UploadCastFile(source, session)
		const base = "1970-01-01/sid/sid"
		if err != nil || size != total || !slices.Equal(targets, []string{base + ".0.part.cast.gz", base + ".replay.sig", base + ".replay.json"}) {
			t.Fatalf("%s: sent %v, size %d/%d: %v", source, targets, size, total, err)
		}
		var m Manifest
		if !bytes.Equal(signed, manifest) || json.Unmarshal(manifest, &m) != nil ||
			m.User != session.User || !m.SessionStart.Equal(session.DateStart.Time) || m.DateStart.Unix() != 86400 ||
			m.SignatureVersion != 1 || len(m.Files) != 1 || m.Files[0].SHA256 == "" {
			t.Fatalf("invalid signed manifest %s", manifest)
		}
		if _, err := os.Stat(source); err != nil {
			t.Fatal(err)
		}
	}
}

func prepareWorkerReplay(t *testing.T) (GuacamoleManifest, *os.Root) {
	t.Helper()
	source, dir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "sid.0.part"), []byte("4.sync,1.1;"), 0600); err != nil {
		t.Fatal(err)
	}
	m := GuacamoleManifest{
		Session:   model.Session{ID: "sid", DateStart: common.ParseUnixTime(1)},
		PartMetas: []GuacamolePart{{Name: "sid.0.part.gz"}},
	}
	if err := m.Prepare(source, dir); err != nil {
		t.Fatal(err)
	}
	if err := m.PublishForWorker(dir); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return m, root
}

func TestGuacamoleWorkerFallback(t *testing.T) {
	m, root := prepareWorkerReplay(t)
	dir := root.Name()
	const manifestName = "sid.replay.json"
	var worker GuacamoleManifest
	if raw, err := root.ReadFile(manifestName); err != nil || json.Unmarshal(raw, &worker) != nil ||
		worker.SignatureVersion != 0 || worker.SizeBasis != "" || len(worker.PartMetas) != 1 || worker.PartMetas[0].Size != 11 {
		t.Fatalf("unexpected worker manifest %s: %v", raw, err)
	}

	var signed []byte
	uploader := Uploader{
		Sign: func(_ string, raw, _ []byte) ([]byte, error) {
			signed = raw
			return []byte("signature"), nil
		},
		Storage: testStorage(func(_, _ string) error { return nil }),
	}
	checkWorkerInputChange(t, root, m, uploader)
	if _, err := uploader.UploadGuacamole(dir, m); err != nil {
		t.Fatal(err)
	}
	raw, err := root.ReadFile(manifestName)
	var final GuacamoleManifest
	if err != nil || !bytes.Equal(signed, raw) || json.Unmarshal(raw, &final) != nil ||
		final.SignatureVersion != 1 || final.ReplayType != "guacamole" || final.SizeBasis != "stored" || len(final.PartMetas) != 1 {
		t.Fatalf("invalid final recording %s: %v", raw, err)
	}
	part, err := root.Stat("sid.0.part.gz")
	if err != nil || final.PartMetas[0].Size != part.Size() || m.PartMetas[0].Size != 11 {
		t.Fatalf("storage and worker sizes mixed: %s, %v", raw, err)
	}
	checkWorkerInputChange(t, root, m, uploader)
}

func checkWorkerInputChange(t *testing.T, root *os.Root, m GuacamoleManifest, uploader Uploader) {
	t.Helper()
	name := m.PartMetas[0].Name
	partData, err := root.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	partData[4]++
	if err := root.WriteFile(name, partData, replayFileMode); err != nil {
		t.Fatal(err)
	}
	uploader.Storage = testStorage(func(_, _ string) error {
		t.Fatal("sent a changed worker input")
		return nil
	})
	if _, err := uploader.UploadGuacamole(root.Name(), m); err == nil {
		t.Fatal("published a changed worker input")
	}
	partData[4]--
	if err := root.WriteFile(name, partData, replayFileMode); err != nil {
		t.Fatal(err)
	}
}

func TestResumeGuacamoleAfterManifestRenameFailure(t *testing.T) {
	m, root := prepareWorkerReplay(t)
	dir := root.Name()
	const name = "sid.replay.json"
	if err := root.Rename(name, "worker.json"); err != nil {
		t.Fatal(err)
	}
	// A directory at the final name makes the signature rename succeed but the manifest rename fail.
	if err := root.Mkdir(name, replayDirMode); err != nil {
		t.Fatal(err)
	}
	var signed []byte
	sent := 0
	u := Uploader{
		Sign: func(_ string, raw, previous []byte) ([]byte, error) {
			if previous != nil && !bytes.Equal(raw, signed) {
				t.Fatal("retry changed the signed bytes")
			}
			signed = raw
			return []byte("signature"), nil
		},
		Storage: testStorage(func(_, _ string) error { sent++; return nil }),
	}
	if _, err := u.UploadGuacamole(dir, m); err == nil || sent != 0 {
		t.Fatal("published an incomplete bundle")
	}
	if err := root.Remove(name); err != nil {
		t.Fatal(err)
	}
	checkWorkerInputChange(t, root, m, u)
	resumed, err := LoadGuacamole(dir, m.ID)
	if err != nil || resumed.SignatureVersion != 1 {
		t.Fatal("lost the signed manifest", err)
	}
	// A failed Worker handoff can leave its old unsigned input at the final name.
	if err := root.Rename("worker.json", name); err != nil {
		t.Fatal(err)
	}
	if _, err := u.UploadGuacamole(dir, m); err != nil || sent != 3 {
		t.Fatal("complete bundle did not recover", err)
	}
	if got, err := root.ReadFile(name); err != nil || !bytes.Equal(got, signed) {
		t.Fatal("did not recover the original manifest", err)
	}
}

func TestGuacamolePartOrder(t *testing.T) {
	dir := t.TempDir()
	_, fixture := prepareWorkerReplay(t)
	data, err := fixture.ReadFile("sid.0.part.gz")
	if err != nil {
		t.Fatal(err)
	}
	m := GuacamoleManifest{Session: model.Session{ID: "sid", DateStart: common.ParseUnixTime(1)}}
	for _, i := range []int{0, 1, 10, 2, 3, 4, 5, 6, 7, 8, 9} {
		name := fmt.Sprintf("sid.%d.part.gz", i)
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
		m.PartMetas = append(m.PartMetas, GuacamolePart{Name: name, PartMeta: PartMeta{StartTime: int64(i)}})
	}
	var signed []byte
	var sent []string
	u := Uploader{
		Sign: func(_ string, raw, _ []byte) ([]byte, error) {
			signed = raw
			return []byte("signature"), nil
		},
		Storage: testStorage(func(_, target string) error {
			sent = append(sent, filepath.Base(target))
			return nil
		}),
	}
	if _, err := u.UploadGuacamole(dir, m); err != nil {
		t.Fatal(err)
	}
	var final GuacamoleManifest
	if json.Unmarshal(signed, &final) != nil || len(final.PartMetas) != 11 || len(sent) != 13 {
		t.Fatalf("unexpected signed metadata %s, uploads %v", signed, sent)
	}
	for i, part := range final.PartMetas {
		if part.Name != fmt.Sprintf("sid.%d.part.gz", i) || part.StartTime != int64(i) || part.Name != sent[i] || part.Size != int64(len(data)) {
			t.Fatalf("part %d: %+v, uploaded %s", i, part, sent[i])
		}
	}
}

func TestGuacamoleRejectsInvalidParts(t *testing.T) {
	m := GuacamoleManifest{Session: model.Session{ID: "sid", DateStart: common.ParseUnixTime(1)}}
	for _, name := range []string{"sid.0.part.gz", "sid.2.part.gz", "sid.01.part.gz", "other.1.part.gz"} {
		m.PartMetas = []GuacamolePart{{Name: "sid.0.part.gz"}, {Name: name}}
		if err := m.sortAndValidate(); err == nil {
			t.Fatalf("accepted invalid second part %q", name)
		}
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sid.0.part.gz"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	m.PartMetas = []GuacamolePart{{Name: "sid.0.part.gz"}}
	if err := m.Publish(dir, nil); err == nil {
		t.Fatal("published an empty recording part")
	}
}
