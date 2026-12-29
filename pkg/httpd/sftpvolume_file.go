package httpd

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/jumpserver/koko/pkg/common"
	"github.com/jumpserver/koko/pkg/logger"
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

func (u *sftpVolume) Download(path string) (io.ReadCloser, string, error) {
	if u.closed.Load() {
		return nil, "", os.ErrClosed
	}
	logger.Debug("WebVolume Download: ", path)
	fileName := filepath.Base(path)
	file, err := u.GetFile(path)
	if err != nil {
		logger.Errorf("Download file failed: %s", err)
		return nil, fileName, err
	}
	return file, fileName, nil
}

const maxWebSftpArchivePaths = 1000

// WriteArchive zips paths into w while walking SFTP, so no archive is staged
// on Koko. Every file goes through GetFile, which applies the same download
// permission, size limit, FTP log and file recording as a single download.
// flat keeps the legacy single-folder layout (entries relative to the folder);
// otherwise each selected item sits at the archive's top level.
func (u *sftpVolume) WriteArchive(w io.Writer, paths []string, flat bool) (string, error) {
	if len(paths) == 0 || len(paths) > maxWebSftpArchivePaths || (flat && len(paths) != 1) {
		return "", fmt.Errorf("invalid download paths")
	}
	archiveName := filepath.Base(paths[0])
	if len(paths) > 1 {
		archiveName = filepath.Base(filepath.Dir(paths[0]))
	}
	if !validArchiveName(archiveName) {
		archiveName = "files"
	}
	archiveName = fmt.Sprintf("%s-%s.zip", archiveName, time.Now().UTC().Format("20060102150405"))
	logger.Debug("WebVolume Download archive: ", paths)

	writer := zip.NewWriter(w)
	if flat {
		if err := u.zipFolder(writer, paths[0], ""); err != nil {
			return archiveName, err
		}
		return archiveName, writer.Close()
	}
	seen := make(map[string]struct{}, len(paths))
	for _, remotePath := range paths {
		name := filepath.Base(remotePath)
		if _, duplicate := seen[name]; duplicate || !validArchiveName(name) {
			return archiveName, fmt.Errorf("invalid download path: %s", remotePath)
		}
		seen[name] = struct{}{}
		info, err := u.conn.Stat(remotePath)
		if err != nil {
			return archiveName, err
		}
		if info.IsDir() {
			err = u.zipFolder(writer, remotePath, name)
		} else {
			err = u.zipFile(writer, remotePath, name, info)
		}
		if err != nil {
			return archiveName, err
		}
	}
	return archiveName, writer.Close()
}

func validArchiveName(name string) bool {
	return name != "" && name != "." && name != ".." && name != "/" && !strings.ContainsAny(name, "/\x00")
}

