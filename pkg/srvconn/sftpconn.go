package srvconn

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/pkg/sftp"

	"github.com/jumpserver-dev/sdk-go/model"
	"github.com/jumpserver-dev/sdk-go/service"
	"github.com/jumpserver/koko/pkg/logger"
)

var errNoSelectAsset = errors.New("please select one of the assets")

type UserSftpConn struct {
	User      *model.User
	Addr      string
	loginFrom model.LabelField

	Dirs map[string]os.FileInfo

	modeTime time.Time

	closed chan struct{}

	jmsService *service.JMService

	opts *userSftpOption

	assetDir *AssetDir
}

// SessionIDs returns the actual asset audit sessions created by this connection.
// Agent adapters use these IDs instead of inventing duplicate terminal sessions.
func (u *UserSftpConn) SessionIDs() []string {
	var result []string
	if u.assetDir != nil {
		u.assetDir.sftpSessions.Range(func(_, value any) bool {
			if session, ok := value.(*SftpSession); ok && session.sess != nil {
				result = append(result, session.sess.ID)
			}
			return true
		})
	}
	return result
}

func (u *UserSftpConn) SetOnSessionClosed(fn func()) {
	if u.assetDir != nil {
		u.assetDir.onSessionClosed = fn
	}
	for _, dir := range u.Dirs {
		if assetDir, ok := dir.(*AssetDir); ok {
			assetDir.onSessionClosed = fn
		}
	}
}

func (u *UserSftpConn) GetCurrentPath() string {
	if u.assetDir != nil {
		return u.assetDir.CurrentPath
	}
	return ""
}

func (u *UserSftpConn) ValidateAgentToolConfinement() error {
	if u.assetDir == nil {
		return sftp.ErrSshFxPermissionDenied
	}
	return u.assetDir.ValidateAgentToolConfinement()
}

func (u *UserSftpConn) ResolveAgentToolPath(path string) (string, error) {
	if u.assetDir == nil {
		return "", sftp.ErrSshFxPermissionDenied
	}
	return u.assetDir.ResolveAgentToolPath(path)
}

func (u *UserSftpConn) ReadDir(path string) (res []os.FileInfo, err error) {
	if u.assetDir != nil {
		return u.assetDir.ReadDir(path)
	}
	fi, restPath := u.ParsePath(path)
	if rootDir, ok := fi.(*UserSftpConn); ok {
		return rootDir.List()
	}

	if nodeDir, ok := fi.(*NodeDir); ok {
		return nodeDir.List()
	}
	if assetDir, ok := fi.(*AssetDir); ok {
		return assetDir.ReadDir(restPath)
	}

	return nil, errNoSelectAsset
}

func (u *UserSftpConn) ReadDirWithCurrentPath(path string) (
	res []os.FileInfo,
	currentPath string,
	err error,
) {
	if u.assetDir != nil {
		return u.assetDir.ReadDirWithCurrentPath(path)
	}
	res, err = u.ReadDir(path)
	return res, u.GetCurrentPath(), err
}

func (u *UserSftpConn) Stat(path string) (res os.FileInfo, err error) {
	if u.assetDir != nil {
		return u.assetDir.Stat(path)
	}

	fi, restPath := u.ParsePath(path)
	if rootDir, ok := fi.(*UserSftpConn); ok {
		return rootDir, nil
	}

	if nodeDir, ok := fi.(*NodeDir); ok {
		return nodeDir, nil
	}
	if assetDir, ok := fi.(*AssetDir); ok {
		return assetDir.Stat(restPath)
	}

	return nil, errNoSelectAsset
}

func (u *UserSftpConn) Lstat(path string) (res os.FileInfo, err error) {
	if u.assetDir != nil {
		return u.assetDir.Lstat(path)
	}

	fi, restPath := u.ParsePath(path)
	if rootDir, ok := fi.(*UserSftpConn); ok {
		return rootDir, nil
	}
	if nodeDir, ok := fi.(*NodeDir); ok {
		return nodeDir, nil
	}
	if assetDir, ok := fi.(*AssetDir); ok {
		return assetDir.Lstat(restPath)
	}
	return nil, errNoSelectAsset
}

