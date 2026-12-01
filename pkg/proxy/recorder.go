package proxy

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	storage "github.com/jumpserver/koko/pkg/proxy/recorderstorage"

	"github.com/jumpserver-dev/sdk-go/model"
	"github.com/jumpserver-dev/sdk-go/service"
	"github.com/jumpserver/koko/pkg/asciinema"
	"github.com/jumpserver/koko/pkg/common"
	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/logger"
)

type CommandRecorder struct {
	sessionID string
	storage   CommandStorage

	queue  chan *model.Command
	closed chan struct{}

	jmsService     *service.JMService
	nativeDatabase bool
}

func (c *CommandRecorder) Record(command *model.Command) {
	c.queue <- command
}

func (c *CommandRecorder) End() {
	select {
	case <-c.closed:
		return
	default:
	}
	close(c.closed)
}

func canNotifyCommand(command *model.Command) bool {
	validID := func(id string) bool { return len(id) == 36 && common.ValidUUIDString(id) }
	return command.RiskLevel >= model.WarningLevel && command.RiskLevel < model.ReviewAccept &&
		validID(command.CmdFilterAclId) && validID(command.CmdGroupId) && validID(command.SessionID)
}

func (c *CommandRecorder) sendDatabaseAlerts(batches <-chan []*model.Command) {
	const attempts = 3
	for batch := range batches {
		for attempt := 1; attempt <= attempts; attempt++ {
			if c.jmsService.NotifyCommand(batch) == nil {
				break
			}
			if attempt == attempts {
				logger.Errorf("Session %s: dropping %d unconfirmed database command alerts after %d attempts", c.sessionID, len(batch), attempt)
				break
			}
			logger.Warnf("Session %s: database command alert attempt %d failed, retrying %d alerts", c.sessionID, attempt, len(batch))
			time.Sleep(time.Duration(attempt) * time.Second)
		}
	}
}

func (c *CommandRecorder) record() {
	logger.Infof("Session %s: Command recorder start", c.sessionID)
	defer logger.Infof("Session %s: Command recorder close", c.sessionID)
	cmdList := make([]*model.Command, 0, 10)
	notificationList := make([]*model.Command, 0, 10)
	var receipts *storage.CommandReceiptStorage
	var alerts chan []*model.Command
	if c.nativeDatabase {
		if c.storage.TypeName() == "server" {
			receipts = storage.NewCommandReceiptStorage(c.jmsService)
		}
		// Keep at most two waiting batches behind one in flight. An alert outage
		// must not stall command storage or create a worker for every batch.
		alerts = make(chan []*model.Command, 2)
		var worker sync.WaitGroup
		worker.Go(func() { c.sendDatabaseAlerts(alerts) })
		defer func() {
			close(alerts)
			worker.Wait()
		}()
	}
	var events []storage.CommandEvent
	appendCommand := func(command *model.Command) {
		cmdList = append(cmdList, command)
		if receipts != nil {
			events = append(events, storage.CommandEvent{Command: command, ID: common.UUID()})
		}
		if canNotifyCommand(command) {
			notificationList = append(notificationList, command)
			logger.Debugf("Session %s: command notify %d", c.sessionID, command.RiskLevel)
		}
	}
	maxRetry := 0
	tick := time.NewTicker(time.Second * 10)
	defer tick.Stop()
	for {
		select {
		case <-c.closed:
			// End may race with the worker receiving the final queued commands.
			// Drain them before deciding that the recording is complete.
			for len(c.queue) > 0 {
				appendCommand(<-c.queue)
			}
			if len(cmdList) == 0 {
				return
			}
		case p, ok := <-c.queue:
			if !ok {
				return
			}
			appendCommand(p)
			if len(cmdList) < 5 {
				continue
			}
		case <-tick.C:
			if len(cmdList) == 0 {
				continue
			}
		}
		if len(notificationList) > 0 && alerts != nil {
			select {
			case alerts <- notificationList:
			default:
				logger.Errorf("Session %s: database command alert queue full, dropping %d alerts", c.sessionID, len(notificationList))
			}
			notificationList = nil
		} else if len(notificationList) > 0 {
			if err := c.jmsService.NotifyCommand(notificationList); err == nil {
				logger.Debugf("Session %s: %d command notify success", c.sessionID, len(notificationList))
				notificationList = notificationList[:0]
			} else {
				logger.Errorf("Session %s: command notify err: %s", c.sessionID, err)
			}
		}
		var err error
		if receipts != nil {
			err = receipts.Save(events)
		} else {
			err = c.storage.BulkSave(cmdList)
			if err != nil && c.storage.TypeName() != "server" {
				logger.Warnf("Session %s: Switch default command storage save.", c.sessionID)
				err = c.jmsService.PushSessionCommand(cmdList)
			}
		}
		if err == nil {
			cmdList = cmdList[:0]
			events = events[:0]
			maxRetry = 0
			continue
		}
		if err != nil {
			logger.Errorf("Session %s: command bulk save err: %s", c.sessionID, err)
		}

		if maxRetry > 5 {
			cmdList = cmdList[1:]
			if receipts != nil {
				events = events[1:]
			}
		}
		maxRetry++
	}
}

