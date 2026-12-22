package srvconn

import (
	"fmt"
	"os"
	"time"

	"github.com/jumpserver-dev/sdk-go/model"
	"github.com/jumpserver/koko/pkg/logger"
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

// OpenUploadTemp opens a staging file for writing without truncating a resumed upload.
func (u *UserSftpConn) OpenUploadTemp(path string, create bool) (*SftpFile, error) {
	flags := os.O_WRONLY
	if create {
		flags |= os.O_CREATE | os.O_EXCL
	}
	return u.openUpload(path, flags)
}

// OpenUploadReader lets the transfer verify and record an upload without
// requiring download permission or emitting a separate download audit event.
func (u *UserSftpConn) OpenUploadReader(path string) (*SftpFile, error) {
	return u.openUpload(path, os.O_RDONLY)
}

func (u *UserSftpConn) openUpload(path string, flags int) (*SftpFile, error) {
	assetDir := u.assetDir
	if assetDir == nil {
		fi, restPath := u.ParsePath(path)
		assetDir, _ = fi.(*AssetDir)
		if assetDir == nil {
			return nil, sftp.ErrSshFxPermissionDenied
		}
		path = restPath
	}
	_, con, realPath, err := assetDir.resolveUploadPath(path)
	if err != nil {
		return nil, err
	}
	con.IncreaseRef()
	file, err := con.client.OpenFile(realPath, flags)
	if err == nil && flags&os.O_CREATE == 0 && con.fileSizeLimit(true) > 0 {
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
	return &SftpFile{File: file, cleanupFunc: con.DecreaseRef, uploadLimit: con.fileSizeLimit(true)}, nil
}

func (u *UserSftpConn) CommitUploadTemp(sourcePath, targetPath string, overwrite bool) (*model.FTPLog, error) {
	if u.assetDir != nil {
		return u.assetDir.CommitUploadTemp(sourcePath, targetPath, overwrite)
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
	return sourceAssetDir.CommitUploadTemp(sourceRestPath, targetRestPath, overwrite)
}

// CommitUploadTemp records the logical upload instead of a staging-file rename.
func (ad *AssetDir) CommitUploadTemp(sourcePath, targetPath string, overwrite bool) (*model.FTPLog, error) {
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
	if overwrite {
		err = sourceConn.client.PosixRename(sourceRealPath, targetRealPath)
	} else {
		if _, err = sourceConn.client.Stat(targetRealPath); err == nil {
			err = fmt.Errorf("file already exists")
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
