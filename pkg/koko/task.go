package koko

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"github.com/jumpserver-dev/sdk-go/common"
	"github.com/jumpserver-dev/sdk-go/model"
	"github.com/jumpserver-dev/sdk-go/service"

	"github.com/jumpserver/koko/pkg/asciinema"
	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/lion"
	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/pkg/proxy"
	"github.com/jumpserver/koko/pkg/replay"
	"github.com/jumpserver/koko/pkg/session"
	"github.com/jumpserver/koko/pkg/webproxy"
)

// uploadRemainReplay 上传遗留的录像
func uploadRemainReplay(jmsService *service.JMService, cutoff time.Time, delay time.Duration) {
	cfg := config.GetConf()
	replayDir := cfg.ReplayFolderPath
	conf, err := jmsService.GetTerminalConfig()
	if err != nil {
		logger.Error(err)
		return
	}
	replayStorage := proxy.NewReplayStorage(jmsService, &conf)
	recordingsDir := filepath.Join(cfg.DataFolderPath, replay.SessionRecordingsDir)
	files := collectLegacyReplayFiles(jmsService, replayDir, recordingsDir, cutoff)
	recordings := collectRemainingRecordings(jmsService, recordingsDir, cutoff)
	count := len(files) + len(recordings)
	if count == 0 {
		logger.Info("No remain replay file to upload")
		return
	}

	logger.Infof("Upload %d remaining replays after %s", count, delay)
	time.Sleep(delay)
	uploadLegacyReplayFiles(jmsService, replayStorage, replayDir, files)
	for _, recording := range recordings {
		uploadRemainingRecording(jmsService, replayStorage, recording)
	}
	logger.Info("Upload remain replay done")
}

func recordReplayLifecycle(client *service.JMService, id string, event model.LifecycleEvent, reason string) {
	if err := client.RecordSessionLifecycleLog(id, event, model.SessionLifecycleLog{Reason: reason}); err != nil {
		logger.Errorf("Update session %s activity log failed: %s", id, err)
	}
}

func collectLegacyReplayFiles(client *service.JMService, legacyDir, recordingsDir string, cutoff time.Time) map[string]RemainReplay {
	files := make(map[string]RemainReplay)
	legacyDir = filepath.Clean(legacyDir)
	_ = filepath.Walk(legacyDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			// A staged .cast must never be uploaded as a standalone V3 replay.
			switch path {
			case recordingsDir, filepath.Join(legacyDir, "web"), filepath.Join(legacyDir, "v5"):
				return filepath.SkipDir
			}
			day := filepath.Dir(path)
			if filepath.Dir(day) == legacyDir && common.IsUUID(info.Name()) {
				if _, err := time.Parse(time.DateOnly, filepath.Base(day)); err == nil {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if item, ok := parseReplayFilename(info.Name()); ok && info.ModTime().Before(cutoff) {
			if _, err := client.SessionFinished(item.Id, common.NewUTCTime(info.ModTime())); err != nil {
				logger.Errorf("Close recovered session %s: %v", item.Id, err)
				return nil
			}
			files[path] = item
		}
		return nil
	})
	return files
}

func uploadLegacyReplayFiles(jmsService *service.JMService, replayStorage proxy.ReplayStorage, replayDir string, files map[string]RemainReplay) {
	for absPath, remainReplay := range files {
		absGzPath := absPath
		if !remainReplay.IsGzip {
			switch remainReplay.Version {
			case model.Version2:
				if err := ValidateRemainReplayFile(absPath); err != nil {
					continue
				}
				absGzPath = absPath + model.SuffixReplayGz
			case model.Version3:
				absGzPath = absPath + model.SuffixGz
			case model.Version4:
				absGzPath = absPath
			default:
				absGzPath = absPath + model.SuffixGz
			}

			if absGzPath != absPath {
				if err := common.CompressToGzipFile(absPath, absGzPath); err != nil {
					logger.Error(err)
					continue
				}
				_ = os.Remove(absPath)
			}
		}
		absFileInfo, err := os.Stat(absGzPath)
		if err != nil {
			logger.Errorf("Session %s: Replay file %s stat error: %s", remainReplay.Id, absGzPath, err)
			continue
		}
		target, _ := filepath.Rel(replayDir, absGzPath)

		recordReplayLifecycle(jmsService, remainReplay.Id, model.ReplayUploadStart, "")
		logger.Infof("Upload replay file: %s, type: %s", absGzPath, replayStorage.TypeName())
		if err2 := replayStorage.Upload(absGzPath, target); err2 != nil {
			logger.Errorf("Upload remain replay file %s failed: %s", absGzPath, err2)
			reason := model.SessionReplayErrUploadFailed
			if _, err3 := jmsService.SessionReplayFailed(remainReplay.Id, reason); err3 != nil {
				logger.Errorf("Update session %s status %s failed: %s", remainReplay.Id, reason, err3)
			}
			failureMsg := strings.ReplaceAll(err2.Error(), ",", " ")
			recordReplayLifecycle(jmsService, remainReplay.Id, model.ReplayUploadFailure, failureMsg)
			continue
		}
		replaySize := absFileInfo.Size()
		recordReplayLifecycle(jmsService, remainReplay.Id, model.ReplayUploadSuccess, "")
		if _, err1 := jmsService.FinishReplyWithSize(remainReplay.Id, replaySize); err1 != nil {
			logger.Errorf("Notify session %s upload failed: %s", remainReplay.Id, err1)
			continue
		}
		_ = os.Remove(absGzPath)
		logger.Infof("Upload remain replay file %s success", absGzPath)
	}
}

type remainingRecording struct {
	dir          string
	lastActivity time.Time
	retryClose   bool
}

func collectRemainingRecordings(client *service.JMService, recordingsDir string, cutoff time.Time) []remainingRecording {
	var recordings []remainingRecording
	_ = filepath.Walk(recordingsDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || path == recordingsDir || !info.IsDir() {
			return nil
		}
		if filepath.Dir(path) == recordingsDir {
			if _, err := time.Parse(time.DateOnly, info.Name()); err == nil {
				return nil
			}
		} else if common.IsUUID(info.Name()) && info.ModTime().Before(cutoff) {
			lastActivity := info.ModTime()
			closeErr := finishOpenReplaySession(client, path, lastActivity)
			if closeErr != nil {
				logger.Errorf("Close recovered session %s: %v", info.Name(), closeErr)
			}
			recordings = append(recordings, remainingRecording{dir: path, lastActivity: lastActivity, retryClose: closeErr != nil})
		}
		return filepath.SkipDir
	})
	return recordings
}

