package srvconn

import (
	"errors"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pkg/sftp"
	gossh "golang.org/x/crypto/ssh"

	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

var errNoAccountUser = errors.New("please select one of the account user")

func NewNodeDir(builders ...FolderBuilderOption) NodeDir {
	var dirConf folderOptions
	for i := range builders {
		builders[i](&dirConf)
	}
	return NodeDir{
		ID:          dirConf.ID,
		folderName:  dirConf.Name,
		subDirs:     map[string]os.FileInfo{},
		_subDirs:    sync.Map{},
		modeTime:    time.Now().UTC(),
		once:        new(sync.Once),
		loadSubFunc: dirConf.loadSubFunc,
	}
}

type FolderBuilderOption func(info *folderOptions)

type SubFoldersLoadFunc func() map[string]os.FileInfo

type folderOptions struct {
	ID          string
	Name        string
	RemoteAddr  string
	fromType    model.LabelField
	loadSubFunc SubFoldersLoadFunc

	asset *model.PermAsset

	token *model.ConnectToken

	accountUsername string

	terminalCfg *model.TerminalConfig
}

func WithFolderUsername(username string) FolderBuilderOption {
	return func(info *folderOptions) {
		info.accountUsername = username
	}
}

func WithFolderName(name string) FolderBuilderOption {
	return func(info *folderOptions) {
		info.Name = name
	}
}

func WithFolderID(id string) FolderBuilderOption {
	return func(info *folderOptions) {
		info.ID = id
	}
}

func WitRemoteAddr(addr string) FolderBuilderOption {
	return func(info *folderOptions) {
		info.RemoteAddr = addr
	}
}

func WithSubFoldersLoadFunc(loadFunc SubFoldersLoadFunc) FolderBuilderOption {
	return func(info *folderOptions) {
		info.loadSubFunc = loadFunc
	}
}

func WithAsset(asset model.PermAsset) FolderBuilderOption {
	return func(info *folderOptions) {
		info.asset = &asset
	}
}

func WithToken(token *model.ConnectToken) FolderBuilderOption {
	return func(info *folderOptions) {
		info.token = token
	}
}

func WithFromType(fromType model.LabelField) FolderBuilderOption {
	return func(info *folderOptions) {
		info.fromType = fromType
	}
}

func WithTerminalConfig(cfg *model.TerminalConfig) FolderBuilderOption {
	return func(info *folderOptions) {
		info.terminalCfg = cfg
	}
}

func NewAssetDir(jmsService *service.JMService, user *model.User, opts ...FolderBuilderOption) *AssetDir {
	var dirOpts folderOptions
	for _, setter := range opts {
		setter(&dirOpts)
	}
	conf := config.GetConf()
	detailAsset := dirOpts.asset
	var permAccounts []model.PermAccount
	if dirOpts.token != nil {
		account := dirOpts.token.Account
		actions := dirOpts.token.Actions
		permAccount := model.PermAccount{
			Name:       account.Name,
			Username:   account.Username,
			SecretType: account.SecretType.Value,
			Actions:    actions,
		}
		permAccounts = append(permAccounts, permAccount)
		detailAsset = dirOpts.asset
	}
	return &AssetDir{
		opts:        dirOpts,
		user:        user,
		detailAsset: detailAsset,
		modeTime:    time.Now().UTC(),
		suMaps:      generateSubAccountsFolderMap(permAccounts),
		ShowHidden:  conf.ShowHiddenFile,

		sftpSessions: sync.Map{},
		jmsService:   jmsService,
	}
}

type SftpFile struct {
	*sftp.File
	FTPLog    *model.FTPLog
	WriteOnly bool

	cleanupFunc func()
	logDone     <-chan struct{}
	uploadLimit int64
	openInfo    os.FileInfo
}

// OpenInfo reuses the snapshot taken for download size enforcement.
// Call Stat to revalidate a file after reading it.
func (s *SftpFile) OpenInfo() (os.FileInfo, error) {
	if s.openInfo != nil {
		return s.openInfo, nil
	}
	return s.Stat()
}

func (s *SftpFile) WriteAt(p []byte, off int64) (int, error) {
	if s.uploadLimit > 0 && (off < 0 || off > s.uploadLimit || int64(len(p)) > s.uploadLimit-off) {
		return 0, sftp.ErrSshFxPermissionDenied
	}
	return s.File.WriteAt(p, off)
}

func (s *SftpFile) Close() error {
	if s.cleanupFunc != nil {
		s.cleanupFunc()
	}
	err := s.File.Close()
	if s.logDone != nil {
		<-s.logDone
	}
	return err
}

type SftpConn struct {
	splitUploadAccess atomic.Bool
	permAccount       *model.PermAccount
	HomeDirPath       string
	client            *sftp.Client
	sshClient         *SSHClient
	sshSession        *gossh.Session
	stopTerminalClose func() bool
	token             *model.ConnectToken
	isClosed          atomic.Bool
	rootDirPath       string

	nextExpiredTime time.Time
	refs            atomic.Int32
	lock            sync.Mutex
	maxIdleTime     time.Duration
}

func (s *SftpConn) fileSizeLimit(upload bool) int64 {
	if s.token == nil || s.token.ClipboardPolicy == nil {
		return 0
	}
	item := s.token.ClipboardPolicy.Copy
	if upload {
		item = s.token.ClipboardPolicy.Paste
	}
	if item == nil || item.FileSizeLimit <= 0 {
		return 0
	}
	const bytesPerMegabyte = 1024 * 1024
	if int64(item.FileSizeLimit) > math.MaxInt64/bytesPerMegabyte {
		return math.MaxInt64
	}
	return int64(item.FileSizeLimit) * bytesPerMegabyte
}

func (s *SftpConn) checkFileSize(size int64, upload bool) error {
	if limit := s.fileSizeLimit(upload); limit > 0 && size > limit {
		return sftp.ErrSshFxPermissionDenied
	}
	return nil
}

func (s *SftpConn) IsExpired() bool {
	if s.Ref() > 0 {
		// some client is using
		return false
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	now := time.Now()
	return now.Sub(s.nextExpiredTime) > 0 || s.token.ExpireAt.IsExpired(now)
}

func (s *SftpConn) UpdateExpiredTime() {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.nextExpiredTime = time.Now().Add(s.maxIdleTime)
}

func (s *SftpConn) IncreaseRef() {
	s.refs.Add(1)
	s.UpdateExpiredTime()
}

func (s *SftpConn) DecreaseRef() {
	s.refs.Add(-1)
	s.UpdateExpiredTime()
}

func (s *SftpConn) Ref() int32 {
	return s.refs.Load()
}

func (s *SftpConn) IsOverwriteFile() bool {
	resolution := s.token.ConnectOptions.FilenameConflictResolution
	return !strings.EqualFold(resolution, FilenamePolicySuffix)
}

// check if the path is root path and disable to remove

func (s *SftpConn) IsRootPath(path string) bool {
	return s.rootDirPath == path
}

const (
	FilenamePolicyReplace = "replace"
	FilenamePolicySuffix  = "suffix"
)

func (s *SftpConn) interruptTransport() {
	if s.stopTerminalClose != nil {
		_ = s.sshSession.Close()
	} else if s.sshClient != nil {
		_ = s.sshClient.Close()
	}
}

func (s *SftpConn) Close() {
	if s.isClosed.Swap(true) {
		return
	}
	if s.stopTerminalClose != nil {
		s.stopTerminalClose()
	}
	s.interruptTransport()
	if s.client != nil {
		_ = s.client.Close()
	}
	if s.sshSession != nil {
		s.sshClient.ReleaseSession(s.sshSession)
	}
}

func NewFakeFile(name string, isDir bool) *FakeFileInfo {
	return &FakeFileInfo{
		name:    name,
		modTime: time.Now().UTC(),
		isDir:   isDir,
		size:    int64(0),
	}
}

func NewFakeSymFile(name string) *FakeFileInfo {
	return &FakeFileInfo{
		name:    name,
		modTime: time.Now().UTC(),
		size:    int64(0),
		symlink: name,
	}
}

type FakeFileInfo struct {
	name    string
	isDir   bool
	size    int64
	modTime time.Time
	symlink string
}

func (f *FakeFileInfo) Name() string { return f.name }
func (f *FakeFileInfo) Size() int64  { return f.size }
func (f *FakeFileInfo) Mode() os.FileMode {
	ret := os.FileMode(0644)
	if f.isDir {
		ret = os.FileMode(0755) | os.ModeDir
	}
	if f.symlink != "" {
		ret = os.FileMode(0777) | os.ModeSymlink
	}
	return ret
}
func (f *FakeFileInfo) ModTime() time.Time { return f.modTime }
func (f *FakeFileInfo) IsDir() bool        { return f.isDir }
func (f *FakeFileInfo) Sys() interface{} {
	return &syscall.Stat_t{Uid: 0, Gid: 0}
}

type FileInfoList []os.FileInfo

func (fl FileInfoList) Len() int {
	return len(fl)
}
func (fl FileInfoList) Swap(i, j int)      { fl[i], fl[j] = fl[j], fl[i] }
func (fl FileInfoList) Less(i, j int) bool { return fl[i].Name() < fl[j].Name() }
