package replay

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"time"
)

var ErrEmptyReplay = fmt.Errorf("no recorded session output: %w", os.ErrNotExist)

// PrepareVideoReplay indexes a standalone MP4. A graphical SSH command can
// produce an empty cast, in which case its X11 capture becomes part zero.
func PrepareVideoReplay(dir string) error {
	// A retry must preserve the committed bytes and the signing policy.
	if _, err := Load(dir); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	m := Manifest{ID: filepath.Base(dir), Type: "mp4"}
	name := m.PartName()
	part, start, err := videoPart(dir, name)
	if errors.Is(err, os.ErrNotExist) {
		part, start, err = x11Part(dir)
		if errors.Is(err, os.ErrNotExist) {
			return ErrEmptyReplay
		}
		if err == nil {
			err = os.Rename(filepath.Join(dir, part.Name), filepath.Join(dir, name))
			part.Name = name
		}
	}
	if err != nil {
		return err
	}
	// The empty cast distinguishes a promoted X11 capture from a Web MP4
	// even if recovery resumes after the rename.
	if cast, err := os.Stat(filepath.Join(dir, m.ID+".cast")); err == nil && cast.Size() == 0 {
		part.Track = "x11"
	}
	part.End = part.Duration
	m.DateStart, m.Files = start, []Part{part}
	return m.publish(dir, nil)
}

func x11Part(dir string) (Part, time.Time, error) {
	name := filepath.Base(dir) + ".1.part.mp4"
	part, start, err := videoPart(dir, name)
	if !errors.Is(err, os.ErrNotExist) {
		return part, start, err
	}
	// FFmpeg may have closed a complete movie before KoKo could rename it.
	// Until finalization its mtime is the last write, not the capture start.
	part, end, err := videoPart(dir, name+".tmp.mp4")
	if err != nil {
		return Part{}, time.Time{}, err
	}
	start = end.Add(-time.Duration(part.Duration) * time.Millisecond)
	part.Name = name
	return part, start, FinalizeX11Video(filepath.Join(dir, name), start, end)
}

// FinalizeX11Video publishes the completed MP4 with its capture start as mtime.
// A failed rename must leave the temporary file dated at the end for recovery.
func FinalizeX11Video(path string, start, end time.Time) error {
	tmp := path + ".tmp.mp4"
	if err := os.Chmod(tmp, replayFileMode); err != nil {
		return err
	}
	if err := os.Chtimes(tmp, start, start); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return errors.Join(err, os.Chtimes(tmp, end, end))
	}
	return nil
}

// Transient filesystem errors must not downgrade a valid recording to cast only.
func videoIOError(err error) bool {
	var pathErr *os.PathError
	var linkErr *os.LinkError
	return errors.As(err, &pathErr) || errors.As(err, &linkErr)
}

func videoPart(dir, name string) (Part, time.Time, error) {
	f, err := os.OpenInRoot(dir, name)
	if err != nil {
		return Part{}, time.Time{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Part{}, time.Time{}, err
	}
	file := io.NewSectionReader(f, 0, info.Size())
	duration, err := movieDurationMS(file)
	if err != nil {
		return Part{}, time.Time{}, err
	}
	// A faststart movie can have an intact header but truncated media.
	media, err := findMP4Box(file, "mdat")
	if err != nil {
		return Part{}, time.Time{}, err
	}
	if duration == 0 || media.Size() == 0 {
		return Part{}, time.Time{}, errors.New("empty MP4 recording")
	}
	return Part{Name: info.Name(), Duration: duration, Size: info.Size()}, info.ModTime().UTC(), nil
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