func uploadRemainingRecording(client *service.JMService, storage proxy.ReplayStorage, recording remainingRecording) {
	id := filepath.Base(recording.dir)
	uploaded, err := recoverReplayBundle(client, storage, recording.dir)
	if err != nil {
		logger.Errorf("Recover session %s replay: %v", id, err)
		recordReplayLifecycle(client, id, model.ReplayUploadFailure, err.Error())
		return
	}
	if uploaded {
		recordReplayLifecycle(client, id, model.ReplayUploadSuccess, "")
	}
	if recording.retryClose {
		if err := finishOpenReplaySession(client, recording.dir, recording.lastActivity); err != nil {
			logger.Errorf("Close recovered session %s: %v", id, err)
			return
		}
	}
	if err := os.RemoveAll(recording.dir); err != nil {
		logger.Errorf("Remove recovered replay %s: %v", recording.dir, err)
	}
}

// Core filters and locks the session on PATCH. A closed session no longer
// matches, so a replay retry preserves its actual disconnect time.
func finishOpenReplaySession(client *service.JMService, dir string, lastActivity time.Time) error {
	id := filepath.Base(dir)
	if raw, err := os.Stat(filepath.Join(dir, id+".cast")); err == nil {
		lastActivity = raw.ModTime()
	} else if manifest, err := replay.Load(dir); err == nil && !manifest.DateEnd.IsZero() {
		lastActivity = manifest.DateEnd
	}
	data := map[string]any{"is_finished": true, "date_end": common.NewUTCTime(lastActivity)}
	resp, err := client.Call(http.MethodPatch, fmt.Sprintf(service.SessionDetailURL, id), data, nil, map[string]string{"is_finished": "false"})
	if resp != nil && resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return err
}

// Rebuild a missing manifest from the local recording before uploading the bundle.
func recoverReplayBundle(client *service.JMService, storage proxy.ReplayStorage, dir string) (bool, error) {
	id := filepath.Base(dir)
	manifest, err := replay.Load(dir)
	if errors.Is(err, os.ErrNotExist) {
		video, videoErr := webproxy.RecoverVideoReplay(context.Background(), dir, config.GetConf().WebProxyFFmpegPath)
		if videoErr != nil {
			return false, videoErr
		}
		if !video {
			if raw, statErr := os.Stat(filepath.Join(dir, id+".cast")); statErr == nil && raw.Size() == 0 {
				// The original recorder creates an empty file until the first output.
				return false, nil
			}
			err = asciinema.PrepareReplay(dir)
			if err != nil {
				return false, err
			}
		}
		manifest, err = replay.Load(dir)
	}
	if err != nil {
		return false, err
	}
	send := storage.Upload
	if manifest.Type == "mp4" {
		send = func(path, _ string) error { return client.UploadReplay(id, path, model.Version5) }
	} else if storage.TypeName() == "null" {
		return false, errors.New("replay storage is disabled")
	}
	size, err := replay.Upload(dir, send)
	if err != nil {
		return false, err
	}
	if _, err = client.FinishReplyWithSize(id, size); err != nil {
		return false, fmt.Errorf("confirm replay: %w", err)
	}
	return true, nil
}

