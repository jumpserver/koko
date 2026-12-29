package common

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
)

// GzipFileSHA256 hashes the stored bytes and verifies the stream through its
// trailer in one pass. A zero originalSize means the length was not recorded.
func GzipFileSHA256(path string, originalSize int64) (string, error) {
	// Match Luna's per-entry limit when recovering a legacy recording.
	const maxStreamBytes int64 = 4 << 30
	if originalSize < 0 || originalSize > maxStreamBytes {
		return "", fmt.Errorf("invalid gzip stream size %d", originalSize)
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	h := sha256.New()
	gz, err := gzip.NewReader(io.TeeReader(file, h))
	if err != nil {
		return "", err
	}
	defer gz.Close()
	limit := maxStreamBytes
	if originalSize > 0 {
		limit = originalSize
	}
	// Read one byte beyond the limit to force gzip to verify the trailer.
	size, err := io.CopyN(io.Discard, gz, limit+1)
	if err == nil {
		return "", fmt.Errorf("gzip stream exceeds %d bytes", limit)
	}
	if !errors.Is(err, io.EOF) {
		return "", err
	}
	if size == 0 {
		return "", errors.New("empty gzip stream")
	}
	if originalSize != 0 && size != originalSize {
		return "", fmt.Errorf("invalid gzip stream length %d (expected %d)", size, originalSize)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func CompressToGzipFile(srcPath, dstPath string) error {
	return compressToGzipFile(srcPath, dstPath, nil)
}

// CompressToGzipFileWithSHA256 hashes the complete gzip stream as it is written.
func CompressToGzipFileWithSHA256(srcPath, dstPath string) (string, error) {
	h := sha256.New()
	if err := compressToGzipFile(srcPath, dstPath, h); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func compressToGzipFile(srcPath, dstPath string, digest io.Writer) error {
	sf, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer sf.Close()
	sfInfo, err := sf.Stat()
	if err != nil {
		return err
	}
	df, err := os.Create(dstPath)
	if err != nil {
		return err
	}
	var dst io.Writer = df
	if digest != nil {
		dst = io.MultiWriter(df, digest)
	}
	writer := gzip.NewWriter(dst)
	writer.Name = sfInfo.Name()
	writer.ModTime = sfInfo.ModTime()
	_, err = io.Copy(writer, sf)
	return errors.Join(err, writer.Close(), df.Close())
}
