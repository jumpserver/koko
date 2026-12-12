package replay

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"
)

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
