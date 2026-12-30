package srvconn

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/pkg/sftp"
)

func (u *UserSftpConn) CheckUploadSize(path string, size int64) error {
	assetDir, restPath := u.assetDir, path
	if assetDir == nil {
		fi, parsedPath := u.ParsePath(path)
		assetDir, _ = fi.(*AssetDir)
		restPath = parsedPath
	}
	if assetDir == nil {
		return sftp.ErrSshFxPermissionDenied
	}
	_, con, _, err := assetDir.resolveUploadPath(restPath)
	if err != nil {
		return err
	}
	return con.checkFileSize(size, true)
}

func (ad *AssetDir) createUploadFile(con *SftpConn, path string, overwrite bool) (*sftp.File, bool, error) {
	if overwrite {
		return ad.openUploadFile(con, path, os.O_WRONLY, os.O_CREATE|os.O_TRUNC)
	}
	for {
		file, writeOnly, err := ad.openUploadFile(con, path, os.O_WRONLY, os.O_CREATE|os.O_EXCL)
		// SFTP v3 reports EEXIST as a generic failure. Only probe on that error.
		var status *sftp.StatusError
		if err == nil || !errors.As(err, &status) || status.FxCode() != sftp.ErrSSHFxFailure {
			return file, writeOnly, err
		}
		if _, statErr := con.client.Lstat(path); statErr != nil {
			return nil, false, err
		}
		path = duplicateUploadPath(path)
	}
}

// Native uploads record acknowledged bytes and only need write access.
// Web transfers may reuse a readable stage to verify duplicate chunks.
func (ad *AssetDir) openUploadFile(con *SftpConn, path string, access, flags int) (*sftp.File, bool, error) {
	if ad.opts.fromType != model.LoginFromWeb {
		file, err := con.client.OpenFile(path, access|flags)
		return file, access == os.O_WRONLY, err
	}
	if !con.splitUploadAccess.Load() {
		file, err := con.client.OpenFile(path, os.O_RDWR|flags)
		var status *sftp.StatusError
		if err == nil || !errors.As(err, &status) || status.FxCode() != sftp.ErrSSHFxOpUnsupported {
			return file, false, err
		}
	}
	file, err := con.client.OpenFile(path, access|flags)
	if err == nil {
		con.splitUploadAccess.Store(true)
	}
	return file, access == os.O_WRONLY, err
}

// OpenUploadTemp accesses upload staging data under upload permission. Internal
// reads and writes are audited once by CommitUploadTemp, against the final path.
func (u *UserSftpConn) OpenUploadTemp(path string, create bool) (*SftpFile, error) {
	return u.openUpload(path, create, os.O_WRONLY)
}

func (u *UserSftpConn) OpenUploadReader(path string) (*SftpFile, error) {
	return u.openUpload(path, false, os.O_RDONLY)
}

func (u *UserSftpConn) openUpload(path string, create bool, access int) (*SftpFile, error) {
	if u.assetDir != nil {
		return u.assetDir.openUpload(path, create, access)
	}
	fi, restPath := u.ParsePath(path)
	if assetDir, ok := fi.(*AssetDir); ok {
		return assetDir.openUpload(restPath, create, access)
	}
	return nil, sftp.ErrSshFxPermissionDenied
}

func (ad *AssetDir) openUpload(path string, create bool, access int) (*SftpFile, error) {
	_, con, realPath, err := ad.resolveUploadPath(path)
	if err != nil {
		return nil, err
	}
	con.IncreaseRef()
	var flags int
	if create {
		// A concurrent prepare must never truncate an existing resumable upload.
		flags = os.O_CREATE | os.O_EXCL
	}
	file, writeOnly, err := ad.openUploadFile(con, realPath, access, flags)
	if err == nil && !create && con.fileSizeLimit(true) > 0 {
		var info os.FileInfo
		info, err = file.Stat()
		if err == nil {
			err = con.checkFileSize(info.Size(), true)
		}
		if err != nil {
			_ = file.Close()
		}
	}
	if err != nil {
		con.DecreaseRef()
		return nil, err
	}
	return &SftpFile{File: file, WriteOnly: writeOnly, cleanupFunc: con.DecreaseRef, uploadLimit: con.fileSizeLimit(true)}, nil
}