/*
old file format: sessionId.replay.gz
new file format: sessionId.cast.replay.gz "application/x-asciicast"
*/

const (
	dateTimeFormat = "2006-01-02"

	replayFilenameSuffix   = ".cast"
	replayGzFilenameSuffix = ".gz"
)

func NewReplayRecord(sid string, jmsService *service.JMService,
	storage ReplayStorage, info *ReplyInfo) (*ReplyRecorder, error) {
	recorder := &ReplyRecorder{
		SessionID:  sid,
		jmsService: jmsService,
		storage:    storage,
		info:       info,
	}

	if recorder.isNullStorage() {
		return recorder, nil
	}
	today := info.TimeStamp.UTC().Format(dateTimeFormat)
	replayRootDir := config.GetConf().ReplayFolderPath
	sessionReplayDirPath := filepath.Join(replayRootDir, today)
	err := common.EnsureDirExist(sessionReplayDirPath)
	if err != nil {
		logger.Errorf("Create dir %s error: %s\n", sessionReplayDirPath, err)
		recorder.err = err
		return recorder, err
	}
	filename := sid + replayFilenameSuffix
	gzFilename := filename + replayGzFilenameSuffix
	absFilePath := filepath.Join(sessionReplayDirPath, filename)
	absGZFilePath := filepath.Join(sessionReplayDirPath, gzFilename)
	storageTargetName := strings.Join([]string{today, gzFilename}, "/")
	recorder.absGzipFilePath = absGZFilePath
	recorder.absFilePath = absFilePath
	recorder.Target = storageTargetName
	fd, err := os.Create(recorder.absFilePath)
	if err != nil {
		logger.Errorf("Create replay file %s error: %s\n", recorder.absFilePath, err)
		reason := model.SessionReplayErrCreatedFailed
		if _, err1 := jmsService.SessionReplayFailed(sid, reason); err1 != nil {
			logger.Errorf("Session[%s] update replay status %s failed: %s", sid, reason, err1)
		}
		recorder.err = err
		return recorder, err
	}
	logger.Infof("Create replay file %s", recorder.absFilePath)
	recorder.file = fd

	options := make([]asciinema.Option, 0, 3)
	options = append(options, asciinema.WithHeight(info.Height))
	options = append(options, asciinema.WithWidth(info.Width))
	options = append(options, asciinema.WithTimestamp(info.TimeStamp))
	recorder.Writer = asciinema.NewWriter(newReplayWriter(recorder.file, sid), options...)
	return recorder, nil
}

type ReplyRecorder struct {
	SessionID  string
	jmsService *service.JMService
	storage    ReplayStorage
	info       *ReplyInfo

	absFilePath     string
	absGzipFilePath string
	Target          string
	Writer          *asciinema.Writer
	err             error

	file *os.File
	once sync.Once
}

func (r *ReplyRecorder) isNullStorage() bool {
	return r.storage.TypeName() == "null" || r.err != nil
}

func (r *ReplyRecorder) Record(p []byte) {
	if r.isNullStorage() {
		return
	}
	if len(p) > 0 {
		r.once.Do(func() {
			if err := r.Writer.WriteHeader(); err != nil {
				logger.Errorf("Session %s write replay header failed: %s", r.SessionID, err)
			}
		})
		if err := r.Writer.WriteRow(p); err != nil {
			logger.Errorf("Session %s write replay row failed: %s", r.SessionID, err)
		}
	}
}

