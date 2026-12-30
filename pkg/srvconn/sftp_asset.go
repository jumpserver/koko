package srvconn

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pkg/sftp"
	gossh "golang.org/x/crypto/ssh"

	com "github.com/jumpserver/koko/pkg/common"
	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/pkg/session"
	"github.com/jumpserver/koko/pkg/sshcert"
	"github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

type AssetDir struct {
	terminalSSHClient *SSHClient
	connectContext    context.Context
	opts              folderOptions

	modeTime time.Time

	user        *model.User
	detailAsset *model.PermAsset
	once        sync.Once
	suMaps      map[string]*model.PermAccount

	mu           sync.Mutex
	sftpSessions sync.Map

	ShowHidden bool

	jmsService *service.JMService

	isFromWebTerminal bool
	CurrentPath       string
	onSessionClosed   func()
	terminated        bool
}

func (ad *AssetDir) Name() string {
	return ad.opts.Name
}

func (ad *AssetDir) Size() int64 { return 0 }

func (ad *AssetDir) Mode() os.FileMode {
	if len(ad.suMaps) > 1 {
		return os.FileMode(0444) | os.ModeDir
	}
	return os.FileMode(0644) | os.ModeDir
}

func (ad *AssetDir) ModTime() time.Time { return ad.modeTime }

func (ad *AssetDir) IsDir() bool { return true }

func (ad *AssetDir) Sys() interface{} {
	return &syscall.Stat_t{Uid: 0, Gid: 0}
}

func (ad *AssetDir) loadSystemUsers() {
	ad.once.Do(func() {
		if ad.suMaps == nil {
			ad.loadSubAccountDirs()
		}
		if ad.detailAsset == nil {
			ad.loadAssetDetail()
		}
	})
}

func (ad *AssetDir) loadSubAccountDirs() {
	permAssetDetail, err := ad.jmsService.GetUserPermAssetDetailById(ad.user.ID, ad.opts.ID)
	if err != nil {
		logger.Errorf("Get asset %s perm asset detail err: %s", ad.opts.ID, err)
		return
	}
	accounts := make([]model.PermAccount, 0, len(permAssetDetail.PermedAccounts))
	for i := 0; i < len(permAssetDetail.PermedAccounts); i++ {
		pAccount := permAssetDetail.PermedAccounts[i]
		if ad.opts.accountUsername != "" && ad.opts.accountUsername != pAccount.Username {
			continue
		}
		accounts = append(accounts, pAccount)
	}
	ad.suMaps = generateSubAccountsFolderMap(accounts)

}

func generateSubAccountsFolderMap(accounts []model.PermAccount) map[string]*model.PermAccount {
	if len(accounts) == 0 {
		return nil
	}
	sus := make(map[string]*model.PermAccount)
	matchFunc := func(s string) bool {
		_, ok := sus[s]
		return ok
	}
	for i := 0; i < len(accounts); i++ {
		//  不支持 @USER 和 @INPUT，
		switch accounts[i].Username {
		case model.InputUser, model.DynamicUser, model.ANONUser:
			logger.Debugf("Skip unSupported account %s", accounts[i].Name)
			continue
		default:
		}
		folderName := cleanFolderName(accounts[i].Name)
		folderName = findAvailableKeyByPaddingSuffix(matchFunc, folderName, paddingCharacter)
		sus[folderName] = &accounts[i]
	}
	return sus
}

func (ad *AssetDir) loadAssetDetail() {
	detailAsset, err := ad.jmsService.GetUserPermAssetDetailById(ad.user.ID, ad.opts.ID)
	if err != nil {
		logger.Errorf("Load asset detail err: %s", err)
		return
	}
	permAsset := &model.PermAsset{
		ID:       detailAsset.ID,
		Name:     detailAsset.Name,
		Address:  detailAsset.Address,
		Comment:  detailAsset.Comment,
		Platform: detailAsset.Platform,
		OrgID:    detailAsset.OrgID,
		OrgName:  detailAsset.OrgName,
		IsActive: detailAsset.IsActive,
		Type:     detailAsset.Type,
		Category: detailAsset.Category,
	}
	ad.detailAsset = permAsset
}

func (con *SftpConn) uploadTarget(realPath string) string {
	for !con.IsOverwriteFile() {
		if exitFile := IsExistPath(con.client, realPath); !exitFile {
			break
		}
		oldPath := realPath
		ext := filepath.Ext(realPath)
		realPath = fmt.Sprintf("%s_duplicate_%s%s", realPath[:len(realPath)-len(ext)],
			strconv.FormatInt(time.Now().Unix(), 10), realPath[len(realPath)-len(ext):])
		logger.Infof("Change duplicate dir path %s to %s", oldPath, realPath)
	}
	return realPath
}

func (ad *AssetDir) Create(path string) (*SftpFile, error) {
	return ad.create(path, false, path)
}

func (ad *AssetDir) CreateEditorTemp(path, auditPath string) (*SftpFile, error) {
	return ad.create(path, true, auditPath)
}

func (ad *AssetDir) create(path string, overwrite bool, auditPath string) (*SftpFile, error) {
	pathData := ad.parsePath(path)
	folderName, ok := ad.IsUniqueSu()
	if !ok {
		if len(pathData) == 1 && pathData[0] == "" {
			return nil, sftp.ErrSshFxPermissionDenied
		}
		folderName = pathData[0]
		pathData = pathData[1:]
	}
	su, ok := ad.suMaps[folderName]
	if !ok {
		return nil, errNoAccountUser
	}
	if !su.Actions.EnableUpload() {
		return nil, sftp.ErrSshFxPermissionDenied
	}

	con, realPath := ad.GetSFTPAndRealPath(su, strings.Join(pathData, "/"))
	if con == nil || con.isClosed.Load() {
		return nil, sftp.ErrSshFxConnectionLost
	}
	con.IncreaseRef()
	auditFilename := realPath
	if auditPath != path {
		auditPathData := ad.parsePath(auditPath)
		auditFolderName, auditUnique := ad.IsUniqueSu()
		if !auditUnique {
			if len(auditPathData) == 1 && auditPathData[0] == "" {
				con.DecreaseRef()
				return nil, sftp.ErrSshFxPermissionDenied
			}
			auditFolderName = auditPathData[0]
			auditPathData = auditPathData[1:]
		}
		if auditFolderName != folderName {
			con.DecreaseRef()
			return nil, sftp.ErrSshFxOpUnsupported
		}
		auditCon, auditRealPath := ad.GetSFTPAndRealPath(su, strings.Join(auditPathData, "/"))
		if auditCon != con {
			con.DecreaseRef()
			return nil, sftp.ErrSshFxOpUnsupported
		}
		auditFilename = auditRealPath
	}
	if !overwrite {
		realPath = con.uploadTarget(realPath)
	}
	sf, writeOnly, err := ad.openUploadFile(con, realPath, os.O_WRONLY, os.O_CREATE|os.O_TRUNC)
	operate := model.OperateUpload
	if err != nil {
		ad.CreateFTPLog(su, operate, auditFilename, false)
		con.DecreaseRef()
		return nil, err
	}
	f := &SftpFile{File: sf, WriteOnly: writeOnly, cleanupFunc: con.DecreaseRef, uploadLimit: con.fileSizeLimit(true)}
	f.FTPLog = ad.createFTPLog(su, operate, auditFilename, true, f)
	return f, nil
}