// uploadRemainFTPFile 上传遗留的上传下载文件
func uploadRemainFTPFile(jmsService *service.JMService) {
	ftpFileDir := config.GetConf().FTPFileFolderPath
	conf, err := jmsService.GetTerminalConfig()
	if err != nil {
		logger.Error(err)
		return
	}
	ftpFileStorage := proxy.NewFTPFileStorage(jmsService, &conf)
	allRemainFiles := make(map[string]RemainFTPFile)
	_ = filepath.Walk(ftpFileDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if ftpFileInfo, ok := parseFTPFilename(info.Name()); ok {
			allRemainFiles[path] = ftpFileInfo
		}
		return nil
	})
	if len(allRemainFiles) == 0 {
		logger.Info("No remain ftp file to upload")
		return
	}
	logger.Infof("Start upload remain %d ftp files 10 min later ", len(allRemainFiles))
	time.Sleep(10 * time.Minute)

	for absPath, remainFTPFile := range allRemainFiles {
		absGzPath := absPath
		dateTarget, _ := filepath.Rel(ftpFileDir, absGzPath)
		targetName := strings.Join([]string{proxy.FtpTargetPrefix, dateTarget}, "/")
		logger.Infof("Upload FTP file: %s, target: %s, type: %s", absGzPath,
			targetName, ftpFileStorage.TypeName())
		if err = ftpFileStorage.Upload(absGzPath, targetName); err != nil {
			logger.Errorf("Upload remain FTP file %s failed: %s", absGzPath, err)
			continue
		}
		if err := jmsService.FinishFTPFile(remainFTPFile.Id); err != nil {
			logger.Errorf("Notify FTP file %s upload failed: %s", remainFTPFile.Id, err)
			continue
		}
		_ = os.Remove(absGzPath)
		logger.Infof("Upload remain FTP file %s success", absGzPath)
	}
	logger.Info("Upload remain FTP file done")
}

// keepHeartbeat 保持心跳
func keepHeartbeat(jmsService *service.JMService, lionRuntime *lion.Runtime, onControl ...func(bool)) {
	setAvailable := func(available bool) {
		for _, notify := range onControl {
			if notify != nil {
				notify(available)
			}
		}
	}
	for {
		runHeartbeat(jmsService, lionRuntime, setAvailable)
		setAvailable(false)
		time.Sleep(10 * time.Second)
	}
}

func handleTerminalTask(jmsService *service.JMService, lionRuntime *lion.Runtime, tasks []model.TerminalTask) {
	for _, task := range tasks {
		sess, ok := session.GetSessionById(task.Args)
		if ok {
			logger.Infof("Handle task %s for Koko session %s", task.Name, task.Args)
			if err := sess.HandleTask(&task); err != nil {
				logger.Errorf("Handle Koko task %s failed: %s", task.Name, err)
				continue
			}
		} else if handled, err := handleLionTask(lionRuntime, &task); err != nil {
			logger.Errorf("Handle Lion task %s failed: %s", task.Name, err)
			continue
		} else if !handled {
			logger.Infof("Task %s session %s not found", task.ID, task.Args)
			continue
		}
		if err := jmsService.FinishTask(task.ID); err != nil {
			logger.Errorf("Finish task %s failed: %s", task.ID, err)
			continue
		}
		logger.Infof("Handle task %s for session %s success", task.Name, task.Args)

	}
}

func handleLionTask(lionRuntime *lion.Runtime, task *model.TerminalTask) (bool, error) {
	if lionRuntime == nil {
		return false, nil
	}
	return lionRuntime.HandleTask(task)
}

func KeepWsHeartbeat(jmsService *service.JMService, lionRuntimes ...*lion.Runtime) {
	var lionRuntime *lion.Runtime
	if len(lionRuntimes) > 0 {
		lionRuntime = lionRuntimes[0]
	}
	keepHeartbeat(jmsService, lionRuntime)
}