func (u *UserSftpConn) ReadLink(path string) (name string, err error) {
	if u.assetDir != nil {
		return u.assetDir.ReadLink(path)
	}
	fi, restPath := u.ParsePath(path)
	if _, ok := fi.(*UserSftpConn); ok && restPath == "" {
		return "", sftp.ErrSshFxOpUnsupported
	}

	if _, ok := fi.(*NodeDir); ok {
		return "", errNoSelectAsset
	}
	if assetDir, ok := fi.(*AssetDir); ok {
		return assetDir.ReadLink(restPath)
	}

	return "", errNoSelectAsset
}

func (u *UserSftpConn) Rename(oldNamePath, newNamePath string) (err error) {
	if u.assetDir != nil {
		return u.assetDir.Rename(oldNamePath, newNamePath)
	}
	oldFi, oldRestPath := u.ParsePath(oldNamePath)
	newFi, newRestPath := u.ParsePath(newNamePath)
	if oldAssetDir, ok := oldFi.(*AssetDir); ok {
		if newAssetDir, newOk := newFi.(*AssetDir); newOk {
			if oldAssetDir == newAssetDir {
				return oldAssetDir.Rename(oldRestPath, newRestPath)
			}
		}

	}
	return sftp.ErrSshFxOpUnsupported
}

func (u *UserSftpConn) RemoveDirectory(path string) (err error) {
	if u.assetDir != nil {
		return u.assetDir.RemoveDirectory(path)
	}
	fi, restPath := u.ParsePath(path)
	if _, ok := fi.(*UserSftpConn); ok && restPath == "" {
		return sftp.ErrSshFxPermissionDenied
	}

	if _, ok := fi.(*NodeDir); ok {
		return errNoSelectAsset
	}
	if assetDir, ok := fi.(*AssetDir); ok {
		return assetDir.RemoveDirectory(restPath)
	}
	return errNoSelectAsset
}

func (u *UserSftpConn) Remove(path string) (err error) {
	if u.assetDir != nil {
		return u.assetDir.Remove(path)
	}
	fi, restPath := u.ParsePath(path)
	if _, ok := fi.(*UserSftpConn); ok && restPath == "" {
		return sftp.ErrSshFxPermissionDenied
	}

	if _, ok := fi.(*NodeDir); ok {
		return errNoSelectAsset
	}
	if assetDir, ok := fi.(*AssetDir); ok {
		return assetDir.Remove(restPath)
	}
	return errNoSelectAsset
}

func (u *UserSftpConn) MkdirAll(path string) (err error) {
	return u.mkdir(path, false)
}

func (u *UserSftpConn) MkdirExact(path string) (err error) {
	return u.mkdir(path, true)
}

func (u *UserSftpConn) mkdir(path string, exact bool) (err error) {
	if u.assetDir != nil {
		if exact {
			return u.assetDir.MkdirExact(path)
		}
		return u.assetDir.MkdirAll(path)
	}

	fi, restPath := u.ParsePath(path)
	if _, ok := fi.(*UserSftpConn); ok && restPath == "" {
		return sftp.ErrSshFxPermissionDenied
	}

	if _, ok := fi.(*NodeDir); ok {
		return errNoSelectAsset
	}
	if assetDir, ok := fi.(*AssetDir); ok {
		if exact {
			return assetDir.MkdirExact(restPath)
		}
		return assetDir.MkdirAll(restPath)
	}
	return errNoSelectAsset
}

func (u *UserSftpConn) Symlink(oldNamePath, newNamePath string) (err error) {
	if u.assetDir != nil {
		return u.assetDir.Symlink(oldNamePath, newNamePath)
	}
	oldFi, oldRestPath := u.ParsePath(oldNamePath)
	newFi, newRestPath := u.ParsePath(newNamePath)
	if oldAssetDir, ok := oldFi.(*AssetDir); ok {
		if newAssetDir, newOk := newFi.(*AssetDir); newOk {
			if oldAssetDir == newAssetDir {
				return oldAssetDir.Symlink(oldRestPath, newRestPath)
			}
		}
	}
	return sftp.ErrSshFxPermissionDenied
}

