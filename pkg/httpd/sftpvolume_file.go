package httpd

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jumpserver/koko/pkg/common"
	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/pkg/proxy"
	"github.com/jumpserver/koko/pkg/srvconn"
)

const (
	maxWebEditorFileSize  = 10 * 1024 * 1024
	webSftpConflictErrMsg = "remote file changed"
	webSftpAbsentVersion  = "absent"
)

var ErrWebSftpFileConflict = errors.New(webSftpConflictErrMsg)

type FileInfo struct {
	Name    string `json:"name"`
	Size    int64  `json:"size,string"`
	Perm    string `json:"perm"`
	ModTime int64  `json:"mod_time,string"`
	Type    string `json:"type"`
	IsDir   bool   `json:"is_dir"`
	Version string `json:"version"`
}

func newWebSftpFileInfo(info os.FileInfo) FileInfo {
	return FileInfo{
		Name:    info.Name(),
		Size:    info.Size(),
		Perm:    info.Mode().String(),
		ModTime: info.ModTime().Unix(),
		IsDir:   info.IsDir(),
		Version: webSftpFileVersion(info),
	}
}

func webSftpFileVersion(info os.FileInfo) string {
	// This token crosses JSON and model/tool boundaries. Keep it printable and
	// distinct from the sha256: content versions used by the text editor.
	return fmt.Sprintf("stat:%d:%d:%s", info.Size(), info.ModTime().Unix(), info.Mode().String())
}

func webSftpContentVersion(reader io.Reader) (string, error) {
	hash := sha256.New()
	if _, err := io.Copy(hash, reader); err != nil {
		return "", err
	}
	return fmt.Sprintf("sha256:%x", hash.Sum(nil)), nil
}

func (u *sftpVolume) List(path string) ([]FileInfo, string, error) {
	if u.closed.Load() {
		return nil, "", os.ErrClosed
	}
	logger.Debug("Volume List: ", path)
	files := make([]FileInfo, 0)

	originFiles, currentPath, err := u.conn.ReadDirWithCurrentPath(path)
	if err != nil {
		logger.Errorf("ReadDir %s failed: %s", path, err)
		return files, currentPath, err
	}

	for _, info := range originFiles {
		files = append(files, newWebSftpFileInfo(info))
	}
	return files, currentPath, nil
}

func (u *sftpVolume) Download(path string, isDir bool) (io.ReadCloser, string, error) {
	if u.closed.Load() {
		return nil, "", os.ErrClosed
	}
	logger.Debug("WebVolume Download: ", path)
	fileName := filepath.Base(path)
	if !isDir {
		file, err := u.GetFile(path)
		if err != nil {
			logger.Errorf("Download file failed: %s", err)
			return nil, fileName, err
		}
		return file, fileName, nil
	}

	filename := fmt.Sprintf("%s-%s.zip",
		filepath.Base(path), time.Now().UTC().Format("20060102150405"))
	file, err := os.CreateTemp("", "koko-download-*.zip")
	if err != nil {
		return nil, fileName, err
	}
	archive := &temporaryDownload{File: file}
	complete := false
	defer func() {
		if !complete {
			_ = archive.Close()
		}
	}()
	writer := zip.NewWriter(file)
	if err := u.zipFolder(writer, path, ""); err != nil {
		return nil, fileName, err
	}
	if err := writer.Close(); err != nil {
		return nil, fileName, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, fileName, err
	}
	complete = true
	return archive, filename, nil
}

// The returned download owns the archive, including deletion on Close.
type temporaryDownload struct{ *os.File }

func (f *temporaryDownload) Close() error {
	return errors.Join(f.File.Close(), os.Remove(f.Name()))
}