func (ad *AssetDir) MkdirAll(path string) (err error) {
	return ad.mkdir(path, false)
}

func (ad *AssetDir) MkdirExact(path string) (err error) {
	return ad.mkdir(path, true)
}

func (ad *AssetDir) mkdir(path string, exact bool) (err error) {
	pathData := ad.parsePath(path)
	folderName, ok := ad.IsUniqueSu()
	if !ok {
		if len(pathData) == 1 && pathData[0] == "" {
			return sftp.ErrSshFxPermissionDenied
		}
		folderName = pathData[0]
		pathData = pathData[1:]
	}
	su, ok := ad.suMaps[folderName]
	if !ok {
		return errNoAccountUser
	}
	if !su.Actions.EnableUpload() {
		return sftp.ErrSshFxPermissionDenied
	}

	con, realPath := ad.GetSFTPAndRealPath(su, strings.Join(pathData, "/"))
	if con == nil || con.isClosed.Load() {
		return sftp.ErrSshFxConnectionLost
	}
	if !exact {
		for !con.IsOverwriteFile() {
			if exitFile := IsExistPath(con.client, realPath); !exitFile {
				break
			}
			oldPath := realPath
			realPath = fmt.Sprintf("%s_duplicate__%s", realPath,
				strconv.FormatInt(time.Now().Unix(), 10))
			logger.Infof("Change duplicate dir path %s to %s", oldPath, realPath)
		}
	}
	con.IncreaseRef()
	defer con.DecreaseRef()
	if exact {
		if err = con.client.MkdirAll(filepath.Dir(realPath)); err == nil {
			err = con.client.Mkdir(realPath)
		}
	} else {
		err = con.client.MkdirAll(realPath)
	}
	filename := realPath
	isSuccess := false
	operate := model.OperateMkdir
	if err == nil {
		isSuccess = true
	}
	ad.CreateFTPLog(su, operate, filename, isSuccess)
	return
}

func (ad *AssetDir) Open(path string) (*SftpFile, error) {
	return ad.openFile(path, true)
}

func (ad *AssetDir) OpenForChecksum(path string) (*SftpFile, error) {
	return ad.openFile(path, false)
}

func (ad *AssetDir) openFile(path string, audit bool) (*SftpFile, error) {
	pathData := ad.parsePath(path)
	folderName, ok := ad.IsUniqueSu()
	if !ok {
		if len(pathData) == 1 && pathData[0] == "" {
			return nil, sftp.ErrSshFxPermissionDenied
		}
		folderName = pathData[0]
		pathData = pathData[1:]
	}
	su, ok := ad.suMaps[folderName]
	if !ok {
		return nil, errNoAccountUser
	}
	if !su.Actions.EnableDownload() {
		return nil, sftp.ErrSshFxPermissionDenied
	}
	con, realPath := ad.GetSFTPAndRealPath(su, strings.Join(pathData, "/"))
	if con == nil || con.isClosed.Load() {
		return nil, sftp.ErrSshFxConnectionLost
	}
	con.IncreaseRef()
	sf, err := con.client.Open(realPath)
	var info os.FileInfo
	if err == nil && audit && con.fileSizeLimit(false) > 0 {
		info, err = sf.Stat()
		if err == nil {
			err = con.checkFileSize(info.Size(), false)
		}
		if err != nil {
			_ = sf.Close()
		}
	}
	if err != nil {
		if audit {
			ad.CreateFTPLog(su, model.OperateDownload, realPath, false)
		}
		con.DecreaseRef()
		return nil, err
	}
	f := &SftpFile{File: sf, cleanupFunc: con.DecreaseRef, openInfo: info}
	if audit {
		f.FTPLog = ad.createFTPLog(su, model.OperateDownload, realPath, true, f)
	}
	return f, nil
}

func (ad *AssetDir) ReadDir(path string) (res []os.FileInfo, err error) {
	res, currentPath, err := ad.ReadDirWithCurrentPath(path)
	if currentPath != "" {
		ad.CurrentPath = currentPath
	}
	return res, err
}