// Create keeps the native SFTP handle readable for recording after upload.
func (u *UserSftpConn) Create(path string) (*SftpFile, error) {
	return u.create(path, os.O_RDWR)
}

// CreateWriteOnly avoids a combined READ and WRITE request on services such as Azure Blob.
func (u *UserSftpConn) CreateWriteOnly(path string) (*SftpFile, error) {
	return u.create(path, os.O_WRONLY)
}

func (u *UserSftpConn) create(path string, mode int) (*SftpFile, error) {
	if u.assetDir != nil {
		return u.assetDir.create(path, mode, false, path)
	}

	fi, restPath := u.ParsePath(path)
	if _, ok := fi.(*UserSftpConn); ok {
		return nil, sftp.ErrSshFxPermissionDenied
	}

	if _, ok := fi.(*NodeDir); ok {
		return nil, errNoSelectAsset
	}
	if assetDir, ok := fi.(*AssetDir); ok {
		return assetDir.create(restPath, mode, false, restPath)
	}

	return nil, errNoSelectAsset
}

func (u *UserSftpConn) CreateEditorTemp(path, auditPath string) (*SftpFile, error) {
	if u.assetDir != nil {
		return u.assetDir.CreateEditorTemp(path, auditPath)
	}

	fi, restPath := u.ParsePath(path)
	auditFi, auditRestPath := u.ParsePath(auditPath)
	assetDir, ok := fi.(*AssetDir)
	if !ok {
		return nil, sftp.ErrSshFxPermissionDenied
	}
	if auditAssetDir, auditOk := auditFi.(*AssetDir); !auditOk || auditAssetDir != assetDir {
		return nil, sftp.ErrSshFxOpUnsupported
	}
	return assetDir.CreateEditorTemp(restPath, auditRestPath)
}

func (u *UserSftpConn) Open(path string) (*SftpFile, error) {
	if u.assetDir != nil {
		return u.assetDir.Open(path)
	}
	fi, restPath := u.ParsePath(path)
	if _, ok := fi.(*UserSftpConn); ok {
		return nil, sftp.ErrSshFxPermissionDenied
	}

	if _, ok := fi.(*NodeDir); ok {
		return nil, errNoSelectAsset
	}
	if assetDir, ok := fi.(*AssetDir); ok {
		return assetDir.Open(restPath)
	}

	return nil, errNoSelectAsset
}

func (u *UserSftpConn) OpenForChecksum(path string) (*SftpFile, error) {
	if u.assetDir != nil {
		return u.assetDir.OpenForChecksum(path)
	}
	fi, restPath := u.ParsePath(path)
	if assetDir, ok := fi.(*AssetDir); ok {
		return assetDir.OpenForChecksum(restPath)
	}
	return nil, sftp.ErrSshFxPermissionDenied
}

func (u *UserSftpConn) AtomicReplace(sourcePath, targetPath string) error {
	if u.assetDir != nil {
		return u.assetDir.AtomicReplace(sourcePath, targetPath)
	}
	sourceFi, sourceRestPath := u.ParsePath(sourcePath)
	targetFi, targetRestPath := u.ParsePath(targetPath)
	sourceAssetDir, ok := sourceFi.(*AssetDir)
	if !ok {
		return sftp.ErrSshFxPermissionDenied
	}
	if targetAssetDir, targetOk := targetFi.(*AssetDir); !targetOk || targetAssetDir != sourceAssetDir {
		return sftp.ErrSshFxOpUnsupported
	}
	return sourceAssetDir.AtomicReplace(sourceRestPath, targetRestPath)
}

