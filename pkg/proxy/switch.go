package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"github.com/jumpserver/koko/pkg/commandcontrol"
	"github.com/jumpserver/koko/pkg/exchange"
	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/pkg/srvconn"
	"github.com/jumpserver/koko/pkg/utils"
	"github.com/jumpserver/koko/pkg/x11"
	"github.com/jumpserver/koko/pkg/zmodem"
	"github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/model"
)

type SwitchSession struct {
	ID string

	MaxIdleTime   int
	keepAliveTime int

	ctx    context.Context
	cancel context.CancelFunc

	p *Server

	currentOperator atomic.Value // 终断会话的管理员名称

	pausedStatus atomic.Bool // 暂停状态

	notifyMsgChan chan *exchange.RoomMessage

	MaxSessionTime time.Time
}

func (s *SwitchSession) Terminate(username string) {
	select {
	case <-s.ctx.Done():
		return
	default:
		s.setOperator(username)
	}
	s.cancel()
	logger.Infof("Session[%s] receive terminate task from %s", s.ID, username)
}

func (s *SwitchSession) PauseOperation(username string) {
	s.pausedStatus.Store(true)
	s.p.operationPaused.Store(true)
	x11.InterruptPaste(s.p.x11Ctx)
	s.setOperator(username)
	logger.Infof("Session[%s] receive pause task from %s", s.ID, username)
	p, _ := json.Marshal(map[string]string{"user": username})
	s.notifyMsgChan <- &exchange.RoomMessage{
		Event: exchange.PauseEvent,
		Body:  p,
	}
}

func (s *SwitchSession) ResumeOperation(username string) {
	s.pausedStatus.Store(false)
	s.p.operationPaused.Store(false)
	s.setOperator(username)
	logger.Infof("Session[%s] receive resume task from %s", s.ID, username)
	p, _ := json.Marshal(map[string]string{"user": username})
	s.notifyMsgChan <- &exchange.RoomMessage{
		Event: exchange.ResumeEvent,
		Body:  p,
	}
}

func (s *SwitchSession) PermBecomeExpired(code, detail string) {
	if !s.p.permission.Revoke(time.Now()) {
		return
	}
	x11.InterruptPaste(s.p.x11Ctx)
	p, _ := json.Marshal(map[string]string{"code": code, "detail": detail})
	s.notifyMsgChan <- &exchange.RoomMessage{
		Event: exchange.PermExpiredEvent, Body: p}
}

func (s *SwitchSession) PermBecomeValid(code, detail string) {
	if !s.p.permission.Restore() {
		return
	}
	p, _ := json.Marshal(map[string]string{"code": code, "detail": detail})
	s.notifyMsgChan <- &exchange.RoomMessage{
		Event: exchange.PermValidEvent, Body: p}
}

func (s *SwitchSession) CheckPermissionExpired(now time.Time) bool {
	return s.p.CheckPermissionExpired(now) || s.p.permission.Expired(now)
}

func (s *SwitchSession) setOperator(username string) {
	s.currentOperator.Store(username)
}

func (s *SwitchSession) loadOperator() string {
	return s.currentOperator.Load().(string)
}

func (s *SwitchSession) filterUserInput(p []byte) []byte {
	if s.pausedStatus.Load() {
		return nil
	}
	return p
}

func (s *SwitchSession) recordCommand(cmdRecorder *CommandRecorder, cmdRecordChan chan *ExecutedCommand) {
	for item := range cmdRecordChan {
		if item.Command == "" {
			continue
		}
		cmd := s.generateCommandResult(item)
		cmdRecorder.Record(cmd)
	}
	// 关闭命令记录
	cmdRecorder.End()
}

// generateCommandResult 生成命令结果
func (s *SwitchSession) generateCommandResult(item *ExecutedCommand) *model.Command {
	var (
		input  string
		output string
		user   string
	)
	user = item.User.User
	if len(item.Command) > maxBufSize {
		input = item.Command[:maxBufSize]
	} else {
		input = item.Command
	}
	output = item.Output
	if len(output) > maxBufSize {
		output = item.Output[:maxBufSize]
	}

	return s.p.GenerateCommandItem(user, input, output, item)
}

type databaseAgentInput interface {
	SetDatabaseConfirmation(func([]byte) bool)
	CancelDatabaseAgentInput()
}