func (ad *AssetDir) ReadDirWithCurrentPath(path string) (
	res []os.FileInfo,
	currentPath string,
	err error,
) {
	pathData := ad.parsePath(path)
	folderName, ok := ad.IsUniqueSu()
	if !ok && !ad.isFromWebTerminal {
		if len(pathData) == 1 && pathData[0] == "" {
			for accountName := range ad.suMaps {
				res = append(res, NewFakeFile(accountName, true))
			}
			return
		}
		folderName = pathData[0]
		pathData = pathData[1:]
	}
	su, ok := ad.suMaps[folderName]
	if !ok {
		return nil, "", errNoAccountUser
	}

	con, realPath := ad.GetSFTPAndRealPath(su, strings.Join(pathData, "/"))
	if con == nil || con.isClosed.Load() {
		return nil, "", sftp.ErrSshFxConnectionLost
	}
	// The web file manager opens with an empty path: start at the account's
	// home instead of the SFTP root, so sftp_home can stay at "/" and the
	// whole filesystem remains reachable.
	if ad.isFromWebTerminal && path == "" && con.HomeDirPath != "" {
		if _, inRoot := virtualSFTPPath(con.rootDirPath, con.HomeDirPath); inRoot {
			realPath = filepath.Clean(con.HomeDirPath)
		}
	}
	currentPath = realPath
	if ad.isFromWebTerminal {
		var confined bool
		currentPath, confined = virtualSFTPPath(con.rootDirPath, realPath)
		if !confined {
			return nil, "", sftp.ErrSshFxPermissionDenied
		}
	}
	con.IncreaseRef()
	defer con.DecreaseRef()
	res, err = con.client.ReadDir(realPath)
	isRootAccount := con.token.Account.Username == "root"
	// Resolve links for clients such as MobaXterm without serializing one
	// remote round trip per link. Each worker owns one position in the list.
	var links sync.WaitGroup
	limit := make(chan struct{}, 4)
	for i, entry := range res {
		if !ad.ShowHidden && strings.HasPrefix(entry.Name(), ".") {
			res[i] = nil
			continue
		}
		if entry.Mode()&os.ModeSymlink == 0 {
			res[i] = NewSftpFileInfo(entry, isRootAccount, ad.isFromWebTerminal)
			continue
		}
		limit <- struct{}{}
		links.Go(func() {
			defer func() { <-limit }()
			info, statErr := con.client.Stat(filepath.Join(realPath, entry.Name()))
			if statErr != nil {
				logger.Errorf("ReadDir get link info err: %s", statErr)
				res[i] = nil
				return
			}
			res[i] = NewSftpFileInfo(info, isRootAccount, ad.isFromWebTerminal)
		})
	}
	links.Wait()
	fileInfoList := slices.DeleteFunc(res, func(entry os.FileInfo) bool { return entry == nil })
	return fileInfoList, currentPath, err
}

func (ad *AssetDir) ReadLink(path string) (res string, err error) {
	pathData := ad.parsePath(path)
	if len(pathData) == 1 && pathData[0] == "" {
		return "", sftp.ErrSshFxOpUnsupported
	}
	folderName, ok := ad.IsUniqueSu()
	if !ok {
		folderName = pathData[0]
		pathData = pathData[1:]
	}
	su, ok := ad.suMaps[folderName]
	if !ok {
		return "", errNoAccountUser
	}

	con, realPath := ad.GetSFTPAndRealPath(su, strings.Join(pathData, "/"))
	if con == nil || con.isClosed.Load() {
		return "", sftp.ErrSshFxConnectionLost
	}
	con.IncreaseRef()
	defer con.DecreaseRef()
	res, err = con.client.ReadLink(realPath)
	return
}

func (ad *AssetDir) RemoveDirectory(path string) (err error) {
	pathData := ad.parsePath(path)
	folderName, ok := ad.IsUniqueSu()
	if !ok {
		if len(pathData) == 1 && pathData[0] == "" {
			return sftp.ErrSshFxPermissionDenied
		}
		folderName = pathData[0]
		pathData = pathData[1:]
	}
	su, ok := ad.suMaps[folderName]
	if !ok {
		return errNoAccountUser
	}
	if !su.Actions.EnableDelete() {
		return sftp.ErrSshFxPermissionDenied
	}
	con, realPath := ad.GetSFTPAndRealPath(su, strings.Join(pathData, "/"))
	if con == nil || con.isClosed.Load() {
		return sftp.ErrSshFxConnectionLost
	}
	if con.IsRootPath(realPath) {
		logger.Errorf("Diable to remove root setting path %s", realPath)
		return sftp.ErrSshFxPermissionDenied
	}
	con.IncreaseRef()
	defer con.DecreaseRef()
	err = ad.removeDirectoryAll(con.client, realPath)
	filename := realPath
	isSuccess := false
	operate := model.OperateRemoveDir
	if err == nil {
		isSuccess = true
	}
	ad.CreateFTPLog(su, operate, filename, isSuccess)
	return
}

func (ad *AssetDir) Rename(oldNamePath, newNamePath string) (err error) {
	oldPathData := ad.parsePath(oldNamePath)
	newPathData := ad.parsePath(newNamePath)

	folderName, ok := ad.IsUniqueSu()
	if !ok {
		if oldPathData[0] != newPathData[0] {
			return sftp.ErrSshFxNoSuchFile
		}
		folderName = oldPathData[0]
		oldPathData = oldPathData[1:]
		newPathData = newPathData[1:]
	}
	su, ok := ad.suMaps[folderName]
	if !ok {
		return errNoAccountUser
	}
	if !su.Actions.EnableUpload() {
		return sftp.ErrSshFxPermissionDenied
	}
	conn1, oldRealPath := ad.GetSFTPAndRealPath(su, strings.Join(oldPathData, "/"))
	conn2, newRealPath := ad.GetSFTPAndRealPath(su, strings.Join(newPathData, "/"))
	if conn1 != conn2 {
		return sftp.ErrSshFxOpUnsupported
	}
	if conn1 == nil || conn1.isClosed.Load() {
		return sftp.ErrSshFxConnectionLost
	}
	conn1.IncreaseRef()
	defer conn1.DecreaseRef()
	filename := fmt.Sprintf("%s=>%s", oldRealPath, newRealPath)
	operate := model.OperateRename
	if _, statErr := conn1.client.Stat(newRealPath); statErr == nil {
		ad.CreateFTPLog(su, operate, filename, false)
		return fmt.Errorf("file already exists")
	}
	err = conn1.client.Rename(oldRealPath, newRealPath)
	if err != nil {
		ad.CreateFTPLog(su, operate, filename, false)
		return err
	}
	now := time.Now()
	if chtimesErr := conn1.client.Chtimes(newRealPath, now, now); chtimesErr != nil {
		logger.Debugf("Set rename mtime %s failed: %s", newRealPath, chtimesErr)
	}
	if fileInfo, err1 := conn2.client.Stat(newRealPath); err1 == nil && fileInfo.IsDir() {
		operate = model.OperateRenameDir
	}
	ad.CreateFTPLog(su, operate, filename, true)
	return
}

