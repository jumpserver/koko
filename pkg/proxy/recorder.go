package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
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
	// Web observers use the display even when recordings are disabled.
	opts := x11.Options{OnInput: input, FFmpegPath: config.GetConf().X11FFmpegPath}
	if !r.isNullStorage() {
		opts.VideoPath = filepath.Join(r.dir, r.SessionID+".1.part.mp4")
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
	return &FTPFileRecorder{jmsService: jmsService, storage: storage, MaxFileSize: maxStore}
}

func NewFTPFileRecordFromConfig(jmsService *service.JMService, cfg *model.TerminalConfig) *FTPFileRecorder {
	return NewFTPFileRecord(jmsService, NewFTPFileStorage(jmsService, cfg), int64(cfg.MaxStoreFTPFileSize)*1024*1024)
}

type FTPFileRecorder struct {
	jmsService  *service.JMService
	storage     FTPFileStorage
	MaxFileSize int64
}

type ftpRange struct{ start, end int64 }

// FTPFileRecording belongs to one open file. A staged Web upload only gets
// its log ID after rename, so incomplete files must not look recoverable.
type FTPFileRecording struct {
	recorder *FTPFileRecorder
	mu       sync.Mutex
	fd       *os.File
	ranges   []ftpRange
}

func (r *FTPFileRecorder) Enabled() bool {
	return r != nil && r.MaxFileSize > 0 && r.storage != nil && r.storage.TypeName() != "null"
}

// Begin skips disabled or oversized recordings. A size of -1 is unknown.
func (r *FTPFileRecorder) Begin(size int64) *FTPFileRecording {
	if !r.Enabled() || size >= r.MaxFileSize {
		return nil
	}
	dir := config.GetConf().FTPFileFolderPath
	fd, err := os.CreateTemp(dir, ".upload-*")
	if os.IsNotExist(err) {
		if err = os.MkdirAll(dir, 0700); err == nil {
			fd, err = os.CreateTemp(dir, ".upload-*")
		}
	}
	if err != nil {
		logger.Errorf("Create FTP audit file: %s", err)
		return nil
	}
	return &FTPFileRecording{recorder: r, fd: fd}
}

// Record only acknowledged bytes. The caller may reuse the buffer on return.
// Audit failures never change a successful asset operation.
func (f *FTPFileRecording) RecordAt(p []byte, offset int64) {
	if f == nil || len(p) == 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fd == nil {
		return
	}
	if offset < 0 || offset >= f.recorder.MaxFileSize-int64(len(p)) {
		f.discardLocked()
		return
	}
	if _, err := f.fd.WriteAt(p, offset); err != nil {
		logger.Errorf("Write FTP audit file: %s", err)
		f.discardLocked()
		return
	}
	// Coalesce adjacent, overlapping and out-of-order packets. File size
	// alone cannot distinguish a complete transfer from a sparse partial.
	start, end := offset, offset+int64(len(p))
	i := 0
	for i < len(f.ranges) && f.ranges[i].end < start {
		i++
	}
	j := i
	for j < len(f.ranges) && f.ranges[j].start <= end {
		start, end = min(start, f.ranges[j].start), max(end, f.ranges[j].end)
		j++
	}
	if i == j && len(f.ranges) >= 1024 {
		logger.Errorf("Discarding excessively fragmented FTP audit file")
		f.discardLocked()
		return
	}
	f.ranges = slices.Replace(f.ranges, i, j, ftpRange{start, end})
}

// FillGaps is only for resumed Web downloads. Never issue an asset read
// for a complete recording, a failed recording or a bare EOF request.
func (f *FTPFileRecording) FillGaps(src io.ReaderAt, size int64) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fd == nil || len(f.ranges) == 0 || f.ranges[len(f.ranges)-1].end != size {
		return
	}
	var offset int64
	var buf []byte
	for _, span := range f.ranges {
		if gap := span.start - offset; gap > 0 {
			if int64(len(buf)) < min(gap, 2<<20) {
				buf = make([]byte, min(gap, 2<<20))
			}
			n, err := io.CopyBuffer(io.NewOffsetWriter(f.fd, offset), io.NewSectionReader(src, offset, gap), buf)
			if err != nil || n != gap {
				logger.Errorf("Incomplete FTP audit range at %d: %d of %d bytes, %v", offset, n, gap, err)
				f.discardLocked()
				return
			}
		}
		offset = span.end
	}
	f.ranges = f.ranges[:1]
	f.ranges[0] = ftpRange{0, size}
}

func (f *FTPFileRecording) Discard() {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.discardLocked()
}

func (f *FTPFileRecording) discardLocked() {
	if f.fd != nil {
		_ = f.fd.Close()
		if err := os.Remove(f.fd.Name()); err != nil && !os.IsNotExist(err) {
			logger.Errorf("Remove incomplete FTP audit file: %s", err)
		}
		f.fd = nil
	}
}

// Finish publishes the local file atomically for upload and restart recovery.
func (f *FTPFileRecording) Finish(log *model.FTPLog, size int64) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fd == nil {
		return
	}
	complete := len(f.ranges) == 0 && (size == 0 || size == -1)
	if len(f.ranges) == 1 {
		span := f.ranges[0]
		complete = span.start == 0 && (size == -1 || span.end == size)
	}
	if !complete || log == nil || !filepath.IsLocal(log.ID) || filepath.Base(log.ID) != log.ID || log.ID == "." {
		f.discardLocked()
		return
	}
	tmp := f.fd.Name()
	err := f.fd.Close()
	f.fd = nil
	dir := filepath.Join(filepath.Dir(tmp), ftpPendingDir)
	path := filepath.Join(dir, log.ID+"."+log.DateStart.UTC().Format(dateTimeFormat))
	if err == nil {
		err = os.Rename(tmp, path)
		if os.IsNotExist(err) {
			if err = os.MkdirAll(dir, 0700); err == nil {
				err = os.Rename(tmp, path)
			}
		}
	}
	if err != nil {
		logger.Errorf("Finalize FTP audit %s: %s", log.ID, err)
		_ = os.Remove(tmp)
		return
	}
	f.recorder.QueueUpload(log.ID, path, log.TargetPath())
}

func GetFTPFileRecorder(jmsService *service.JMService) *FTPFileRecorder {
	terminalConfig, err := jmsService.GetTerminalConfig()
	if err != nil {
		logger.Errorf("Get FTP audit config: %s", err)
		return nil
	}
	return NewFTPFileRecordFromConfig(jmsService, &terminalConfig)
}