func (u *UserSftpConn) AtomicCreate(sourcePath, targetPath string) (*model.FTPLog, error) {
	if u.assetDir != nil {
		return u.assetDir.AtomicCreate(sourcePath, targetPath)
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
	return sourceAssetDir.AtomicCreate(sourceRestPath, targetRestPath)
}

func (u *UserSftpConn) DiscardUploadTemp(path string) error {
	if u.assetDir != nil {
		return u.assetDir.DiscardUploadTemp(path)
	}
	fi, restPath := u.ParsePath(path)
	if assetDir, ok := fi.(*AssetDir); ok {
		return assetDir.DiscardUploadTemp(restPath)
	}
	return sftp.ErrSshFxPermissionDenied
}

func (u *UserSftpConn) Close() {
	for _, dir := range u.Dirs {
		if nodeDir, ok := dir.(*NodeDir); ok {
			nodeDir.close()
			continue
		}
		if assetDir, ok := dir.(*AssetDir); ok {
			assetDir.close()
			continue
		}
	}
	close(u.closed)
}

func (u *UserSftpConn) Name() string {
	return "/"
}

func (u *UserSftpConn) Size() int64 { return 0 }

func (u *UserSftpConn) Mode() os.FileMode {
	if u.opts.token != nil {
		return os.FileMode(0644) | os.ModeDir
	}
	return os.FileMode(0444) | os.ModeDir
}

func (u *UserSftpConn) ModTime() time.Time { return u.modeTime }

func (u *UserSftpConn) IsDir() bool { return true }

func (u *UserSftpConn) Sys() interface{} {
	return &syscall.Stat_t{Uid: 0, Gid: 0}
}

func (u *UserSftpConn) List() (res []os.FileInfo, err error) {
	if u.assetDir != nil {
		return u.assetDir.ReadDir("/")
	}
	for _, item := range u.Dirs {
		res = append(res, item)
	}
	return
}

func (u *UserSftpConn) ParsePath(path string) (fi os.FileInfo, restPath string) {
	path = strings.TrimPrefix(path, "/")
	data := strings.Split(path, "/")
	if len(data) == 1 && data[0] == "" {
		fi = u
		return
	}
	dirs := u.Dirs
	var ok bool
	for i := 0; i < len(data); i++ {
		fi, ok = dirs[data[i]]
		if !ok {
			restPath = strings.Join(data[i+1:], "/")
			break
		}
		if nodeDir, ok := fi.(*NodeDir); ok {
			nodeDir.loadSubNodeTree()
			dirs = nodeDir.subDirs
			continue
		}
		if assetDir, ok := fi.(*AssetDir); ok {
			assetDir.loadSystemUsers()
			restPath = strings.Join(data[i+1:], "/")
			break
		}
	}
	return
}

func (u *UserSftpConn) generateSubFoldersFromRootTree() map[string]os.FileInfo {
	nodeTrees, err := u.getNodeTreeByUserAndNodeKey("")
	if err != nil {
		logger.Errorf("User sftp initial err: %s", err)
		return map[string]os.FileInfo{}
	}
	return u.generateSubFoldersFromNodeTree(nodeTrees, true)
}

func (u *UserSftpConn) LoadNodeSubFoldersByKey(nodeKey string) SubFoldersLoadFunc {
	return func() map[string]os.FileInfo {
		nodeTrees, err := u.getNodeTreeByUserAndNodeKey(nodeKey)
		if err != nil {
			logger.Error(err)
			return nil
		}
		return u.generateSubFoldersFromNodeTree(nodeTrees, false)
	}
}

func (u *UserSftpConn) getNodeTreeByUserAndNodeKey(nodeKey string) (
	nodeTrees model.NodeTreeList, err error,
) {
	params := map[string]string{"include_assets": "true"}
	if nodeKey != "" {
		params["key"] = nodeKey
	}
	apiURL := fmt.Sprintf(service.UserPermsNodeTreeWithAssetURL, u.User.ID)
	_, err = u.jmsService.Call("GET", apiURL, nil, &nodeTrees, params)
	return
}

func (u *UserSftpConn) generateSubFoldersFromNodeTree(nodeTrees model.NodeTreeList, isRoot bool) map[string]os.FileInfo {
	dirs := map[string]os.FileInfo{}
	matchFunc := func(s string) bool {
		_, ok := dirs[s]
		return ok
	}
	for _, item := range nodeTrees {
		if isRoot && item.Pid != "" {
			// 根路径下目录 pid 是空字符
			continue
		}
		if item.ChkDisabled {
			// 资产被禁用，不显示
			continue
		}
		switch item.Meta.Type {
		case model.TreeTypeNode:
			node := item.Meta.Data
			folderName := cleanFolderName(node.Value)
			folderName = findAvailableKeyByPaddingSuffix(matchFunc, folderName, paddingCharacter)
			loadFunc := u.LoadNodeSubFoldersByKey(node.Key)
			opts := make([]FolderBuilderOption, 0, 3)
			opts = append(opts, WithFolderID(item.ID))
			opts = append(opts, WithFolderName(folderName))
			opts = append(opts, WithSubFoldersLoadFunc(loadFunc))
			nodeDir := NewNodeDir(opts...)
			dirs[folderName] = &nodeDir
		case model.TreeTypeAsset:
			assetMeta := item.Meta.Data
			if !assetMeta.SupportSFTP {
				logger.Debugf("Asset %s not support sftp protocol ignore", item.Name)
				continue
			}
			folderName := cleanFolderName(item.Name)
			folderName = findAvailableKeyByPaddingSuffix(matchFunc, folderName, paddingCharacter)
			opts := make([]FolderBuilderOption, 0, 4)
			opts = append(opts, WithFolderID(item.ID))
			opts = append(opts, WithFolderName(folderName))
			opts = append(opts, WitRemoteAddr(u.Addr))
			opts = append(opts, WithFromType(u.loginFrom))
			opts = append(opts, WithTerminalConfig(u.opts.terminalCfg))
			assetDir := NewAssetDir(u.jmsService, u.User, opts...)
			dirs[folderName] = assetDir
		}
	}
	return dirs
}

func (u *UserSftpConn) generateSubFoldersFromToken(token *model.ConnectToken) map[string]os.FileInfo {
	dirs := make(map[string]os.FileInfo)
	asset := token.Asset
	if !asset.IsSupportProtocol(ProtocolSFTP) {
		return dirs
	}
	folderName := cleanFolderName(asset.Name)
	opts := make([]FolderBuilderOption, 0, 5)
	opts = append(opts, WithFolderID(asset.ID))
	opts = append(opts, WithFolderName(folderName))
	opts = append(opts, WitRemoteAddr(u.Addr))
	opts = append(opts, WithToken(token))
	opts = append(opts, WithFromType(u.loginFrom))
	opts = append(opts, WithTerminalConfig(u.opts.terminalCfg))
	assetDir := NewAssetDir(u.jmsService, u.User, opts...)
	assetDir.isFromWebTerminal = true
	assetDir.loadSystemUsers()
	dirs[folderName] = assetDir
	u.assetDir = assetDir
	return dirs
}

func (u *UserSftpConn) generateSubFoldersFromAssets(assets []model.PermAsset) map[string]os.FileInfo {
	dirs := make(map[string]os.FileInfo)
	matchFunc := func(s string) bool {
		_, ok := dirs[s]
		return ok
	}
	for i := range assets {
		// todo: 后期优化 API 循环查询的情况
		permAssetDetail, err := u.jmsService.GetUserPermAssetDetailById(u.User.ID, assets[i].ID)
		if err != nil {
			logger.Errorf("Get perm detail asset %s err: %s", assets[i].Name, err)
			continue
		}
		if !permAssetDetail.SupportProtocol(ProtocolSFTP) {
			continue
		}
		folderName := cleanFolderName(assets[i].Name)
		folderName = findAvailableKeyByPaddingSuffix(matchFunc, folderName, paddingCharacter)
		opts := make([]FolderBuilderOption, 0, 5)
		opts = append(opts, WithFolderID(assets[i].ID))
		opts = append(opts, WithFolderName(folderName))
		opts = append(opts, WitRemoteAddr(u.Addr))
		opts = append(opts, WithAsset(assets[i]))
		opts = append(opts, WithFromType(u.loginFrom))
		opts = append(opts, WithTerminalConfig(u.opts.terminalCfg))
		opts = append(opts, WithFolderUsername(u.opts.accountUsername))
		assetDir := NewAssetDir(u.jmsService, u.User, opts...)
		dirs[folderName] = assetDir
	}
	return dirs
}

type userSftpOption struct {
	terminalSSHClient *SSHClient
	connectContext    context.Context
	user              *model.User
	RemoteAddr        string
	loginFrom         model.LabelField
	assets            []model.PermAsset
	token             *model.ConnectToken

	accountUsername string

	terminalCfg *model.TerminalConfig
}

type UserSftpOption func(*userSftpOption)

// WithConnectContext bounds token-based connection setup, including SFTP startup.
func WithConnectContext(ctx context.Context) UserSftpOption {
	return func(o *userSftpOption) { o.connectContext = ctx }
}

// WithTerminalSSHClient opens SFTP on a channel owned by the file session.
// The terminal retains ownership of the authenticated transport.
func WithTerminalSSHClient(ctx context.Context, client *SSHClient) UserSftpOption {
	return func(o *userSftpOption) {
		o.connectContext = ctx
		o.terminalSSHClient = client
	}
}

func WithUser(user *model.User) UserSftpOption {
	return func(o *userSftpOption) {
		o.user = user
	}
}

func WithRemoteAddr(addr string) UserSftpOption {
	return func(o *userSftpOption) {
		o.RemoteAddr = addr
	}
}

func WithLoginFrom(loginFrom model.LabelField) UserSftpOption {
	return func(o *userSftpOption) {
		o.loginFrom = loginFrom
	}
}

func WithAssets(assets []model.PermAsset) UserSftpOption {
	return func(o *userSftpOption) {
		o.assets = assets
	}
}

func WithConnectToken(token *model.ConnectToken) UserSftpOption {
	return func(o *userSftpOption) {
		o.token = token
	}
}

func WithAccountUsername(username string) UserSftpOption {
	return func(o *userSftpOption) {
		o.accountUsername = username
	}
}

func WithTerminalCfg(cfg *model.TerminalConfig) UserSftpOption {
	return func(o *userSftpOption) {
		o.terminalCfg = cfg
	}
}

func NewUserSftpConn(jmsService *service.JMService, opts ...UserSftpOption) *UserSftpConn {
	var sftpOpts userSftpOption
	for _, setter := range opts {
		setter(&sftpOpts)
	}
	u := UserSftpConn{
		User:       sftpOpts.user,
		Addr:       sftpOpts.RemoteAddr,
		loginFrom:  sftpOpts.loginFrom,
		Dirs:       map[string]os.FileInfo{},
		modeTime:   time.Now().UTC(),
		closed:     make(chan struct{}),
		jmsService: jmsService,
		opts:       &sftpOpts,
	}

	switch {
	case sftpOpts.token != nil:
		u.Dirs = u.generateSubFoldersFromToken(sftpOpts.token)
	case len(sftpOpts.assets) > 0:
		u.Dirs = u.generateSubFoldersFromAssets(sftpOpts.assets)
	default:
		u.Dirs = u.generateSubFoldersFromRootTree()
	}
	if u.assetDir != nil {
		u.assetDir.connectContext = sftpOpts.connectContext
		u.assetDir.terminalSSHClient = sftpOpts.terminalSSHClient
	}
	go u.run()
	return &u
}

func (u *UserSftpConn) run() {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-u.closed:
			logger.Infof("User %s sftp conn closed", u.User.String())
			return
		case <-tick.C:
			logger.Debugf("User %s sftp conn check expired", u.User.String())
		}
		for _, dir := range u.Dirs {
			if nodeDir, ok := dir.(*NodeDir); ok {
				nodeDir.checkExpired()
				continue
			}
			if assetDir, ok := dir.(*AssetDir); ok {
				assetDir.checkExpired()
			}
		}
	}
}

func cleanFolderName(folderName string) string {
	return strings.ReplaceAll(folderName, SFTPPathSeparator, "_")
}

const (
	SFTPPathSeparator = "/"
	paddingCharacter  = "_"
)

func findAvailableKeyByPaddingSuffix(match func(s string) bool, key string, suffix string) string {
	for match(key) {
		key = fmt.Sprintf("%s%s", key, suffix)
	}
	return key
}