func (u *sftpVolume) zipFolder(zipWriter *zip.Writer, remotePath, basePath string) error {
	if u.closed.Load() {
		return os.ErrClosed
	}
	entries, err := u.conn.ReadDir(remotePath)
	if err != nil {
		return fmt.Errorf("failed to read remote directory: %v", err)
	}

	if len(entries) == 0 {
		header := &zip.FileHeader{
			Name:   basePath + "/",
			Method: zip.Store,
		}
		header.Modified = time.Now().UTC()

		_, err := zipWriter.CreateHeader(header)
		if err != nil {
			return fmt.Errorf("failed to create zip header for empty folder: %v", err)
		}
		return nil
	}

	for _, entry := range entries {
		remoteFilePath := filepath.Join(remotePath, entry.Name())
		localRelativePath := filepath.Join(basePath, entry.Name())

		if entry.IsDir() {
			if err := u.zipFolder(zipWriter, remoteFilePath, localRelativePath); err != nil {
				return err
			}
		} else {
			if err := u.zipFile(zipWriter, remoteFilePath, localRelativePath); err != nil {
				return err
			}
		}
	}
	return nil
}

func (u *sftpVolume) zipFile(zipWriter *zip.Writer, remotePath, zipPath string) error {
	remoteFile, err := u.GetFile(remotePath)
	if err != nil {
		return fmt.Errorf("failed to open remote file: %v", err)
	}
	defer remoteFile.Close()

	header := &zip.FileHeader{
		Name:   zipPath,
		Method: zip.Deflate,
	}

	header.Modified = time.Now().UTC()

	writer, err := zipWriter.CreateHeader(header)
	if err != nil {
		return fmt.Errorf("failed to create zip header: %v", err)
	}

	_, err = io.Copy(writer, remoteFile)
	if err != nil {
		return fmt.Errorf("failed to copy file content to zip: %v", err)
	}

	return nil
}

func (u *sftpVolume) GetFile(path string) (io.ReadCloser, error) {
	if u.closed.Load() {
		return nil, os.ErrClosed
	}
	logger.Debug("WebVolume GetFile path: ", path)
	sf, err := u.conn.Open(path)
	if err != nil {
		return nil, err
	}

	if !u.recorder.Enabled() || sf.FTPLog == nil {
		return sf, nil
	}
	fileInfo, err := sf.OpenInfo()
	if err != nil {
		_ = sf.Close()
		return nil, err
	}
	record := u.recorder.Begin(fileInfo.Size())
	if record == nil {
		return sf, nil
	}
	return &recordedDownload{file: sf, record: record, size: fileInfo.Size()}, nil
}

// Wrap Read as well as zip downloads without exposing sftp.File.WriteTo,
// which would bypass the recording.
type recordedDownload struct {
	file         *srvconn.SftpFile
	record       *proxy.FTPFileRecording
	offset, size int64
}

func (d *recordedDownload) Read(p []byte) (int, error) {
	n, err := d.file.Read(p)
	if err != nil && err != io.EOF {
		d.record.Discard()
	} else {
		d.record.RecordAt(p[:n], d.offset)
		d.offset += int64(n)
	}
	return n, err
}

// Keep SFTP's pipelined reads when io.Copy streams a file into a ZIP.
func (d *recordedDownload) WriteTo(w io.Writer) (int64, error) {
	return io.CopyBuffer(w, struct{ io.Reader }{d}, make([]byte, min(max(d.size, 1), transferChunkMaxSize)))
}

func (d *recordedDownload) Close() error {
	if err := d.file.Close(); err != nil {
		d.record.Discard()
		return err
	}
	d.record.Finish(d.file.FTPLog, d.size)
	return nil
}

func writeEditorFile(file *srvconn.SftpFile, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	n, err := file.WriteAt(data, 0)
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}
	return err
}