func (ad *AssetDir) resolveUploadPath(path string) (*model.PermAccount, *SftpConn, string, error) {
	pathData := ad.parsePath(path)
	folderName, ok := ad.IsUniqueSu()
	if !ok {
		if len(pathData) == 0 || (len(pathData) == 1 && pathData[0] == "") {
			return nil, nil, "", sftp.ErrSshFxPermissionDenied
		}
		folderName = pathData[0]
		pathData = pathData[1:]
	}
	su, ok := ad.suMaps[folderName]
	if !ok {
		return nil, nil, "", errNoAccountUser
	}
	if !su.Actions.EnableUpload() {
		return nil, nil, "", sftp.ErrSshFxPermissionDenied
	}
	con, realPath := ad.GetSFTPAndRealPath(su, strings.Join(pathData, "/"))
	if con == nil || con.isClosed.Load() {
		return nil, nil, "", sftp.ErrSshFxConnectionLost
	}
	return su, con, realPath, nil
}

func (ad *AssetDir) AtomicReplace(sourcePath, targetPath string) error {
	_, sourceConn, sourceRealPath, err := ad.resolveUploadPath(sourcePath)
	if err != nil {
		return err
	}
	_, targetConn, targetRealPath, err := ad.resolveUploadPath(targetPath)
	if err != nil {
		return err
	}
	if sourceConn != targetConn {
		return sftp.ErrSshFxOpUnsupported
	}

	sourceConn.IncreaseRef()
	defer sourceConn.DecreaseRef()
	if targetInfo, err := sourceConn.client.Stat(targetRealPath); err == nil {
		if err := sourceConn.client.Chmod(sourceRealPath, targetInfo.Mode()); err != nil {
			logger.Warnf("Preserve mode for editor temp file %s failed: %s", sourceRealPath, err)
		}
	}
	if err := sourceConn.client.PosixRename(sourceRealPath, targetRealPath); err == nil {
		return nil
	}

	if _, err := sourceConn.client.Stat(targetRealPath); os.IsNotExist(err) {
		return sourceConn.client.Rename(sourceRealPath, targetRealPath)
	} else if err != nil {
		return err
	}

	backupPath := filepath.Join(filepath.Dir(targetRealPath), fmt.Sprintf(".jumpserver-backup-%s.tmp", com.UUID()))
	if err := sourceConn.client.Rename(targetRealPath, backupPath); err != nil {
		return err
	}
	if err := sourceConn.client.Rename(sourceRealPath, targetRealPath); err != nil {
		if restoreErr := sourceConn.client.Rename(backupPath, targetRealPath); restoreErr != nil {
			return fmt.Errorf("replace failed: %w; restore failed: %v", err, restoreErr)
		}
		return err
	}
	if err := sourceConn.client.Remove(backupPath); err != nil {
		logger.Warnf("Remove editor backup file %s failed: %s", backupPath, err)
	}
	return nil
}

func (ad *AssetDir) AtomicCreate(sourcePath, targetPath string) (*model.FTPLog, error) {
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
	if _, err = sourceConn.client.Stat(targetRealPath); err == nil {
		err = os.ErrExist
	} else if os.IsNotExist(err) {
		err = sourceConn.client.Rename(sourceRealPath, targetRealPath)
	}
	return ad.CreateFTPLog(su, "create", targetRealPath, err == nil), err
}

func (ad *AssetDir) DiscardUploadTemp(path string) error {
	_, con, realPath, err := ad.resolveUploadPath(path)
	if err != nil {
		return err
	}
	con.IncreaseRef()
	defer con.DecreaseRef()
	return con.client.Remove(realPath)
}

func (ad *AssetDir) Remove(path string) (err error) {
	pathData := ad.parsePath(path)
	folderName, ok := ad.IsUniqueSu()
	if !ok {
		if len(pathData) == 1 && pathData[0] == "" {
			return sftp.ErrSshFxPermissionDenied
		}
		folderName = pathData[0]
		pathData = pathData[1:]
	}
	su, ok := ad.suMaps[folderName]
	if !ok {
		return errNoAccountUser
	}
	if !su.Actions.EnableDelete() {
		return sftp.ErrSshFxPermissionDenied
	}
	con, realPath := ad.GetSFTPAndRealPath(su, strings.Join(pathData, "/"))
	if con == nil || con.isClosed.Load() {
		return sftp.ErrSshFxConnectionLost
	}
	con.IncreaseRef()
	defer con.DecreaseRef()
	err = con.client.Remove(realPath)
	filename := realPath
	isSuccess := false
	operate := model.OperateDelete
	if err == nil {
		isSuccess = true
	}
	ad.CreateFTPLog(su, operate, filename, isSuccess)
	return
}

func (ad *AssetDir) Stat(path string) (res os.FileInfo, err error) {
	pathData := ad.parsePath(path)
	if len(pathData) == 1 && pathData[0] == "" {
		return ad, nil
	}
	folderName, ok := ad.IsUniqueSu()
	if !ok {
		folderName = pathData[0]
		pathData = pathData[1:]
	}
	su, ok := ad.suMaps[folderName]
	if !ok {
		return nil, errNoAccountUser
	}
	con, realPath := ad.GetSFTPAndRealPath(su, strings.Join(pathData, "/"))
	if con == nil || con.isClosed.Load() {
		return nil, sftp.ErrSshFxConnectionLost
	}
	con.IncreaseRef()
	defer con.DecreaseRef()
	res, err = con.client.Stat(realPath)
	isRootAccount := con.token.Account.Username == "root"
	return NewSftpFileInfo(res, isRootAccount, ad.isFromWebTerminal), err
}

func (ad *AssetDir) Lstat(path string) (res os.FileInfo, err error) {
	pathData := ad.parsePath(path)
	if len(pathData) == 1 && pathData[0] == "" {
		return ad, nil
	}
	folderName, ok := ad.IsUniqueSu()
	if !ok {
		folderName = pathData[0]
		pathData = pathData[1:]
	}
	su, ok := ad.suMaps[folderName]
	if !ok {
		return nil, errNoAccountUser
	}
	con, realPath := ad.GetSFTPAndRealPath(su, strings.Join(pathData, "/"))
	if con == nil || con.isClosed.Load() {
		return nil, sftp.ErrSshFxConnectionLost
	}
	con.IncreaseRef()
	defer con.DecreaseRef()
	res, err = con.client.Lstat(realPath)
	isRootAccount := con.token.Account.Username == "root"
	return NewSftpFileInfo(res, isRootAccount, ad.isFromWebTerminal), err
}

