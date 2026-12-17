package webproxy

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/jumpserver/koko/pkg/replay"
)

func TestVideoChunksAreOrderedAndIdempotent(t *testing.T) {
	r := &webRecording{dir: t.TempDir(), format: "mp4", startedAt: time.Now()}
	header := []byte{0, 0, 0, 12, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'}
	for _, sequence := range []int{0, 0} {
		if count, err := r.addVideoChunk(sequence, header, false); err != nil || count != 1 {
			t.Fatalf("chunk count=%d error=%v", count, err)
		}
	}
	if _, err := r.addVideoChunk(2, []byte("out of order"), false); err == nil {
		t.Fatal("accepted an out-of-order chunk")
	}
	if _, err := r.addVideoChunk(0, []byte("changed retry"), false); err == nil {
		t.Fatal("accepted a retry with changed data")
	}
	if _, err := r.addVideoChunk(1, []byte("payload"), true); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(r.dir, "video.mp4"))
	if err != nil || !bytes.Equal(data, append(header, []byte("payload")...)) || !r.resized {
		t.Fatalf("invalid video data or resize metadata: %v", err)
	}
}

func TestMovieDurationFromExtendedHeader(t *testing.T) {
	// A 64-bit moov with a version 1 mvhd. Size zero extends mvhd to its parent end.
	var data [56]byte
	binary.BigEndian.PutUint32(data[:4], 1)
	copy(data[4:8], "moov")
	binary.BigEndian.PutUint64(data[8:16], uint64(len(data)))
	copy(data[20:24], "mvhd")
	data[24] = 1
	binary.BigEndian.PutUint32(data[44:48], 1_000_000)
	binary.BigEndian.PutUint64(data[48:], 4_500_123_000)
	r := io.NewSectionReader(bytes.NewReader(data[:]), 0, int64(len(data)))
	if ms, err := movieDurationMS(r); err != nil || ms != 4_500_123 {
		t.Fatalf("movie duration = %d ms, error = %v", ms, err)
	}
	if _, err := movieDurationMS(io.NewSectionReader(r, 0, r.Size()-1)); err == nil {
		t.Fatal("accepted a truncated movie")
	}
}

func TestNativeVideoFinalization(t *testing.T) {
	input, ffmpeg := os.Getenv("KOKO_TEST_VIDEO"), os.Getenv("KOKO_TEST_FFMPEG")
	if input == "" || ffmpeg == "" {
		t.Skip("set KOKO_TEST_VIDEO and KOKO_TEST_FFMPEG for native video finalization")
	}
	data, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	for _, resized := range []bool{false, true} {
		root := filepath.Join(t.TempDir(), "session_recordings")
		m, err := newRecordingManager(root, ffmpeg)
		if err != nil {
			t.Fatal(err)
		}
		r, err := m.start("01234567-89ab-4cde-8fab-0123456789ab", "https://asset.test/", filepath.Ext(input)[1:], 640, 360)
		if err != nil {
			t.Fatal(err)
		}
		if r.dir != filepath.Join(root, ".tmp", "web", r.id, "source") {
			t.Fatal(r.dir)
		}
		r.startedAt = r.startedAt.Truncate(time.Second)
		if _, err := r.addVideoChunk(0, data, resized); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(root, r.startedAt.UTC().Format(time.DateOnly), r.sessionID)
		if resized {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := m.finish(ctx, r.id, 4000); err == nil {
				t.Fatal("interrupted encoder published a recording")
			}
			if err := os.WriteFile(filepath.Join(dir, "source", "recording.mp4"), []byte("partial"), 0600); err != nil {
				t.Fatal(err)
			}
			if found, err := RecoverVideoReplay(t.Context(), dir, ffmpeg); !found || err != nil {
				t.Fatal("recover interrupted encode", found, err)
			}
		} else {
			failRecordingMetadataWrite(t, m, r)
			result, err := m.finish(t.Context(), r.id, 4000)
			if err != nil || filepath.Dir(result.Path) != dir || result.ChunkCount != 1 {
				t.Fatal(result, err)
			}
		}
		if err := os.Remove(filepath.Join(dir, r.sessionID+".replay.json")); err != nil {
			t.Fatal(err)
		}
		if found, err := RecoverVideoReplay(t.Context(), dir, ffmpeg); !found || err != nil {
			t.Fatal("recover completed MP4", found, err)
		}
		manifest, err := replay.Load(dir)
		if err != nil || !manifest.DateStart.Equal(r.startedAt) || manifest.Type != "mp4" || len(manifest.Files) != 1 {
			t.Fatalf("manifest %+v: %v", manifest, err)
		}
		part := manifest.Files[0]
		if part.Duration <= 0 || part.Size <= 0 {
			t.Fatal(part)
		}
		cmd := exec.CommandContext(t.Context(), ffmpeg, "-loglevel", "error", "-xerror", "-threads", "1", "-i", filepath.Join(dir, part.Name), "-frames:v", "1", "-c:v", "libx264", "-threads", "1", "-y", filepath.Join(t.TempDir(), "decoded.mp4"))
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("decode complete video: %v: %s", err, output)
		}
	}
}