var errInterruptedDatabaseWrite = errors.New("queued database input was interrupted; reconnect to enter a complete command")

type sessionWriteRequest struct {
	data     []byte
	actor    srvconn.WinRMActor
	window   *srvconn.Windows
	reserved bool
}

// Serialize connection writes without blocking output or session shutdown.
// The bridge holds at most one pending request; this channel is unbuffered.
func startSessionWriter(conn srvconn.ServerConnection, done <-chan struct{}, filter func([]byte) []byte) (chan<- sessionWriteRequest, <-chan error) {
	requests := make(chan sessionWriteRequest)
	errors := make(chan error, 1)
	write := func(data []byte, _ srvconn.WinRMActor) (int, error) { return conn.Write(data) }
	if input, ok := conn.(interface {
		WriteInput([]byte, srvconn.WinRMActor) (int, error)
	}); ok {
		write = input.WriteInput
	}
	go func() {
		defer close(errors)
		for {
			select {
			case <-done:
				return
			case request := <-requests:
				if request.window != nil {
					_ = conn.SetWinSize(request.window.Width, request.window.Height)
					continue
				}
				data := filter(request.data)
				if request.reserved && len(data) == 0 {
					// Dropping a reserved fragment changes the command reconstructed
					// from the following bytes, even if the same actor sends them.
					errors <- errInterruptedDatabaseWrite
					return
				}
				if len(data) == 0 {
					continue
				}
				n, err := write(data, request.actor)
				if err == nil && n != len(data) {
					err = io.ErrShortWrite
				}
				if err != nil {
					errors <- err
					return
				}
			}
		}
	}()
	return requests, errors
}