func (ad *AssetDir) Symlink(oldNamePath, newNamePath string) (err error) {
	oldPathData := ad.parsePath(oldNamePath)
	newPathData := ad.parsePath(newNamePath)

	folderName, ok := ad.IsUniqueSu()
	if !ok {
		if oldPathData[0] != newPathData[0] {
			return errNoAccountUser
		}
		folderName = oldPathData[0]
		oldPathData = oldPathData[1:]
		newPathData = newPathData[1:]
	}
	su, ok := ad.suMaps[folderName]
	if !ok {
		return errNoAccountUser
	}
	if !su.Actions.EnableUpload() {
		return sftp.ErrSshFxPermissionDenied
	}
	conn1, oldRealPath := ad.GetSFTPAndRealPath(su, strings.Join(oldPathData, "/"))
	conn2, newRealPath := ad.GetSFTPAndRealPath(su, strings.Join(newPathData, "/"))
	if conn1 != conn2 {
		return sftp.ErrSshFxOpUnsupported
	}
	conn1.IncreaseRef()
	defer conn1.DecreaseRef()
	err = conn1.client.Symlink(oldRealPath, newRealPath)
	filename := fmt.Sprintf("%s=>%s", oldRealPath, newRealPath)
	isSuccess := false
	operate := model.OperateSymlink
	if err == nil {
		isSuccess = true
	}
	ad.CreateFTPLog(su, operate, filename, isSuccess)
	return
}

func (ad *AssetDir) removeDirectoryAll(conn *sftp.Client, path string) error {
	var err error
	var files []os.FileInfo
	files, err = conn.ReadDir(path)
	if err != nil {
		return err
	}
	for _, item := range files {
		realPath := filepath.Join(path, item.Name())

		if item.IsDir() {
			err = ad.removeDirectoryAll(conn, realPath)
			if err != nil {
				return err
			}
			continue
		}
		err = conn.Remove(realPath)
		if err != nil {
			return err
		}
	}
	return conn.RemoveDirectory(path)
}

func (ad *AssetDir) checkExpired() {
	ad.sftpSessions.Range(func(key, value interface{}) bool {
		if value == nil {
			return true
		}
		conn := value.(*SftpSession)
		if conn.isClosed.Load() {
			return true
		}
		if conn.client == nil {
			return true
		}
		if conn.IsExpired() {
			conn.CloseWithReason(model.ReasonErrIdleDisconnect)
			logger.Infof("SFTP session %s idle timeout closed", conn.sess.ID)
		}
		return true
	})
}

func (ad *AssetDir) GetRealPath(sftpSess *SftpSession, path string) string {
	root := filepath.Clean(sftpSess.rootDirPath)
	cleanPath := filepath.Clean("/" + path)
	realPath := filepath.Join(root, strings.TrimPrefix(cleanPath, "/"))
	return realPath
}

func virtualSFTPPath(root, realPath string) (string, bool) {
	if strings.IndexByte(realPath, 0) >= 0 {
		return "", false
	}
	root = filepath.Clean(root)
	realPath = filepath.Clean(realPath)
	if !filepath.IsAbs(root) || !filepath.IsAbs(realPath) || !isSubPath(root, realPath) {
		return "", false
	}
	relative, err := filepath.Rel(root, realPath)
	if err != nil {
		return "", false
	}
	if relative == "." {
		return "/", true
	}
	return "/" + filepath.ToSlash(relative), true
}