func runHeartbeat(jmsService *service.JMService, lionRuntime *lion.Runtime, setAvailable func(bool)) {
	ws, err := jmsService.GetWsClient()
	if err != nil {
		logger.Errorf("Start ws client failed: %s", err)
		return
	}
	defer ws.Close()
	writeStatus := func() error {
		if err := ws.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
			return err
		}
		return ws.WriteJSON(GetStatusData(lionRuntime))
	}
	if err := writeStatus(); err != nil {
		logger.Errorf("Ws client send heartbeat data failed: %s", err)
		return
	}
	logger.Info("Start ws client success")
	setAvailable(true)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			msgType, message, err := ws.ReadMessage()
			if err != nil {
				logger.Errorf("Ws client read err: %s", err)
				return
			}
			switch msgType {
			case websocket.PingMessage, websocket.PongMessage:
				continue
			case websocket.CloseMessage:
				return
			}
			var tasks []model.TerminalTask
			if err := json.Unmarshal(message, &tasks); err != nil {
				logger.Errorf("Ws client Unmarshal failed: %s", err)
				continue
			}
			handleTerminalTask(jmsService, lionRuntime, tasks)
		}
	}()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			logger.Info("Ws client closed")
			return
		case <-ticker.C:
			if err := writeStatus(); err != nil {
				logger.Errorf("Ws client write stat data failed: %s", err)
				return
			}
			logger.Debug("Ws client send heartbeat success")
		}
	}
}

func GetStatusData(lionRuntimes ...*lion.Runtime) interface{} {
	groups := [][]string{session.GetAliveSessionIds()}
	if len(lionRuntimes) > 0 && lionRuntimes[0] != nil {
		groups = append(groups, lionRuntimes[0].ActiveSessionIDs())
	}
	ids := mergeSessionIDs(groups...)
	payload := model.HeartbeatData{
		SessionOnlineIds: ids,
		CpuUsed:          common.CpuLoad1Usage(),
		MemoryUsed:       common.MemoryUsagePercent(),
		DiskUsed:         common.DiskUsagePercent(),
		SessionOnline:    len(ids),
	}
	return map[string]interface{}{
		"type":    "status",
		"payload": payload,
	}
}

func mergeSessionIDs(groups ...[]string) []string {
	seen := make(map[string]struct{})
	result := make([]string, 0)
	for _, group := range groups {
		for _, id := range group {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			result = append(result, id)
		}
	}
	return result
}

func ValidateRemainReplayFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND, os.ModePerm)
	if err != nil {
		return err
	}
	defer f.Close()
	tmp := make([]byte, 1)
	_, err = f.Seek(-1, 2)
	if err != nil {
		return err
	}
	_, err = f.Read(tmp)
	if err != nil {
		return err
	}
	switch string(tmp) {
	case "}":
		return nil
	case ",":
		_, err = f.Write([]byte(`"0":""}`))
	default:
		_, err = f.Write([]byte(`}`))
	}
	return err
}

type RemainReplay struct {
	Id      string // session id
	IsGzip  bool
	Version model.ReplayVersion
}

type RemainFTPFile struct {
	Id string // FTP log id
}

func parseReplayFilename(filename string) (replay RemainReplay, ok bool) {
	// 未压缩的旧录像文件名格式是一个 UUID
	if len(filename) == 36 {
		replay.Id = filename
		replay.Version = model.Version2
		ok = true
		return
	}
	if replay.Id, replay.Version, ok = isReplayFile(filename); ok {
		replay.IsGzip = isGzipFile(filename)
	}
	return
}

func parseFTPFilename(filename string) (ftpFile RemainFTPFile, ok bool) {
	if len(filename) == 36 {
		ftpFile.Id = filename
		ok = true
		return
	}
	return
}

func isGzipFile(filename string) bool {
	return strings.HasSuffix(filename, model.SuffixGz)
}

func isReplayFile(filename string) (id string, version model.ReplayVersion, ok bool) {
	if strings.HasSuffix(filename, ".part.cast.gz") {
		return "", model.UnKnown, false
	}
	suffixesMap := map[string]model.ReplayVersion{
		model.SuffixCast:      model.Version3,
		model.SuffixCastGz:    model.Version3,
		model.SuffixReplayGz:  model.Version2,
		model.SuffixReplayMP4: model.Version4}
	for suffix := range suffixesMap {
		if strings.HasSuffix(filename, suffix) {
			sidName := strings.Split(filename, ".")[0]
			if len(sidName) == 36 {
				id = sidName
				version = suffixesMap[suffix]
				ok = true
				return
			}
		}
	}
	return
}
