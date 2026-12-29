package webproxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/jumpserver/koko/sdk-go/replay"
)

// RecoverVideoReplay recognizes both a published MP4 and closed inputs that
// were handed off before FFmpeg finished. An encoder's output stays in source/
// until the process exits successfully.
func RecoverVideoReplay(ctx context.Context, dir, ffmpegPath string) (bool, error) {
	part := filepath.Join(dir, filepath.Base(dir)+".0.part.mp4")
	if _, err := os.Stat(part); err == nil {
		return true, PrepareVideoReplay(dir)
	} else if !errors.Is(err, os.ErrNotExist) {
		return true, err
	}
	f, err := os.Open(filepath.Join(dir, "source", "recording.json"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	var metadata recordingMetadata
	err = json.NewDecoder(io.LimitReader(f, 4096)).Decode(&metadata)
	if err := errors.Join(err, f.Close()); err != nil {
		return true, err
	}
	if metadata.StartedAt.IsZero() {
		return true, errors.New("invalid Web recording metadata")
	}
	if err := validateVideoFormat(metadata.Format, metadata.Width, metadata.Height); err != nil {
		return true, err
	}
	return true, metadata.finalize(ctx, dir, ffmpegPath)
}

func (m recordingMetadata) finalize(ctx context.Context, dir, ffmpegPath string) error {
	source := filepath.Join(dir, "source")
	if err := m.encodeMP4(ctx, source, ffmpegPath); err != nil {
		return err
	}
	mp4 := filepath.Join(source, "recording.mp4")
	if err := os.Chtimes(mp4, m.StartedAt, m.StartedAt); err != nil {
		return err
	}
	if err := os.Rename(mp4, filepath.Join(dir, filepath.Base(dir)+".0.part.mp4")); err != nil {
		return err
	}
	return PrepareVideoReplay(dir)
}

// PrepareVideoReplay removes the original Web inputs after publishing the MP4.
func PrepareVideoReplay(dir string) error {
	if err := replay.PrepareVideoReplay(dir); err != nil {
		return err
	}
	_ = os.RemoveAll(filepath.Join(dir, "source"))
	return nil
}
