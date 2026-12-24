package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"github.com/jumpserver/koko/pkg/asciinema"
	"github.com/jumpserver/koko/pkg/common"
	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/pkg/proxy/recorderstorage"
	"github.com/jumpserver/koko/pkg/replay"
	"github.com/jumpserver/koko/pkg/session"
	"github.com/jumpserver/koko/pkg/x11"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
	"github.com/jumpserver/koko/sdk-go/storage"
)

// CommandCount is shared by the interactive and background recorders of one session.
type CommandCount struct {
	sessionID  string
	jmsService *service.JMService
	mu         sync.Mutex
	amount     atomic.Int64
	finished   bool
}

func NewCommandCount(client *service.JMService, id string) *CommandCount {
	return &CommandCount{sessionID: id, jmsService: client}
}

// Amount lets the heartbeat read a snapshot without waiting on a close request.
func (c *CommandCount) Amount() int64 {
	return c.amount.Load()
}

func (c *CommandCount) Finish() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finished = true
	_, err := session.Finish(c.jmsService, c.sessionID, c.Amount())
	return err
}

func (c *CommandCount) add(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	amount := c.amount.Add(int64(n))
	if !c.finished {
		session.SaveCommandAmount(c.sessionID, amount)
		return
	}
	// A background command or a slow final upload can outlive the connection.
	if err := session.CorrectCommandAmount(c.jmsService, c.sessionID, amount); err != nil {
		logger.Errorf("Session %s: update command amount failed: %s", c.sessionID, err)
	}
}

type CommandRecorder struct {
	*CommandCount
	storage storage.CommandStorage

	queue  chan *model.Command
	closed chan struct{}
	done   chan struct{}

	nativeDatabase bool
}

func (c *CommandCount) NewRecorder(store storage.CommandStorage, nativeDatabase bool) *CommandRecorder {
	r := &CommandRecorder{
		CommandCount: c, storage: store, nativeDatabase: nativeDatabase,
		queue: make(chan *model.Command, 10), closed: make(chan struct{}), done: make(chan struct{}),
	}
	go r.record()
	return r
}

// RecordOne gives SSH exec the same bounded wait and late correction as a shell.
func (c *CommandCount) RecordOne(store storage.CommandStorage, cmd *model.Command) {
	r := c.NewRecorder(store, false)
	r.Record(cmd)
	r.End()
	r.Wait()
}

func (c *CommandRecorder) Wait() {
	c.wait(nil, nil)
}

