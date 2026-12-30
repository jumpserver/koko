package handler

import (
	"io"
	"os"
	"syscall"
	"time"

	"github.com/pkg/sftp"

	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/pkg/proxy"
	"github.com/jumpserver/koko/pkg/srvconn"
)

type SftpHandler struct {
	*srvconn.UserSftpConn

	recorder *proxy.FTPFileRecorder
}

func (s *SftpHandler) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	switch r.Method {
	case "List":
		logger.Debug("List method: ", r.Filepath)
		res, err := s.ReadDir(r.Filepath)
		fileInfos := make(listerat, 0, len(res))
		for i := 0; i < len(res); i++ {
			fileInfos = append(fileInfos, &wrapperSFTPFileInfo{f: res[i]})
		}
		return fileInfos, err
	case "Stat":
		logger.Debug("stat method: ", r.Filepath)
		fsInfo, err := s.Stat(r.Filepath)
		return listerat([]os.FileInfo{fsInfo}), err
	case "Readlink":
		logger.Debug("Readlink method", r.Filepath)
		filename, err := s.ReadLink(r.Filepath)
		fsInfo := srvconn.NewFakeSymFile(filename)
		return listerat([]os.FileInfo{&wrapperSFTPFileInfo{f: fsInfo}}), err
	}
	return nil, sftp.ErrSshFxOpUnsupported
}

func (s *SftpHandler) Filecmd(r *sftp.Request) (err error) {
	logger.Debug("File cmd: ", r.Filepath)

	switch r.Method {
	case "Setstat":
		return
	case "Rename":
		logger.Debugf("%s=>%s", r.Filepath, r.Target)
		return s.Rename(r.Filepath, r.Target)
	case "Rmdir":
		logger.Debug("Remove directory: ", r.Filepath)
		err = s.RemoveDirectory(r.Filepath)
	case "Remove":
		logger.Debug("Remove: ", r.Filepath)
		err = s.Remove(r.Filepath)
	case "Mkdir":
		logger.Debug("Mkdir: ", r.Filepath)
		err = s.MkdirAll(r.Filepath)
	case "Symlink":
		logger.Debugf("%s=>%s", r.Filepath, r.Target)
		err = s.Symlink(r.Filepath, r.Target)
	default:
		logger.Debug("Unsupported method: ", r.Method)
		return
	}
	return
}

func (s *SftpHandler) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	logger.Debug("File write: ", r.Filepath)
	f, err := s.Create(r.Filepath)
	if err != nil {
		return nil, err
	}

	return &sftpTransfer{file: f, record: s.recorder.Begin(-1), size: -1}, nil
}

func (s *SftpHandler) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	logger.Debug("File read: ", r.Filepath)
	f, err := s.Open(r.Filepath)
	if err != nil {
		return nil, err
	}
	if !s.recorder.Enabled() || f.FTPLog == nil {
		return &sftpTransfer{file: f}, nil
	}
	info, err := f.OpenInfo()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return &sftpTransfer{file: f, record: s.recorder.Begin(info.Size()), size: info.Size()}, nil
}

func (s *SftpHandler) Close() {
	s.UserSftpConn.Close()
}

type listerat []os.FileInfo

func (f listerat) ListAt(ls []os.FileInfo, offset int64) (int, error) {
	var n int
	if offset >= int64(len(f)) {
		return 0, io.EOF
	}
	n = copy(ls, f[offset:])
	if n < len(ls) {
		return n, io.EOF
	}
	return n, nil
}

// RequestServer drains all outstanding reads/writes before closing a handle.
type sftpTransfer struct {
	file   *srvconn.SftpFile
	record *proxy.FTPFileRecording
	size   int64
}

func (f *sftpTransfer) WriteAt(p []byte, off int64) (int, error) {
	n, err := f.file.WriteAt(p, off)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		f.record.Discard()
	} else {
		f.record.RecordAt(p, off)
	}
	return n, err
}

func (f *sftpTransfer) ReadAt(p []byte, off int64) (int, error) {
	n, err := f.file.ReadAt(p, off)
	if err != nil && err != io.EOF {
		f.record.Discard()
	} else {
		f.record.RecordAt(p[:n], off)
	}
	return n, err
}

func (f *sftpTransfer) TransferError(error) { f.record.Discard() }

func (f *sftpTransfer) Close() error {
	if err := f.file.Close(); err != nil {
		f.record.Discard()
		return err
	}
	f.record.Finish(f.file.FTPLog, f.size)
	return nil
}

type wrapperSFTPFileInfo struct {
	f os.FileInfo
}

func (w *wrapperSFTPFileInfo) Name() string {
	return w.f.Name()
}
func (w *wrapperSFTPFileInfo) Size() int64 { return w.f.Size() }
func (w *wrapperSFTPFileInfo) Mode() os.FileMode {
	return w.f.Mode()
}
func (w *wrapperSFTPFileInfo) ModTime() time.Time { return w.f.ModTime() }
func (w *wrapperSFTPFileInfo) IsDir() bool        { return w.f.IsDir() }
func (w *wrapperSFTPFileInfo) Sys() interface{} {
	if statInfo, ok := w.f.Sys().(*sftp.FileStat); ok {
		return &syscall.Stat_t{Uid: statInfo.UID, Gid: statInfo.GID}
	}
	if statInfo, ok := w.f.Sys().(*syscall.Stat_t); ok {
		return &syscall.Stat_t{Uid: statInfo.Uid, Gid: statInfo.Gid}
	}
	return &syscall.Stat_t{Uid: 0, Gid: 0}
}