func (u *sftpVolume) SaveFile(
	ctx context.Context,
	path string,
	data []byte,
	totalSize int64,
	options fileMutationOptions,
) (FileInfo, error) {
	var result FileInfo
	if totalSize < 0 || int64(len(data)) != totalSize {
		return result, fmt.Errorf("invalid file size")
	}
	if totalSize > maxWebEditorFileSize {
		return result, fmt.Errorf("file exceeds the editor limit")
	}
	contentVersion, err := webSftpContentVersion(bytes.NewReader(data))
	if err != nil {
		return result, err
	}

	u.lock.Lock()
	defer u.lock.Unlock()
	paths, err := u.mutationPaths(ctx, options.confined, path)
	if err != nil {
		return result, err
	}
	path = paths[0]

	if err := u.conn.CheckUploadSize(path, totalSize); err != nil {
		return result, err
	}
	if options.expectedVersion != nil && !options.force {
		if err := u.verifyExpectedVersion(path, *options.expectedVersion, false); err != nil {
			return result, err
		}
	}

	tempPath := filepath.Join(filepath.Dir(path), fmt.Sprintf(".jumpserver-editor-%s.tmp", common.UUID()))
	removeTemp := true
	defer func() {
		if !removeTemp {
			return
		}
		if err := u.conn.DiscardUploadTemp(tempPath); err != nil && !isSftpNotExist(err) {
			logger.Warnf("Discard editor temp file %s failed: %s", tempPath, err)
		}
	}()

	createOnly := options.expectedVersion != nil && !options.force && *options.expectedVersion == webSftpAbsentVersion
	var fd *srvconn.SftpFile
	if createOnly {
		fd, err = u.conn.OpenUploadTemp(tempPath, true)
	} else {
		fd, err = u.conn.CreateEditorTemp(tempPath, path)
	}
	if err != nil {
		return result, err
	}
	if err := writeEditorFile(fd, data); err != nil {
		_ = fd.Close()
		return result, err
	}
	if err := fd.Close(); err != nil {
		return result, err
	}

	if options.expectedVersion != nil && !options.force {
		if err := u.verifyExpectedVersion(path, *options.expectedVersion, true); err != nil {
			return result, err
		}
	}
	if err := u.check(ctx); err != nil {
		return result, err
	}
	if createOnly {
		fd.FTPLog, err = u.conn.AtomicCreate(tempPath, path)
	} else {
		err = u.conn.AtomicReplace(tempPath, path)
	}
	if err != nil {
		if createOnly {
			if _, statErr := u.conn.Stat(path); statErr == nil {
				return result, ErrWebSftpFileConflict
			}
		}
		return result, err
	}
	removeTemp = false
	record := u.recorder.Begin(totalSize)
	record.RecordAt(data, 0)
	record.Finish(fd.FTPLog, totalSize)

	info, err := u.conn.Stat(path)
	if err != nil {
		return result, err
	}
	result = newWebSftpFileInfo(info)
	result.Version = contentVersion
	return result, nil
}

func (u *sftpVolume) verifyExpectedVersion(path, expectedVersion string, verifyContent bool) error {
	info, err := u.conn.Stat(path)
	if expectedVersion == webSftpAbsentVersion {
		switch {
		case err == nil:
			return ErrWebSftpFileConflict
		case isSftpNotExist(err):
			return nil
		default:
			return err
		}
	}
	if err != nil {
		if isSftpNotExist(err) {
			return ErrWebSftpFileConflict
		}
		return err
	}
	if !strings.HasPrefix(expectedVersion, "sha256:") {
		if webSftpFileVersion(info) != expectedVersion {
			return ErrWebSftpFileConflict
		}
		return nil
	}
	if !verifyContent {
		return nil
	}
	if info.IsDir() || info.Size() > maxWebEditorFileSize {
		return ErrWebSftpFileConflict
	}
	file, err := u.conn.OpenForChecksum(path)
	if err != nil {
		return err
	}
	defer file.Close()
	currentVersion, err := webSftpContentVersion(io.LimitReader(file, maxWebEditorFileSize+1))
	if err != nil {
		return err
	}
	if currentVersion != expectedVersion {
		return ErrWebSftpFileConflict
	}
	return nil
}