func (r *ReplyRecorder) End() {
	if r.isNullStorage() {
		r.recordLifecycleLog(model.ReplayUploadFailure, string(model.ReasonErrNullStorage))
		return
	}
	_ = r.file.Close()
	go r.uploadReplay()
}

func (r *ReplyRecorder) uploadReplay() {
	logger.Infof("Session %s: Replay recorder is uploading", r.SessionID)
	if !common.FileExists(r.absFilePath) {
		logger.Info("Replay file not found, passed: ", r.absFilePath)
		return
	}
	if stat, err := os.Stat(r.absFilePath); err == nil && stat.Size() == 0 {
		logger.Info("Replay file is empty, removed: ", r.absFilePath)
		_ = os.Remove(r.absFilePath)
		return
	}
	if !common.FileExists(r.absGzipFilePath) {
		logger.Debug("Compress replay file: ", r.absFilePath)
		_ = common.GzipCompressFile(r.absFilePath, r.absGzipFilePath)
		_ = os.Remove(r.absFilePath)
	}
	r.UploadGzipFile(3)

}

func (r *ReplyRecorder) UploadGzipFile(maxRetry int) {
	if r.isNullStorage() {
		_ = os.Remove(r.absGzipFilePath)
		r.recordLifecycleLog(model.ReplayUploadFailure, string(model.ReasonErrNullStorage))
		return
	}
	absFileInfo, err := os.Stat(r.absGzipFilePath)
	if err != nil {
		logger.Errorf("Session %s: Replay file %s stat error: %s", r.SessionID, r.absGzipFilePath, err)
		return
	}
	replaySize := absFileInfo.Size()
	r.recordLifecycleLog(model.ReplayUploadStart, "")

	for i := 0; i <= maxRetry; i++ {
		logger.Infof("Upload replay file: %s, type: %s", r.absGzipFilePath, r.storage.TypeName())
		err := r.storage.Upload(r.absGzipFilePath, r.Target)
		if err == nil {
			_ = os.Remove(r.absGzipFilePath)
			if _, err = r.jmsService.FinishReplyWithSize(r.SessionID, replaySize); err != nil {
				logger.Errorf("Session[%s] finish replay err: %s", r.SessionID, err)
			}
			r.recordLifecycleLog(model.ReplayUploadSuccess, "")
			break
		}
		failureMsg := strings.ReplaceAll(err.Error(), ",", " ")
		r.recordLifecycleLog(model.ReplayUploadFailure, failureMsg)
		logger.Errorf("Upload replay file err: %s", err)
		// 如果还是失败，上传 server 再传一次
		if i == maxRetry {
			if r.storage.TypeName() == "server" {
				reason := model.SessionReplayErrUploadFailed
				if _, err1 := r.jmsService.SessionReplayFailed(r.SessionID, reason); err1 != nil {
					logger.Errorf("Session[%s] update replay status %s failed: %s", r.SessionID, reason, err1)
				}
				break
			}
			logger.Errorf("Session[%s] using server storage retry upload", r.SessionID)
			r.storage = storage.ServerStorage{StorageType: "server", JmsService: r.jmsService}
			r.UploadGzipFile(3)
			break
		}
	}
}

func (r *ReplyRecorder) recordLifecycleLog(event model.LifecycleEvent, reason string) {
	eventLog := model.SessionLifecycleLog{Reason: reason}
	if err := r.jmsService.RecordSessionLifecycleLog(r.SessionID, event, eventLog); err != nil {
		logger.Errorf("Update session %s activity log %s failed: %s", r.SessionID, event, err)
	}
}

type ReplyInfo struct {
	Width     int
	Height    int
	TimeStamp time.Time
}

func NewFTPFileRecord(jmsService *service.JMService, storage FTPFileStorage, maxStore int64) *FTPFileRecorder {
	recorder := &FTPFileRecorder{
		jmsService:   jmsService,
		storage:      storage,
		TargetPrefix: FtpTargetPrefix,
		MaxFileSize:  maxStore,
		ftpLogMap:    make(map[string]*FTPFileInfo),
	}
	return recorder
}

const FtpTargetPrefix = "FTP_FILES"

type FTPFileRecorder struct {
	jmsService *service.JMService
	storage    FTPFileStorage

	TargetPrefix string
	MaxFileSize  int64

	ftpLogMap map[string]*FTPFileInfo

	lock sync.RWMutex
}