func (u *UserSftpConn) CommitUploadTemp(sourcePath, targetPath string, overwrite bool) (*model.FTPLog, error) {
	policy := "ask"
	if overwrite {
		policy = "overwrite"
	}
	return u.CommitUploadWithPolicy(sourcePath, targetPath, policy)
}

func (u *UserSftpConn) CommitUploadWithPolicy(sourcePath, targetPath, policy string) (*model.FTPLog, error) {
	if u.assetDir != nil {
		return u.assetDir.commitUploadTemp(sourcePath, targetPath, policy)
	}
	sourceFi, sourceRestPath := u.ParsePath(sourcePath)
	targetFi, targetRestPath := u.ParsePath(targetPath)
	sourceAssetDir, ok := sourceFi.(*AssetDir)
	if !ok {
		return nil, sftp.ErrSshFxPermissionDenied
	}
	if targetAssetDir, targetOk := targetFi.(*AssetDir); !targetOk || targetAssetDir != sourceAssetDir {
		return nil, sftp.ErrSshFxOpUnsupported
	}
	return sourceAssetDir.commitUploadTemp(sourceRestPath, targetRestPath, policy)
}

// commitUploadTemp records the logical upload instead of a staging-file rename.
func (ad *AssetDir) commitUploadTemp(sourcePath, targetPath, policy string) (*model.FTPLog, error) {
	_, sourceConn, sourceRealPath, err := ad.resolveUploadPath(sourcePath)
	if err != nil {
		return nil, err
	}
	su, targetConn, targetRealPath, err := ad.resolveUploadPath(targetPath)
	if err != nil {
		return nil, err
	}
	if sourceConn != targetConn {
		return nil, sftp.ErrSshFxOpUnsupported
	}
	sourceConn.IncreaseRef()
	defer sourceConn.DecreaseRef()
	if sourceConn.fileSizeLimit(true) > 0 {
		info, statErr := sourceConn.client.Stat(sourceRealPath)
		if statErr != nil {
			return nil, statErr
		}
		if sizeErr := sourceConn.checkFileSize(info.Size(), true); sizeErr != nil {
			return ad.CreateFTPLog(su, model.OperateUpload, targetRealPath, false), sizeErr
		}
	}
	overwrite := policy == "overwrite"
	if policy == "session" {
		// IDE uploads inherit the same filename policy as the legacy Create path.
		_, posix := targetConn.client.HasExtension("posix-rename@openssh.com")
		overwrite = targetConn.IsOverwriteFile() && posix
	}
	if overwrite {
		err = sourceConn.client.PosixRename(sourceRealPath, targetRealPath)
	} else {
		suffix := policy == "session" && !targetConn.IsOverwriteFile()
		stat := targetConn.client.Stat
		if suffix {
			stat = targetConn.client.Lstat
		}
		var info os.FileInfo
		info, err = stat(targetRealPath)
		for suffix && err == nil {
			targetRealPath = duplicateUploadPath(targetRealPath)
			info, err = stat(targetRealPath)
		}
		if err == nil {
			// Servers without posix-rename can use the editor's replace/restore path.
			if policy == "session" && info.Mode().IsRegular() {
				err = ad.AtomicReplace(sourcePath, targetPath)
			} else {
				err = fmt.Errorf("file already exists")
			}
		} else if os.IsNotExist(err) {
			err = sourceConn.client.Rename(sourceRealPath, targetRealPath)
		}
	}
	if err == nil {
		now := time.Now()
		if timeErr := sourceConn.client.Chtimes(targetRealPath, now, now); timeErr != nil {
			logger.Debugf("Set upload mtime %s failed: %s", targetRealPath, timeErr)
		}
	}
	return ad.CreateFTPLog(su, model.OperateUpload, targetRealPath, err == nil), err
}