func isSubPath(base, target string) bool {
	base = filepath.Clean(base)
	target = filepath.Clean(target)
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel == "." ||
		(rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func agentToolPathWithinRoot(root, path string) bool {
	if strings.IndexByte(path, 0) >= 0 {
		return false
	}
	root = filepath.Clean(root)
	if !filepath.IsAbs(root) {
		return false
	}
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	return isSubPath(root, path)
}

func canonicalAgentToolPathWithinRoot(
	root, target string,
	realPath func(string) (string, error),
) (string, bool, error) {
	configuredRoot := filepath.Clean(root)
	if !filepath.IsAbs(configuredRoot) {
		return "", false, fmt.Errorf("configured SFTP root is not absolute")
	}
	canonicalRoot, err := realPath(configuredRoot)
	if err != nil {
		return "", false, err
	}
	canonicalRoot = filepath.Clean(canonicalRoot)
	if !filepath.IsAbs(canonicalRoot) {
		return "", false, fmt.Errorf("SFTP canonical root is not absolute")
	}
	if canonicalRoot != configuredRoot {
		return "", false, nil
	}

	probe := filepath.Clean(target)
	missing := make([]string, 0, 2)
	for {
		canonicalTarget, resolveErr := realPath(probe)
		if resolveErr == nil {
			canonicalTarget = filepath.Clean(canonicalTarget)
			if !filepath.IsAbs(canonicalTarget) {
				return "", false, fmt.Errorf("SFTP canonical path is not absolute")
			}
			for i := len(missing) - 1; i >= 0; i-- {
				canonicalTarget = filepath.Join(canonicalTarget, missing[i])
			}
			return canonicalTarget, isSubPath(canonicalRoot, canonicalTarget), nil
		}
		if !os.IsNotExist(resolveErr) {
			return "", false, resolveErr
		}
		if probe == filepath.Clean(root) {
			return "", false, resolveErr
		}
		parent := filepath.Dir(probe)
		if parent == probe || !isSubPath(filepath.Clean(root), parent) {
			return "", false, resolveErr
		}
		missing = append(missing, filepath.Base(probe))
		probe = parent
	}
}

// ValidateAgentToolConfinement verifies that Koko's virtual root maps to the
// canonical root fixed when this SFTP connection was created. Each tool call
// repeats the canonical-path check before accessing the mapped path.
func (ad *AssetDir) ValidateAgentToolConfinement() error {
	if !ad.isFromWebTerminal {
		return sftp.ErrSshFxPermissionDenied
	}
	folderName, ok := ad.IsUniqueSu()
	if !ok {
		return errNoAccountUser
	}
	su, ok := ad.suMaps[folderName]
	if !ok {
		return errNoAccountUser
	}
	con, mappedRoot := ad.GetSFTPAndRealPath(su, "/")
	if con == nil || con.isClosed.Load() {
		return sftp.ErrSshFxConnectionLost
	}
	con.IncreaseRef()
	defer con.DecreaseRef()
	canonicalRoot, err := con.client.RealPath(mappedRoot)
	if err != nil {
		return fmt.Errorf("canonicalize configured SFTP root: %w", err)
	}
	if !agentToolVirtualRootIsConfined(con.rootDirPath, mappedRoot, canonicalRoot) {
		return fmt.Errorf(
			"virtual root does not map to the configured SFTP root: %w",
			sftp.ErrSshFxOpUnsupported,
		)
	}
	return nil
}

func agentToolVirtualRootIsConfined(configuredRoot, mappedRoot, canonicalRoot string) bool {
	return filepath.IsAbs(configuredRoot) && filepath.IsAbs(mappedRoot) &&
		filepath.IsAbs(canonicalRoot) &&
		filepath.Clean(configuredRoot) == filepath.Clean(mappedRoot) &&
		filepath.Clean(configuredRoot) == filepath.Clean(canonicalRoot)
}

func (ad *AssetDir) ResolveAgentToolPath(path string) (string, error) {
	if !ad.isFromWebTerminal {
		return "", sftp.ErrSshFxPermissionDenied
	}
	folderName, ok := ad.IsUniqueSu()
	if !ok {
		return "", errNoAccountUser
	}
	su, ok := ad.suMaps[folderName]
	if !ok {
		return "", errNoAccountUser
	}
	con, _ := ad.GetSFTPAndRealPath(su, "")
	if con == nil || con.isClosed.Load() {
		return "", sftp.ErrSshFxConnectionLost
	}
	con.IncreaseRef()
	defer con.DecreaseRef()
	targetCon, realPath := ad.GetSFTPAndRealPath(su, path)
	if targetCon != con {
		return "", sftp.ErrSshFxConnectionLost
	}
	if !agentToolPathWithinRoot(con.rootDirPath, realPath) {
		return "", fmt.Errorf("mapped file path is outside the configured SFTP root: %w", sftp.ErrSshFxPermissionDenied)
	}
	canonicalPath, withinRoot, err := canonicalAgentToolPathWithinRoot(
		con.rootDirPath, realPath, con.client.RealPath,
	)
	if err != nil {
		return "", fmt.Errorf("canonicalize file tool path: %w", err)
	}
	if !withinRoot {
		return "", fmt.Errorf("file path resolves outside the configured SFTP root: %w", sftp.ErrSshFxPermissionDenied)
	}
	virtualPath, confined := virtualSFTPPath(con.rootDirPath, canonicalPath)
	if !confined {
		return "", fmt.Errorf("canonical file path is outside the configured SFTP root: %w", sftp.ErrSshFxPermissionDenied)
	}
	return virtualPath, nil
}

func (ad *AssetDir) GetSFTPAndRealPath(su *model.PermAccount, path string) (conn *SftpConn, realPath string) {
	ad.mu.Lock()
	defer ad.mu.Unlock()
	if ad.terminated {
		return nil, ""
	}
	key := su.String()
	if val, ok := ad.sftpSessions.Load(key); ok {
		sftpSess := val.(*SftpSession)
		if sftpSess.isClosed.Load() {
			ad.terminated = true
			return nil, ""
		}
		realPath = ad.GetRealPath(sftpSess, path)
		return sftpSess.SftpConn, realPath
	}

	sftpSession, err := ad.createSftpSession(su)
	if err != nil {
		logger.Errorf("Create sftp session err: %s", err.Error())
		return nil, ""
	}
	ad.sftpSessions.Store(key, sftpSession)

	realPath = ad.GetRealPath(sftpSession, path)
	return sftpSession.SftpConn, realPath
}

func (ad *AssetDir) createSftpSession(su *model.PermAccount) (sftpSess *SftpSession, err error) {
	conn, err := ad.GetSftpClient(su)
	if err != nil {
		return nil, err
	}
	reqSession := conn.token.CreateSession(ad.opts.RemoteAddr, ad.opts.fromType, model.SFTPType)
	// The WebTerminal SSH protocol token was reused by the web folder, so we now force the protocol to SFTP.
	reqSession.Protocol = model.ProtocolSFTP
	respSession, err1 := ad.jmsService.CreateSession(reqSession)
	if err1 != nil {
		conn.Close()
		logger.Errorf("Create sftp Session err: %s", err1.Error())
		return nil, err1
	}
	respSession.TokenId = conn.token.Id
	sftpSession := &SftpSession{SftpConn: conn, sess: &respSession, jmsService: ad.jmsService, onClosed: func() {
		ad.mu.Lock()
		ad.terminated = true
		ad.mu.Unlock()
		if ad.onSessionClosed != nil {
			ad.onSessionClosed()
		}
	}}
	terminalFunc := func(task *model.TerminalTask) error {
		switch task.Name {
		case model.TaskKillSession:
			sftpSession.CloseWithReason(model.ReasonErrAdminTerminate)
			return nil
		case model.TaskPermExpired:
			sftpSession.CloseWithReason(model.ReasonErrPermissionExpired)
			return nil
		case model.TaskPermValid:
			return nil
		}
		return fmt.Errorf("sftp session not support task: %s", task.Name)
	}
	traceSession := session.NewSession(&respSession, terminalFunc)
	session.AddSession(traceSession)
	ad.recordSessionLifecycle(traceSession.ID, model.AssetConnectSuccess, "")

	go func() {
		_ = conn.client.Wait()
		sftpSession.Close()
		logger.Infof("SFTP session %s closed", sftpSession.sess.ID)
	}()
	return sftpSession, nil
}

func (ad *AssetDir) IsUniqueSu() (folderName string, ok bool) {
	sus := ad.getSubFolderNames()
	if len(sus) == 1 {
		return sus[0], true
	}
	return
}

func (ad *AssetDir) getSubFolderNames() []string {
	sus := make([]string, 0, len(ad.suMaps))
	for folderName := range ad.suMaps {
		sus = append(sus, folderName)
	}
	return sus
}

func (ad *AssetDir) GetSftpClient(su *model.PermAccount) (conn *SftpConn, err error) {
	connectToken, err2 := ad.createConnectToken(su)
	if err2 != nil {
		return nil, fmt.Errorf("get connect token account err: %s", err2)
	}
	return ad.getNewSftpConn(&connectToken, su)
}

func (ad *AssetDir) createConnectToken(su *model.PermAccount) (model.ConnectToken, error) {
	if ad.opts.token != nil {
		return *ad.opts.token, nil
	}
	req := service.SuperConnectTokenReq{
		UserId:        ad.user.ID,
		AssetId:       ad.opts.ID,
		Account:       su.Alias,
		Protocol:      model.ProtocolSFTP,
		ConnectMethod: model.ProtocolSFTP,
		RemoteAddr:    ad.opts.RemoteAddr,
	}
	// sftp 不支持 ACL 复核的资产，需要从 web terminal 中登录
	tokenInfo, err := ad.jmsService.CreateSuperConnectToken(&req)
	if err != nil {
		msg := err.Error()
		if tokenInfo.Detail != "" {
			msg = tokenInfo.Detail
		}
		logger.Errorf("Create super connect token failed: %s", msg)
		return model.ConnectToken{}, fmt.Errorf("create super connect token failed: %s", msg)
	}
	return sshcert.GetConnectTokenInfo(ad.jmsService, tokenInfo.ID, true)
}

func (ad *AssetDir) getNewSftpConn(connectToken *model.ConnectToken,
	su *model.PermAccount) (conn *SftpConn, err error) {
	if ad.detailAsset == nil {
		return nil, errNoSelectAsset
	}
	sshClient := ad.terminalSSHClient
	if sshClient == nil {
		sshClient, err = NewSSHClientWithTokenContext(ad.connectContext, connectToken, config.GlobalConfig.SSHTimeout)
		if err != nil {
			return nil, err
		}
		if ad.connectContext != nil {
			stop := context.AfterFunc(ad.connectContext, func() { _ = sshClient.Close() })
			defer stop()
		}
	} else if err := ad.connectContext.Err(); err != nil {
		return nil, err
	}
	sess, err := sshClient.AcquireSession()
	if err != nil {
		if ad.terminalSSHClient == nil {
			_ = sshClient.Close()
		}
		return nil, err
	}
	fileConn := &SftpConn{sshClient: sshClient, sshSession: sess}
	if ad.terminalSSHClient != nil {
		fileConn.stopTerminalClose = context.AfterFunc(ad.connectContext, func() { _ = sess.Close() })
	}
	defer func() {
		if err != nil {
			fileConn.Close()
		}
	}()
	sftpClient, err := NewSftpConn(sess)
	if err != nil {
		return nil, err
	}
	fileConn.client = sftpClient
	homeDirPath, err := sftpClient.Getwd()
	if err != nil {
		return nil, err
	}
	logger.Infof("SSH client %s start sftp client session success terminal_ssh_reused=%t", sshClient, sshClient == ad.terminalSSHClient)

	platform := connectToken.Platform
	sftpRoot := platform.Protocols.GetSftpPath(model.ProtocolSFTP)
	accountUsername := su.Username
	username := ad.user.Username
	switch strings.ToLower(sftpRoot) {
	case "home", "~", "":
		sftpRoot = homeDirPath
	default:
		//  ${ACCOUNT} 连接的账号用户名, ${USER} 当前用户用户名, ${HOME} 当前家目录
		homeDir := homeDirPath
		sftpRoot = strings.ReplaceAll(sftpRoot, "${ACCOUNT}", accountUsername)
		sftpRoot = strings.ReplaceAll(sftpRoot, "${USER}", username)
		sftpRoot = strings.ReplaceAll(sftpRoot, "${HOME}", homeDir)
		if strings.Index(sftpRoot, "/") != 0 {
			sftpRoot = fmt.Sprintf("/%s", sftpRoot)
		}
	}
	canonicalRoot, err := sftpClient.RealPath(sftpRoot)
	if err != nil || !filepath.IsAbs(canonicalRoot) {
		if err == nil {
			err = fmt.Errorf("SFTP canonical root is not absolute")
		}
		logger.Errorf("SSH client sftp (%s) resolve root %s failed: %s", sshClient, sftpRoot, err)
		return nil, err
	}
	fileConn.permAccount = su
	fileConn.rootDirPath = filepath.Clean(canonicalRoot)
	fileConn.HomeDirPath = homeDirPath
	fileConn.token = connectToken
	fileConn.maxIdleTime = time.Duration(ad.opts.terminalCfg.MaxIdleTime) * time.Minute
	return fileConn, nil
}

func NewSSHClientWithToken(connectToken *model.ConnectToken, timeout int) (*SSHClient, error) {
	return newSSHClientWithToken(connectToken, timeout, nil)
}

func NewSSHClientWithTokenContext(ctx context.Context, connectToken *model.ConnectToken, timeout int, opts ...SSHClientOption) (*SSHClient, error) {
	var contextOption SSHClientOption
	if ctx != nil {
		contextOption = SSHClientContext(ctx)
	}
	return newSSHClientWithToken(connectToken, timeout, contextOption, opts...)
}

func newSSHClientWithToken(connectToken *model.ConnectToken, timeout int, contextOption SSHClientOption, opts ...SSHClientOption) (*SSHClient, error) {
	defer connectToken.ClearSSHCertificateCredential()
	asset := connectToken.Asset
	account := connectToken.Account
	username := account.Username
	protocol := connectToken.Protocol

	sshAuthOpts := make([]SSHClientOption, 0, 6)
	if contextOption != nil {
		sshAuthOpts = append(sshAuthOpts, contextOption)
	}
	sshAuthOpts = append(sshAuthOpts, SSHClientUsername(username))
	sshAuthOpts = append(sshAuthOpts, SSHClientHost(asset.Address))
	sshAuthOpts = append(sshAuthOpts, SSHClientPort(asset.ProtocolPort(protocol)))
	sshAuthOpts = append(sshAuthOpts, SSHClientTimeout(timeout))
	if account.IsSSHKey() {
		if signer, err1 := gossh.ParsePrivateKey([]byte(account.Secret)); err1 == nil {
			sshAuthOpts = append(sshAuthOpts, SSHClientPrivateAuth(signer))
		} else {
			if contextOption != nil {
				return nil, fmt.Errorf("invalid SSH private key: %w", err1)
			}
			logger.Errorf("ssh private key parse failed: %s", err1)
		}
	} else if account.IsSSHCertificate() {
		signer, err := sshcert.NewSigner(account.GetBaseAccount())
		if err != nil {
			return nil, err
		}
		sshAuthOpts = append(sshAuthOpts, SSHClientPrivateAuth(signer))
	} else {
		sshAuthOpts = append(sshAuthOpts, SSHClientPassword(account.Secret))
	}

	if connectToken.Gateway != nil {
		gateway := connectToken.Gateway
		proxyArgs := make([]SSHClientOptions, 0, 1)
		loginAccount := gateway.Account
		port := gateway.Protocols.GetProtocolPort(model.ProtocolSSH)
		proxyArg := SSHClientOptions{
			Host:     gateway.Address,
			Port:     strconv.Itoa(port),
			Username: loginAccount.Username,
			Timeout:  timeout,
		}
		if loginAccount.IsSSHKey() {
			proxyArg.PrivateKey = loginAccount.Secret
		} else {
			proxyArg.Password = loginAccount.Secret
		}
		proxyArgs = append(proxyArgs, proxyArg)
		sshAuthOpts = append(sshAuthOpts, SSHClientProxyClient(proxyArgs...))
	}
	return NewSSHClient(append(sshAuthOpts, opts...)...)
}

func (ad *AssetDir) parsePath(path string) []string {
	if ad.isFromWebTerminal {
		return []string{path}
	}
	path = strings.TrimPrefix(path, "/")
	return strings.Split(path, "/")
}

func (ad *AssetDir) close() {
	// Session creation uses the same mutex. Mark the asset closed before taking
	// the snapshot so an empty or concurrently initialized asset cannot reopen.
	ad.mu.Lock()
	ad.terminated = true
	var sessions []*SftpSession
	ad.sftpSessions.Range(func(key, value interface{}) bool {
		if conn, ok := value.(*SftpSession); ok {
			sessions = append(sessions, conn)
		}
		return true
	})
	ad.mu.Unlock()
	// Session close callbacks acquire ad.mu.
	for _, conn := range sessions {
		conn.Close()
	}
}

// Saturated writers fall back to synchronous reporting instead of queuing.
var ftpLogSlots = make(chan struct{}, 8)

func (ad *AssetDir) CreateFTPLog(su *model.PermAccount, operate, filename string, isSuccess bool) *model.FTPLog {
	return ad.createFTPLog(su, operate, filename, isSuccess, nil)
}

func (ad *AssetDir) createFTPLog(su *model.PermAccount, operate, filename string, isSuccess bool, file *SftpFile) *model.FTPLog {
	sessionId := ""
	if val, ok := ad.sftpSessions.Load(su.String()); ok {
		traceSession := val.(*SftpSession)
		sessionId = traceSession.sess.ID
	} else {
		logger.Errorf("Not found sftp session for asset %s account %s",
			ad.detailAsset.String(), su.String())
	}

	data := model.FTPLog{
		ID:         com.UUID(),
		User:       ad.user.String(),
		Asset:      ad.detailAsset.String(),
		OrgID:      ad.detailAsset.OrgID,
		Account:    su.String(),
		RemoteAddr: ad.opts.RemoteAddr,
		Operate:    operate,
		Path:       filename,
		DateStart:  common.NewNowUTCTime(),
		IsSuccess:  isSuccess,
		Session:    sessionId,
	}
	report := func(log model.FTPLog) {
		if err := session.ReportFTPLog(ad.jmsService, log); err != nil {
			logger.Errorf("Create ftp log err: %s", err)
		}
	}
	// Overlap the commit with native file I/O. Close waits for it before
	// acknowledging the transfer and publishing the recording.
	if file != nil && ad.opts.fromType == model.LoginFromSSH {
		select {
		case ftpLogSlots <- struct{}{}:
			done := make(chan struct{})
			file.logDone = done
			go func(log model.FTPLog) {
				report(log)
				<-ftpLogSlots
				close(done)
			}(data)
			return &data
		default:
		}
	}
	report(data)
	return &data
}

func (ad *AssetDir) recordSessionLifecycle(sid string, event model.LifecycleEvent, reason string) {
	logObj := model.SessionLifecycleLog{Reason: reason}
	if err := ad.jmsService.RecordSessionLifecycleLog(sid, event, logObj); err != nil {
		logger.Errorf("Update session %s lifecycle %s failed: %s", sid, event, err)
	}
}

func IsExistPath(client *sftp.Client, path string) bool {
	_, err := client.Stat(path)
	return err == nil
}

func NewSftpFileInfo(info os.FileInfo, isRoot, isFromWebTerminal bool) os.FileInfo {
	if !isRoot {
		return info
	}
	return &SftpFileInfo{info: info, isRoot: isRoot, isFromWebTerminal: isFromWebTerminal}
}

type SftpFileInfo struct {
	info              os.FileInfo
	isRoot            bool
	isFromWebTerminal bool
}

func (ad *SftpFileInfo) Name() string {
	return ad.info.Name()
}

func (ad *SftpFileInfo) Size() int64 {
	return ad.info.Size()
}

/*
	特殊处理：
		如果是 root 账号，获取的目录信息，手动修改其文件权限可读写,
		允许其在 web sftp 可以上传文件
*/

func (ad *SftpFileInfo) Mode() os.FileMode {
	if ad.isRoot && ad.info.IsDir() {
		return ad.info.Mode() | os.ModePerm
	}
	return ad.info.Mode()
}

func (ad *SftpFileInfo) ModTime() time.Time {
	return ad.info.ModTime()
}

func (ad *SftpFileInfo) IsDir() bool { return ad.info.IsDir() }

func (ad *SftpFileInfo) Sys() interface{} {
	return ad.info.Sys()
}