func (r *FTPFileRecorder) removeFTPFile(id string) {
	r.lock.Lock()
	defer r.lock.Unlock()
	delete(r.ftpLogMap, id)
}

func (r *FTPFileRecorder) getFTPFile(id string) *FTPFileInfo {
	r.lock.RLock()
	defer r.lock.RUnlock()
	return r.ftpLogMap[id]
}

func (r *FTPFileRecorder) setFTPFile(id string, info *FTPFileInfo) {
	r.lock.Lock()
	defer r.lock.Unlock()
	r.ftpLogMap[id] = info
}

func (r *FTPFileRecorder) CreateFTPFileInfo(logData *model.FTPLog) (info *FTPFileInfo, err error) {
	info = &FTPFileInfo{
		ftpLog: logData,

		maxWrittenSize: r.MaxFileSize,
	}
	today := info.ftpLog.DateStart.UTC().Format(dateTimeFormat)
	ftpFileRootDir := config.GetConf().FTPFileFolderPath
	ftpFileDirPath := filepath.Join(ftpFileRootDir, today)
	err = common.EnsureDirExist(ftpFileDirPath)
	if err != nil {
		logger.Errorf("Create dir %s error: %s\n", ftpFileDirPath, err)
		return nil, err
	}
	absFilePath := filepath.Join(ftpFileDirPath, logData.ID)
	storageTargetName := strings.Join([]string{FtpTargetPrefix, today, logData.ID}, "/")
	info.absFilePath = absFilePath
	info.Target = storageTargetName
	fd, err := os.OpenFile(info.absFilePath, os.O_WRONLY|os.O_CREATE, 0644)
	if err != nil {
		logger.Errorf("Create FTP file %s error: %s\n", absFilePath, err)
		return nil, err
	}
	logger.Debugf("Create or open FTP file %s", absFilePath)
	info.fd = fd
	r.setFTPFile(logData.ID, info)
	return info, nil
}

func (r *FTPFileRecorder) FinishFTPFile(id string) {
	info := r.getFTPFile(id)
	if info == nil {
		return
	}
	if info.discarded {
		r.removeFTPFile(id)
		return
	}
	_ = info.Close()
	go r.UploadFile(3, id)
}

func (r *FTPFileRecorder) DiscardFTPFile(id string) {
	info := r.getFTPFile(id)
	if info == nil {
		return
	}
	_ = info.Close()
	if err := os.Remove(info.absFilePath); err != nil && !os.IsNotExist(err) {
		logger.Errorf("Remove incomplete FTP file %s failed: %s", id, err)
	}
	r.removeFTPFile(id)
}

func (r *FTPFileRecorder) Record(ftpLog *model.FTPLog, reader io.Reader) (err error) {
	if r.isNullStorage() {
		return
	}
	info := r.getFTPFile(ftpLog.ID)
	if info == nil {
		info, err = r.CreateFTPFileInfo(ftpLog)
	}
	if err != nil {
		return err
	}
	if err1 := info.WriteFromReader(reader); err1 != nil {
		logger.Errorf("FTP file %s write err: %s", ftpLog.ID, err1)
	}
	_ = info.Close()
	go r.UploadFile(3, ftpLog.ID)
	return
}

func (r *FTPFileRecorder) ChunkedRecord(ftpLog *model.FTPLog, readerAt io.ReaderAt, offset, totalSize int64) (err error) {
	if r.isNullStorage() {
		return
	}
	info := r.getFTPFile(ftpLog.ID)
	if info != nil && info.discarded {
		return nil
	}
	if offset < 0 || totalSize < 0 {
		return fmt.Errorf("invalid FTP file recording range: offset=%d, size=%d", offset, totalSize)
	}
	limit := r.MaxFileSize
	if info != nil {
		limit = min(limit, info.maxWrittenSize)
	}
	if limit <= 0 || (totalSize > 0 && (offset >= limit || totalSize >= limit-offset)) {
		logger.Errorf("FTP file %s is exceeds the max limit and discard it", ftpLog.ID)
		r.DiscardFTPFile(ftpLog.ID)
		// Retain rejection until Finish so later chunks cannot recreate a partial recording.
		r.setFTPFile(ftpLog.ID, &FTPFileInfo{ftpLog: ftpLog, discarded: true})
		return nil
	}
	if info == nil {
		info, err = r.CreateFTPFileInfo(ftpLog)
	}
	if err != nil {
		return err
	}

	if info.isExceedWrittenSize() || totalSize >= info.maxWrittenSize {
		logger.Errorf("FTP file %s is exceeds the max limit and discard it", ftpLog.ID)
		return nil
	}

	if err := common.ChunkedFileTransfer(info.fd, readerAt, offset, totalSize); err != nil {
		logger.Errorf("FTP file %s write err: %s", ftpLog.ID, err)
		return err
	}
	return
}

