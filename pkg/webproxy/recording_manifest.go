package webproxy

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/jumpserver/koko/pkg/replay"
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
	if metadata.Format != "" && (metadata.Format != "mp4" && metadata.Format != "webm" ||
		metadata.Width < 1 || metadata.Width > 1920 || metadata.Height < 1 || metadata.Height > 1080) {
		return true, errors.New("invalid Web video format or dimensions")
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

// PrepareVideoReplay indexes one complete fast-start MP4 regardless of its size.
// Its modification time preserves the capture start across upload retries.
func PrepareVideoReplay(dir string) error {
	m := replay.Manifest{ID: filepath.Base(dir), Type: "mp4"}
	f, err := os.Open(filepath.Join(dir, m.PartName(0)))
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	// A forced close may have no client duration. Read the finished movie header.
	duration, err := movieDurationMS(io.NewSectionReader(f, 0, info.Size()))
	if err != nil {
		return err
	}
	m.DateStart = info.ModTime().UTC()
	if err := m.Add(dir, 0, duration); err != nil {
		return err
	}
	if err := m.Commit(dir); err != nil {
		return err
	}
	_ = os.RemoveAll(filepath.Join(dir, "source"))
	return nil
}

func movieDurationMS(file *io.SectionReader) (int64, error) {
	movie, err := findMP4Box(file, "moov")
	if err != nil {
		return 0, err
	}
	header, err := findMP4Box(movie, "mvhd")
	if err != nil {
		return 0, err
	}
	// Version 1 uses 64-bit creation, modification and duration fields.
	var data [32]byte
	if _, err := io.ReadFull(header, data[:20]); err != nil {
		return 0, err
	}
	var scale, ticks uint64
	switch data[0] {
	case 0:
		scale = uint64(binary.BigEndian.Uint32(data[12:16]))
		ticks = uint64(binary.BigEndian.Uint32(data[16:20]))
	case 1:
		if _, err := io.ReadFull(header, data[20:]); err != nil {
			return 0, err
		}
		scale = uint64(binary.BigEndian.Uint32(data[20:24]))
		ticks = binary.BigEndian.Uint64(data[24:32])
	default:
		return 0, fmt.Errorf("unsupported MP4 movie header version %d", data[0])
	}
	if scale == 0 || ticks/scale > math.MaxInt64/uint64(time.Second) {
		return 0, errors.New("invalid MP4 movie duration")
	}
	ms := ticks/scale*1000 + ticks%scale*1000/scale
	if ms > math.MaxInt64/uint64(time.Millisecond) {
		return 0, errors.New("MP4 movie duration exceeds time.Duration")
	}
	return int64(ms), nil
}

// findMP4Box skips sibling boxes, including video data, without reading their bodies.
func findMP4Box(parent *io.SectionReader, name string) (*io.SectionReader, error) {
	var buf [8]byte
	for pos := int64(0); pos < parent.Size(); {
		if _, err := parent.ReadAt(buf[:], pos); err != nil {
			return nil, err
		}
		size := uint64(binary.BigEndian.Uint32(buf[:4]))
		match := string(buf[4:]) == name
		header := int64(8)
		left := parent.Size() - pos
		switch size {
		case 0:
			size = uint64(left)
		case 1:
			if _, err := parent.ReadAt(buf[:], pos+header); err != nil {
				return nil, err
			}
			size = binary.BigEndian.Uint64(buf[:])
			header += 8
		}
		if size < uint64(header) || size > uint64(left) {
			return nil, io.ErrUnexpectedEOF
		}
		if match {
			return io.NewSectionReader(parent, pos+header, int64(size)-header), nil
		}
		pos += int64(size)
	}
	return nil, fmt.Errorf("missing MP4 %s box", name)
}