// Drain any pending parser writes so shutdown can emit the final command.
func (c *CommandRecorder) wait(userOut, srvOut <-chan []byte) {
	timeout := time.After(5 * time.Second)
	for {
		select {
		case <-c.done:
			return
		case <-timeout:
			logger.Warnf("Session %s: commands still saving at disconnect", c.sessionID)
			return
		case _, ok := <-userOut:
			if !ok {
				userOut = nil
			}
		case _, ok := <-srvOut:
			if !ok {
				srvOut = nil
			}
		}
	}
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
	var cmdList []*model.Command
	notificationList := make([]*model.Command, 0, 10)
	var receipts *storage.CommandReceiptStorage
	var alerts chan []*model.Command
	// A gateway error can follow a committed write. Retry server uploads with
	// the same event IDs, including interactive commands and SSH exec.
	switch c.storage.(type) {
	case storage.ServerStorage, *storage.ServerStorage:
		receipts = storage.NewCommandReceiptStorage(c.jmsService)
	}
	if c.nativeDatabase {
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
	defer close(c.done)
	var events []storage.CommandEvent
	pending := func() int { return len(events) + len(cmdList) }
	appendCommand := func(command *model.Command) {
		if receipts != nil {
			events = append(events, storage.CommandEvent{Command: command, ID: common.UUID()})
		} else {
			cmdList = append(cmdList, command)
		}
		if canNotifyCommand(command) {
			notificationList = append(notificationList, command)
			logger.Debugf("Session %s: command notify %d", c.sessionID, command.RiskLevel)
		}
	}
	failures := 0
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
			if pending() == 0 {
				return
			}
		case p, ok := <-c.queue:
			if !ok {
				return
			}
			appendCommand(p)
			if pending() < 5 {
				continue
			}
		case <-tick.C:
			if pending() == 0 {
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
		var stored int
		var err error
		if receipts != nil {
			var confirmed bool
			confirmed, err = receipts.Save(events)
			if confirmed && err == nil {
				stored = len(events)
			}
		} else {
			var result storage.CommandUploadResult
			result, err = storage.UploadCommands(c.jmsService, c.storage, cmdList)
			stored = result.Stored
			if err != nil {
				cmdList = result.Retry
			}
		}
		if stored > 0 {
			c.add(stored)
		}
		if err != nil {
			logger.Errorf("Session %s: command bulk save err: %s", c.sessionID, err)
			failures++
			// Keep the first six failed batches intact, then evict only the
			// oldest pending command on each failure. Retain the remaining IDs.
			if failures >= 7 && pending() > 0 {
				logger.Errorf("Session %s: dropping oldest unconfirmed command after %d failures", c.sessionID, failures)
				if receipts != nil {
					events = events[1:]
				} else {
					cmdList = cmdList[1:]
				}
			}
		}
		if err == nil || pending() == 0 {
			cmdList = cmdList[:0]
			events = events[:0]
			failures = 0
			continue
		}

		// Once closed the select above is always ready. Space retries out so
		// a gateway outage does not cause a burst of identical requests.
		select {
		case <-c.closed:
			time.Sleep(100 * time.Millisecond << min(failures-1, 4))
		default:
		}
	}
}

const dateTimeFormat = "2006-01-02"

func NewReplayRecord(sid string, jmsService *service.JMService,
	storage ReplayStorage, info *ReplyInfo) (*ReplyRecorder, error) {
	recorder := &ReplyRecorder{
		SessionID:  sid,
		jmsService: jmsService,
		storage:    storage,
	}

	if recorder.isNullStorage() {
		return recorder, nil
	}
	if !filepath.IsLocal(sid) || sid == "." || sid != filepath.Base(sid) {
		recorder.err = fmt.Errorf("invalid replay session ID %q", sid)
		return recorder, recorder.err
	}
	start := info.TimeStamp
	if info.Session != nil && !info.Session.DateStart.IsZero() {
		start = info.Session.DateStart.Time
	}
	today := start.UTC().Format(dateTimeFormat)
	sessionReplayDirPath := filepath.Join(config.GetConf().DataFolderPath, replay.SessionRecordingsDir, today, sid)
	err := os.MkdirAll(filepath.Dir(sessionReplayDirPath), 0700)
	if err == nil {
		err = os.Mkdir(sessionReplayDirPath, 0700)
	}
	if err != nil {
		logger.Errorf("Create dir %s error: %s\n", sessionReplayDirPath, err)
		recorder.err = err
		return recorder, err
	}
	recorder.dir = sessionReplayDirPath
	if err = replay.SaveSessionLabels(recorder.dir, info.Session); err == nil {
		recorder.file, err = os.OpenFile(filepath.Join(recorder.dir, sid+".cast"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	}
	if err != nil {
		_ = os.RemoveAll(recorder.dir)
		recorder.err = err
		if _, reportErr := jmsService.SessionReplayFailed(sid, model.SessionReplayErrCreatedFailed); reportErr != nil {
			logger.Errorf("Session[%s] report replay creation failure: %v", sid, reportErr)
		}
		return recorder, err
	}
	recorder.Writer = asciinema.NewWriter(newReplayWriter(recorder.file, sid),
		asciinema.WithHeight(info.Height), asciinema.WithWidth(info.Width), asciinema.WithTimestamp(info.TimeStamp))
	return recorder, nil
}

type ReplyRecorder struct {
	SessionID  string
	jmsService *service.JMService
	storage    ReplayStorage
	dir        string
	Writer     *asciinema.Writer
	err        error
	file       *os.File
	once       sync.Once
	stopX11    func()
}

func (r *ReplyRecorder) ForwardX11(ctx context.Context, client *gossh.Client, session *gossh.Session, input func(bool) error) error {
	if r.err != nil {
		return r.err
	}
	opts := x11.Options{OnInput: input}
	if !r.isNullStorage() {
		opts.VideoPath = filepath.Join(r.dir, r.SessionID+".1.part.mp4")
		opts.FFmpegPath = config.GetConf().X11FFmpegPath
	}
	stop, err := x11.Forward(ctx, client, session, opts)
	r.stopX11 = stop
	return err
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
	if r.stopX11 != nil {
		r.stopX11()
	}
	if r.isNullStorage() {
		r.recordLifecycleLog(model.ReplayUploadFailure, string(model.ReasonErrNullStorage))
		return
	}
	_ = r.file.Close()
	go r.uploadReplay()
}

func (r *ReplyRecorder) uploadReplay() {
	dir := r.dir
	err := asciinema.PrepareReplay(dir)
	if errors.Is(err, replay.ErrEmptyReplay) {
		_ = os.RemoveAll(dir)
		return
	}
	r.recordLifecycleLog(model.ReplayUploadStart, "")
	var size int64
	if err == nil {
		size, err = UploadCastReplay(r.jmsService, r.storage, dir)
	}
	if err == nil {
		_, err = r.jmsService.FinishReplyWithSize(r.SessionID, size)
	}
	if err != nil {
		logger.Errorf("Session %s upload replay: %v", r.SessionID, err)
		r.recordLifecycleLog(model.ReplayUploadFailure, err.Error())
		_, _ = r.jmsService.SessionReplayFailed(r.SessionID, model.SessionReplayErrUploadFailed)
		return
	}
	r.recordLifecycleLog(model.ReplayUploadSuccess, "")
	_ = os.RemoveAll(dir)
}

// UploadCastReplay retries the entire V5 recording on Core if object storage fails.
func UploadCastReplay(client *service.JMService, backend ReplayStorage, dir string) (int64, error) {
	if backend.TypeName() == "null" {
		return 0, errors.New("replay storage is disabled")
	}
	size, err := replay.Upload(dir, backend.Upload)
	if err != nil && backend.TypeName() != "server" {
		server := recorderstorage.ServerStorage{StorageType: "server", JmsService: client}
		return replay.Upload(dir, server.Upload)
	}
	return size, err
}

func (r *ReplyRecorder) recordLifecycleLog(event model.LifecycleEvent, reason string) {
	eventLog := model.SessionLifecycleLog{Reason: reason}
	if err := r.jmsService.RecordSessionLifecycleLog(r.SessionID, event, eventLog); err != nil {
		logger.Errorf("Update session %s activity log %s failed: %s", r.SessionID, event, err)
	}
}

type ReplyInfo struct {
	Session   *model.Session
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
			r.storage = recorderstorage.FTPServerStorage{StorageType: "server", JmsService: r.jmsService}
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