func (r *FTPFileRecorder) isNullStorage() bool {
	return r.storage.TypeName() == "null" || r.MaxFileSize == 0
}

func (r *FTPFileRecorder) exceedFileMaxSize(info *FTPFileInfo) bool {
	stat, err := os.Stat(info.absFilePath)
	if err == nil {
		if stat.Size() >= r.MaxFileSize {
			return true
		}
	}
	return false
}

func (r *FTPFileRecorder) UploadFile(maxRetry int, ftpLogId string) {
	if r.isNullStorage() {
		return
	}
	info := r.getFTPFile(ftpLogId)
	if info == nil {
		logger.Errorf("FTP file %s not found", ftpLogId)
		return
	}
	// Release metadata after retries and fallback; retain failed files for recovery.
	defer r.removeFTPFile(ftpLogId)
	if !common.FileExists(info.absFilePath) {
		logger.Infof("FTP file not found: %s", info.absFilePath)
		return
	}
	if r.exceedFileMaxSize(info) {
		logger.Info("FTP file is exceeds the upper limit for saving files, removed: ",
			info.absFilePath)
		_ = os.Remove(info.absFilePath)
		return
	}
	logger.Infof("FTPLog %s: FTP File recorder is uploading", info.ftpLog.ID)

	for i := 0; i <= maxRetry; i++ {
		logger.Infof("Upload FTP file: %s, type: %s", info.absFilePath, r.storage.TypeName())
		err := r.storage.Upload(info.absFilePath, info.Target)
		if err == nil {
			_ = os.Remove(info.absFilePath)
			if err := r.jmsService.FinishFTPFile(info.ftpLog.ID); err != nil {
				logger.Errorf("FTP file %s upload failed: %s", info.ftpLog.ID, err)
			}
			break
		}
		logger.Errorf("Upload FTP file err: %s", err)
		// 如果还是失败，上传 server 再传一次
		if i == maxRetry {
			if r.storage.TypeName() == "server" {
				break
			}
			logger.Errorf("Session[%s] using server storage retry upload", info.ftpLog.ID)
			r.storage = storage.FTPServerStorage{StorageType: "server", JmsService: r.jmsService}
			r.UploadFile(3, info.ftpLog.ID)
			break
		}
	}
}

type FTPFileInfo struct {
	ftpLog *model.FTPLog
	fd     *os.File

	absFilePath string
	Target      string

	maxWrittenSize int64
	writtenBytes   int64
	discarded      bool
}

func (f *FTPFileInfo) WriteFromReader(r io.Reader) error {
	buf := make([]byte, 32*1024)
	var err error
	for {
		nr, er := r.Read(buf)
		if nr > 0 {
			nw, ew := f.fd.Write(buf[0:nr])
			if nw > 0 {
				f.writtenBytes += int64(nw)
				if f.isExceedWrittenSize() {
					logger.Errorf("FTP file %s is exceeds the max limit and discard it",
						f.ftpLog.ID)
					return nil
				}
			}
			if ew != nil {
				err = ew
				break
			}
			if nr != nw {
				err = io.ErrShortWrite
				break
			}
		}
		if er != nil {
			if er != io.EOF {
				err = er
			}
			break
		}
	}
	return err
}

func (f *FTPFileInfo) isExceedWrittenSize() bool {
	return f.writtenBytes >= f.maxWrittenSize
}

func (f *FTPFileInfo) Close() error {
	if f.fd != nil {
		err := f.fd.Close()
		f.fd = nil
		return err
	}
	return nil
}

func GetFTPFileRecorder(jmsService *service.JMService) *FTPFileRecorder {
	terminalConfig, _ := jmsService.GetTerminalConfig()
	maxSize := int64(terminalConfig.MaxStoreFTPFileSize) * 1024 * 1024
	recorder := NewFTPFileRecord(jmsService, NewFTPFileStorage(jmsService, &terminalConfig), maxSize)
	return recorder
}