// Bridge 桥接两个链接
func (s *SwitchSession) Bridge(userConn UserConnection, srvConn srvconn.ServerConnection) (err error) {
	var parser *Parser
	winRM, isWinRM := srvConn.(*srvconn.WinRMConnection)
	managed, managedDB := srvConn.(interface {
		NativeCommandSession() *commandcontrol.Session
		Interrupt() error
	})
	if (isDatabaseProtocol(s.p.connOpts.authInfo.Protocol) && !managedDB) || (managedDB && managed.NativeCommandSession() == nil) {
		return errors.New("managed database command control is unavailable")
	}
	if !isWinRM && !managedDB {
		parser, err = s.p.GetFilterParser()
		if err != nil {
			return err
		}
		logger.Infof("Conn[%s] create ParseEngine success", userConn.ID())
	}
	replayRecorder := s.p.x11Replay
	if replayRecorder == nil {
		replayRecorder = s.p.GetReplayRecorder()
		defer replayRecorder.End()
	}
	logger.Infof("Conn[%s] create replay success", userConn.ID())
	srvInChan := make(chan []byte, 1)
	done := make(chan struct{})
	userInputMessageChan := make(chan *exchange.RoomMessage, 1)
	var userOutChan <-chan []byte
	var srvOutChan <-chan []byte = srvInChan
	var directInput <-chan *exchange.RoomMessage
	var primaryInput chan *exchange.RoomMessage
	var roomInput <-chan *exchange.RoomMessage
	var policy *databaseController
	var notices <-chan databaseNotice
	var controlDone chan struct{}
	var watchControl <-chan struct{}
	var drainPTY <-chan time.Time
	var controlErr error
	if managedDB {
		policy = newDatabaseController(s.p)
		notices = policy.notices
		// Keep locally authenticated input separate from writable share members
		// relayed by the room (possibly from another Koko node).
		primaryInput = make(chan *exchange.RoomMessage, 1)
		directInput = primaryInput
		roomInput = userInputMessageChan
		controlCtx, cancel := context.WithCancel(s.ctx)
		stopUser := context.AfterFunc(userConn.Context(), cancel)
		controlDone = make(chan struct{})
		watchControl = controlDone
		go func() {
			defer close(controlDone)
			controlErr = managed.NativeCommandSession().Serve(controlCtx, policy)
		}()
		defer func() {
			stopUser()
			cancel()
			<-controlDone
		}()
	}
	if isWinRM {
		// WinRM already edits and audits complete commands in its local terminal.
		// Reuse the bridge's output path without the character-stream parser.
		directInput = userInputMessageChan
		winRM.Start(func(ctx context.Context, command string, actor srvconn.WinRMActor, output io.Writer) error {
			return s.p.executeWinRMCommand(winRM, ctx, command, actor, output)
		})
	} else if parser != nil {
		parser.SetUserInputFilter(s.filterUserInput)
		userOutChan, srvOutChan = parser.ParseStream(userInputMessageChan, srvInChan)
	}
	writeRequests, writeErrors := startSessionWriter(srvConn, done, s.filterUserInput)

	if parser != nil {
		recorder := s.p.GetCommandRecorder()
		go s.recordCommand(recorder, parser.CommandRecordChan())
		defer recorder.wait(userOutChan, srvOutChan)
	}

	defer func() {
		close(done)
		_ = userConn.Close()
		_ = srvConn.Close()
		if parser != nil {
			parser.Close()
		}
	}()

	winCh := userConn.WinCh()
	maxIdleTime := time.Duration(s.MaxIdleTime) * time.Minute
	lastActiveTime := time.Now()
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()

	room := exchange.CreateRoom(s.ID, userInputMessageChan)
	if display := x11.WebFromContext(s.p.x11Ctx); display != nil {
		room.SetX11Source(display.Watch)
	}
	if managedDB {
		room.NotifyWriterDeparture()
	}
	exchange.Register(room)
	defer exchange.UnRegister(room)
	// Monitors must render the stream with the source PTY's dimensions, even
	// when they join before the user's first resize.
	initialWindow, _ := json.Marshal(userConn.Pty().Window)
	room.Broadcast(&exchange.RoomMessage{Event: exchange.WindowsEvent, Body: initialWindow})
	conn := exchange.WrapperUserCon(userConn)
	conn.Primary = true
	room.Subscribe(conn)
	defer room.UnSubscribe(conn)
	exitSignal := make(chan struct{}, 2)
	go func() {
		var (
			exitFlag bool
		)
		readBuf := make([]byte, 8*1024)
		for {
			nr, err2 := srvConn.Read(readBuf)
			if nr > 0 {
				data := append([]byte(nil), readBuf[:nr]...)
				select {
				case srvInChan <- data:
				case <-done:
					exitFlag = true
					logger.Infof("Session[%s] done", s.ID)
				}
				if exitFlag {
					break
				}
			}
			if err2 != nil {
				logger.Errorf("Session[%s] srv read err: %s", s.ID, err2)
				break
			}
		}
		logger.Infof("Session[%s] srv read end", s.ID)
		if !managedDB {
			exitSignal <- struct{}{}
		}
		close(srvInChan)
	}()
	user := s.p.connOpts.authInfo.User
	meta := exchange.MetaMessage{
		UserId:     user.ID,
		User:       user.String(),
		Created:    common.NewNowUTCTime().String(),
		RemoteAddr: userConn.RemoteAddr(),
		TerminalId: userConn.ID(),
		Primary:    true,
		Writable:   true,
	}
	var aiClient databaseAgentInput
	if managedDB {
		aiClient, _ = userConn.(databaseAgentInput)
		if aiClient != nil {
			human, _ := actorForInput(meta)
			aiClient.SetDatabaseConfirmation(func(data []byte) bool {
				consumed, _ := policy.filterConfirmation(human, data)
				return consumed
			})
			defer aiClient.SetDatabaseConfirmation(nil)
		}
	}
	room.Broadcast(&exchange.RoomMessage{
		Event: exchange.ShareJoin,
		Meta:  meta,
	})
	if parser != nil && parser.zmodemParser != nil {
		parser.zmodemParser.FireStatusEvent = func(event zmodem.StatusEvent) {
			msg := exchange.RoomMessage{Event: exchange.ActionEvent}
			switch event {
			case zmodem.StartEvent:
				msg.Body = []byte(exchange.ZmodemStartEvent)
			case zmodem.EndEvent:
				msg.Body = []byte(exchange.ZmodemEndEvent)
			default:
				msg.Body = []byte(event)
			}
			room.Broadcast(&msg)
		}
	}
	go func() {
		framed, hasFrames := userConn.(interface {
			ReadTerminalInput([]byte) (int, int, bool, error)
		})
		inputReader, hasSource := userConn.(interface {
			ReadWithSource([]byte) (int, int, error)
		})
		var fullRead bool
		for {
			buf := make([]byte, 1024)
			var nr int
			source := model.CommandSourceManual
			// An unframed stream can leave one byte of a paste for the next read.
			fragment := fullRead
			var err1 error
			switch {
			case hasFrames:
				nr, source, fragment, err1 = framed.ReadTerminalInput(buf)
			case hasSource:
				nr, source, err1 = inputReader.ReadWithSource(buf)
			default:
				nr, err1 = userConn.Read(buf)
			}
			fullRead = nr == len(buf)
			if err1 != nil {
				logger.Errorf("Session[%s] user read err: %s", s.ID, err1)
				break
			}
			inputMeta := meta
			inputMeta.Source = source
			inputMeta.InputFragment = fragment
			msg := &exchange.RoomMessage{Event: exchange.DataEvent, Body: buf[:nr], Meta: inputMeta}
			if primaryInput == nil {
				room.Receive(msg)
			} else {
				select {
				case primaryInput <- msg:
				case <-done:
					return
				}
			}
		}
		logger.Infof("Session[%s] user read end", s.ID)
		exitSignal <- struct{}{}
	}()
	keepAliveTime := time.Duration(s.keepAliveTime) * time.Second
	keepAliveTick := time.NewTicker(keepAliveTime)
	defer keepAliveTick.Stop()
	lang := s.p.connOpts.getLang()
	var pendingOutput *exchange.RoomMessage
	var pendingWrite *sessionWriteRequest
	// Do not accept the tail of a packet stream whose beginning was rejected
	// while another writer held the editor. Entries live only until the next
	// complete input line or until the corresponding share member leaves.
	rejectedInput := make(map[databaseActor]bool)
	routeInput := func(msg *exchange.RoomMessage, fromPrimary bool) error {
		if msg == nil || msg.Meta.Primary != fromPrimary {
			return nil
		}
		actor, valid := actorForInput(msg.Meta)
		if msg.Event == exchange.ShareLeave {
			for key := range rejectedInput {
				if key.terminal == msg.Meta.TerminalId {
					delete(rejectedInput, key)
				}
			}
			if valid && policy.editorOwnedBy(actor) {
				return errors.New("the database command owner disconnected")
			}
			return nil
		}
		if msg.Event != exchange.DataEvent || len(msg.Body) == 0 {
			return nil
		}
		if !valid {
			return errors.New("invalid database input identity")
		}
		boundary := bytes.ContainsAny(msg.Body[len(msg.Body)-1:], "\r\n\x03\x04")
		if rejectedInput[actor] {
			if boundary {
				delete(rejectedInput, actor)
			}
			return nil
		}
		write, interrupt, err := policy.reserveInput(actor, msg.Body, msg.Meta.InputFragment)
		if err != nil {
			if !boundary && err != errConfirmationOwner {
				rejectedInput[actor] = true
			}
			if actor.primary && actor.source == model.CommandSourceAI && aiClient != nil {
				aiClient.CancelDatabaseAgentInput()
			}
			message := err.Error()
			switch err {
			case errConfirmationOwner:
				message = lang.T("Only the operator who submitted the command can answer this prompt.")
			case errEditorBusy:
				message = lang.T("Another operator is entering a database command. Wait for the next prompt.")
			}
			pendingOutput = &exchange.RoomMessage{Event: exchange.DataEvent, Body: []byte(utils.CharNewLine + message + utils.CharNewLine)}
			return nil
		}
		if interrupt {
			return managed.Interrupt()
		}
		if write {
			pendingWrite = &sessionWriteRequest{data: msg.Body, reserved: true}
		}
		return nil
	}
	for {
		serverOutput := srvOutChan
		databaseOutput := notices
		userOutput := userOutChan
		userMessages := directInput
		shareMessages := roomInput
		windows := winCh
		notifications := s.notifyMsgChan
		var broadcast chan<- *exchange.RoomMessage
		var writes chan<- sessionWriteRequest
		var nextWrite sessionWriteRequest
		if pendingWrite != nil {
			writes = writeRequests
			nextWrite = *pendingWrite
			userOutput = nil
			userMessages = nil
			shareMessages = nil
			windows = nil
		}
		if drainPTY != nil {
			userOutput, userMessages, shareMessages, windows, writes = nil, nil, nil, nil, nil
		}
		if pendingOutput != nil {
			// Keep only one pending message and continue handling session exit
			// while the primary subscriber is applying backpressure.
			serverOutput = nil
			databaseOutput = nil
			userOutput = nil
			userMessages = nil
			shareMessages = nil
			windows = nil
			notifications = nil
			broadcast = room.BroadcastChan()
		}
		select {
		case <-watchControl:
			watchControl = nil
			if s.ctx.Err() != nil || userConn.Context().Err() != nil {
				continue
			}
			if errors.Is(controlErr, io.EOF) || errors.Is(controlErr, commandcontrol.ErrSessionCanceled) {
				// usql can close its control fd before emitting final PTY diagnostics.
				// Stop accepting input immediately and let outstanding output drain.
				pendingWrite = nil
				drainPTY = time.After(time.Second)
				continue
			}
			s.recordSessionFinished(model.ReasonErrConnectDisconnect)
			return controlErr
		case <-drainPTY:
			s.recordSessionFinished(model.ReasonErrConnectDisconnect)
			return nil
		case msg := <-shareMessages:
			if err := routeInput(msg, false); err != nil {
				s.recordSessionFinished(model.ReasonErrConnectDisconnect)
				return err
			}
		case writes <- nextWrite:
			pendingWrite = nil
			continue
		case err := <-writeErrors:
			if errors.Is(err, errInterruptedDatabaseWrite) {
				s.disconnection(room, nil, replayRecorder, err.Error())
			} else {
				logger.Errorf("Session[%s] connection write err: %s", s.ID, err)
			}
			s.recordSessionFinished(model.ReasonErrConnectDisconnect)
			return err
		case msg, ok := <-userMessages:
			if !ok {
				s.recordSessionFinished(model.ReasonErrUserClose)
				return nil
			}
			if policy != nil {
				if err := routeInput(msg, true); err != nil {
					s.recordSessionFinished(model.ReasonErrConnectDisconnect)
					return err
				}
			} else if msg.Event == exchange.DataEvent && len(msg.Body) > 0 {
				var actor srvconn.WinRMActor
				if msg.Meta.Writable && msg.Meta.Source == model.CommandSourceManual && msg.Meta.TerminalId != "" {
					actor = srvconn.WinRMActor{ID: msg.Meta.UserId, Name: msg.Meta.User}
				}
				pendingWrite = &sessionWriteRequest{data: msg.Body, actor: actor}
			}
		case broadcast <- pendingOutput:
			pendingOutput = nil
			continue
		case <-room.Done():
			s.recordSessionFinished(model.ReasonErrConnectDisconnect)
			return
		// 检测是否超过最大空闲时间
		case now := <-tick.C:
			if s.MaxSessionTime.Before(now) {
				msg := lang.T("Session max time reached, disconnect")
				logger.Infof("Session[%s] max session time reached, disconnect", s.ID)
				s.disconnection(room, parser, replayRecorder, msg)
				s.recordSessionFinished(model.ReasonErrMaxSessionTimeout)
				return
			}

			if timestamp := s.p.backgroundActiveAt.Load(); timestamp > 0 {
				backgroundActive := time.Unix(0, timestamp)
				if backgroundActive.After(lastActiveTime) {
					lastActiveTime = backgroundActive
				}
			}
			outTime := lastActiveTime.Add(maxIdleTime)
			if now.After(outTime) {
				msg := fmt.Sprintf(lang.T("Connect idle more than %d minutes, disconnect"), s.MaxIdleTime)
				logger.Infof("Session[%s] idle more than %d minutes, disconnect", s.ID, s.MaxIdleTime)
				s.disconnection(room, parser, replayRecorder, msg)
				s.recordSessionFinished(model.ReasonErrIdleDisconnect)
				return
			}
			if s.CheckPermissionExpired(now) {
				msg := lang.T("Permission has expired, disconnect")
				logger.Infof("Session[%s] permission has expired, disconnect", s.ID)
				s.disconnection(room, parser, replayRecorder, msg)
				s.recordSessionFinished(model.ReasonErrPermissionExpired)
				return
			}
			continue
			// 手动结束
		case <-s.ctx.Done():
			adminUser := s.loadOperator()
			msg := fmt.Sprintf(lang.T("Terminated by admin %s"), adminUser)
			logger.Infof("Session[%s]: %s", s.ID, msg)
			s.disconnection(room, parser, replayRecorder, msg)
			s.recordSessionFinished(model.ReasonErrAdminTerminate)
			return
			// 监控窗口大小变化
		case win, ok := <-windows:
			if !ok {
				return
			}
			pendingWrite = &sessionWriteRequest{window: &srvconn.Windows{Width: win.Width, Height: win.Height}}
			if parser != nil {
				if err := parser.TerminalParser.Resize(win.Width, win.Height); err != nil {
					logger.Errorf("Session[%s] resize terminal parser failed: %s", s.ID, err)
				}
			}
			logger.Infof("Session[%s] Window server change: %d*%d",
				s.ID, win.Width, win.Height)
			p, _ := json.Marshal(win)
			msg := exchange.RoomMessage{
				Event: exchange.WindowsEvent,
				Body:  p,
			}
			pendingOutput = &msg
			// 经过parse处理的server数据，发给user
		case notice := <-databaseOutput:
			if data := policy.render(notice); len(data) > 0 {
				replayRecorder.Record(data)
				pendingOutput = &exchange.RoomMessage{Event: exchange.DataEvent, Body: data}
			}
		case p, ok := <-serverOutput:
			if !ok {
				s.recordSessionFinished(model.ReasonErrConnectDisconnect)
				return
			}
			if parser == nil || parser.NeedRecord() {
				replayRecorder.Record(p)
			}
			msg := exchange.RoomMessage{
				Event: exchange.DataEvent,
				Body:  p,
			}
			pendingOutput = &msg
			// 经过parse处理的user数据，发给server
		case p, ok := <-userOutput:
			if !ok {
				s.recordSessionFinished(model.ReasonErrUserClose)
				return
			}
			if len(p) > 0 {
				pendingWrite = &sessionWriteRequest{data: p}
			}

		case now := <-keepAliveTick.C:
			if now.After(lastActiveTime.Add(keepAliveTime)) {
				if err := srvConn.KeepAlive(); err != nil {
					logger.Errorf("Session[%s] srvCon keep alive err: %s", s.ID, err)
				}
			}
			continue
		case <-userConn.Context().Done():
			logger.Infof("Session[%s]: user conn context done", s.ID)
			s.recordSessionFinished(model.ReasonErrUserClose)
			return nil
		case <-exitSignal:
			logger.Debugf("Session[%s] end by exit signal", s.ID)
			s.recordSessionFinished(model.ReasonErrConnectDisconnect)
			return
		case notifyMsg := <-notifications:
			logger.Infof("Session[%s] notify event: %s", s.ID, notifyMsg.Event)
			pendingOutput = notifyMsg
			continue
		}
		lastActiveTime = time.Now()
	}
}
func (s *SwitchSession) disconnection(room *exchange.Room, parser *Parser, replayRecorder *ReplyRecorder, msg string) {
	msg = utils.WrapperWarn(msg)
	replayRecorder.Record([]byte(msg))

	roomMessage := &exchange.RoomMessage{Event: exchange.DataEvent, Body: []byte("\n\r" + msg)}
	if parser != nil && parser.zmodemParser.IsStartSession() {
		expectedSize := len(zmodem.SkipSequence) + len(zmodem.CancelSequence)
		roomMessage.Body = make([]byte, 0, expectedSize)
		roomMessage.Body = append(roomMessage.Body, zmodem.SkipSequence...)
		roomMessage.Body = append(roomMessage.Body, zmodem.CancelSequence...)
	}

	// A full output queue must not prevent an explicit session shutdown.
	select {
	case room.BroadcastChan() <- roomMessage:
	default:
	}
}

func (s *SwitchSession) recordSessionFinished(reason model.SessionLifecycleReasonErr) {
	if s.p.x11Replay != nil {
		s.cancel() // revoke X11 before the synchronous lifecycle request
	}
	s.p.SessionEndReason = reason
	logObj := model.SessionLifecycleLog{Reason: string(reason)}
	if err := s.p.jmsService.RecordSessionLifecycleLog(s.ID, model.AssetConnectFinished, logObj); err != nil {
		logger.Errorf("Session[%s] record session asset_connect_finished failed: %s", s.ID, err)
	}
}