func (u *sftpVolume) zipFolder(zipWriter *zip.Writer, remotePath, basePath string) error {
	if u.closed.Load() {
		return os.ErrClosed
	}
	entries, err := u.conn.ReadDir(remotePath)
	if err != nil {
		return fmt.Errorf("failed to read remote directory: %v", err)
	}
	// The legacy flat layout has no root entry; every other folder gets one so
	// empty folders survive extraction.
	if basePath != "" {
		header := &zip.FileHeader{Name: basePath + "/", Method: zip.Store, Modified: time.Now().UTC()}
		if _, err := zipWriter.CreateHeader(header); err != nil {
			return fmt.Errorf("failed to create zip header for folder: %v", err)
		}
	}
	for _, entry := range entries {
		remoteFilePath := filepath.Join(remotePath, entry.Name())
		zipPath := path.Join(basePath, entry.Name())
		if entry.IsDir() {
			err = u.zipFolder(zipWriter, remoteFilePath, zipPath)
		} else {
			err = u.zipFile(zipWriter, remoteFilePath, zipPath, entry)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (u *sftpVolume) zipFile(zipWriter *zip.Writer, remotePath, zipPath string, info os.FileInfo) error {
	if u.closed.Load() {
		return os.ErrClosed
	}
	// Directory symlinks are never followed (no loops); file symlinks keep the
	// old behavior of archiving the target's content. Devices, FIFOs and
	// sockets are skipped so a read can't block or run forever.
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := u.conn.Stat(remotePath)
		if err != nil || !target.Mode().IsRegular() {
			logger.Debugf("Skip archive entry %s: not a regular file", remotePath)
			return nil
		}
		info = target
	} else if !info.Mode().IsRegular() {
		logger.Debugf("Skip archive entry %s: not a regular file", remotePath)
		return nil
	}
	remoteFile, err := u.GetFile(remotePath)
	if err != nil {
		return fmt.Errorf("failed to open remote file: %v", err)
	}
	defer remoteFile.Close()

	header := &zip.FileHeader{Name: zipPath, Method: zip.Deflate, Modified: info.ModTime().UTC()}
	writer, err := zipWriter.CreateHeader(header)
	if err != nil {
		return fmt.Errorf("failed to create zip header: %v", err)
	}
	if _, err = io.Copy(writer, remoteFile); err != nil {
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

	fileInfo, err := sf.Stat()
	if err != nil {
		_ = sf.Close()
		return nil, err
	}
	size := fileInfo.Size()

	u.recordFileChunk(sf, sf, 0, size)
	u.finishFileRecord(sf)

	_, _ = sf.Seek(0, io.SeekStart)
	return sf, nil
}

func (u *sftpVolume) UploadFile(path string, reader *bytes.Reader, totalSize int64) error {
	if totalSize < 0 || int64(reader.Len()) != totalSize {
		return fmt.Errorf("invalid file size")
	}
	u.lock.Lock()
	defer u.lock.Unlock()
	if u.closed.Load() {
		return os.ErrClosed
	}
	if err := u.conn.CheckUploadSize(path, totalSize); err != nil {
		return err
	}
	file, err := u.conn.Create(path)
	if err != nil {
		return err
	}
	if err := common.ChunkedFileTransfer(file, reader, 0, totalSize); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	u.recordFileChunk(file, reader, 0, totalSize)
	u.finishFileRecord(file)
	return nil
}

func (u *sftpVolume) SaveFile(
	ctx context.Context,
	path string,
	reader *bytes.Reader,
	totalSize int64,
	options fileMutationOptions,
) (FileInfo, error) {
	var result FileInfo
	if totalSize < 0 || int64(reader.Len()) != totalSize {
		return result, fmt.Errorf("invalid file size")
	}
	if totalSize > maxWebEditorFileSize {
		return result, fmt.Errorf("file exceeds the editor limit")
	}
	contentVersion, err := webSftpContentVersion(io.NewSectionReader(reader, 0, totalSize))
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
	if err := common.ChunkedFileTransfer(fd, reader, 0, totalSize); err != nil {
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
	u.recordFileChunk(fd, reader, 0, totalSize)
	u.finishFileRecord(fd)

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

func (u *sftpVolume) UploadChunk(cid int, path string, offset, dataSize int64, readerAt io.ReaderAt) error {
	u.lock.Lock()
	defer u.lock.Unlock()
	if u.closed.Load() {
		return os.ErrClosed
	}
	if offset < 0 || dataSize < 0 || offset > math.MaxInt64-dataSize {
		return fmt.Errorf("invalid file range")
	}
	if err := u.conn.CheckUploadSize(path, offset+dataSize); err != nil {
		return err
	}
	upload, ok := u.uploads[cid]
	if ok && upload.path != path {
		return fmt.Errorf("upload path does not match")
	}
	if !ok {
		file, err := u.conn.Create(path)
		if err != nil {
			return err
		}
		upload = &sftpUpload{path: path, file: file}
		u.uploads[cid] = upload
	}
	if err := common.ChunkedFileTransfer(upload.file, readerAt, offset, dataSize); err != nil {
		_ = upload.file.Close()
		u.discardFileRecord(upload.file)
		delete(u.uploads, cid)
		return err
	}
	u.recordFileChunk(upload.file, readerAt, offset, dataSize)
	return nil
}

func (u *sftpVolume) MergeChunk(cid int, path string) error {
	u.lock.Lock()
	defer u.lock.Unlock()
	if u.closed.Load() {
		return os.ErrClosed
	}
	upload, ok := u.uploads[cid]
	if !ok {
		return fmt.Errorf("chunk file not found %d", cid)
	}
	if upload.path != path {
		return fmt.Errorf("upload path does not match")
	}
	delete(u.uploads, cid)
	if err := upload.file.Close(); err != nil {
		u.discardFileRecord(upload.file)
		return err
	}
	u.finishFileRecord(upload.file)
	return nil
}

func (u *sftpVolume) recordFileChunk(file *srvconn.SftpFile, reader io.ReaderAt, offset, size int64) {
	if u.recorder == nil || file.FTPLog == nil {
		return
	}
	if err := u.recorder.ChunkedRecord(file.FTPLog, reader, offset, size); err != nil {
		logger.Errorf("Record file err: %s", err)
		u.discardFileRecord(file)
	}
}
