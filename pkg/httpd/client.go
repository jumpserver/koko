package httpd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"sync"
	"time"

	"github.com/gliderlabs/ssh"
	"github.com/jumpserver/koko/sdk-go/model"

	"github.com/jumpserver/koko/internal/sessiontools"
	"github.com/jumpserver/koko/pkg/exchange"
	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/pkg/proxy"
	"github.com/jumpserver/koko/pkg/x11"
)

const sessionReadyIdle = 500 * time.Millisecond

type inputSource struct {
	fragmented bool
	remaining  int
	source     int
}

type Client struct {
	WinChan   chan ssh.Window
	UserRead  io.ReadCloser
	UserWrite net.Conn
	Conn      *UserWebsocket
	pty       ssh.Pty
	ctx       context.Context
	cancel    context.CancelFunc

	sync.Mutex
	closeOnce sync.Once
	sessionMu sync.RWMutex

	// 用于防抖处理
	buffer      bytes.Buffer
	bufferMutex sync.Mutex
	timer       *time.Timer

	readyMu    sync.Mutex
	readyArmed bool
	readySent  bool
	readyTimer *time.Timer

	KubernetesId string
	TerminalId   uint32
	Namespace    string
	Pod          string
	Container    string
	SessionInfo  *proxy.SessionInfo
	mcpMu        sync.RWMutex
	mcp          *sessiontools.MCPDispatcher
	mcpClosed    bool
	inputMu      sync.Mutex
	inputCancel  context.CancelFunc
	userWriteMu  sync.Mutex
	inputWriting bool
	inputWriteMu sync.Mutex
	inputSources []*inputSource
	metrics      clientMetrics
	display      *x11.Web
	stopX11Watch func()
	observerMu   sync.RWMutex
	observer     *sessiontools.TerminalObserver

	databaseConfirmation func([]byte) bool // protected by inputMu
}

func (c *Client) SetSessionInfo(info *proxy.SessionInfo) {
	c.sessionMu.Lock()
	c.SessionInfo = info
	c.sessionMu.Unlock()
	c.armSessionReady()
}

func (c *Client) armSessionReady() {
	c.readyMu.Lock()
	defer c.readyMu.Unlock()
	if c.readySent {
		return
	}
	c.readyArmed = true
	c.resetSessionReadyTimerLocked()
}

func (c *Client) noteSessionOutput() {
	c.readyMu.Lock()
	defer c.readyMu.Unlock()
	if !c.readyArmed || c.readySent {
		return
	}
	c.resetSessionReadyTimerLocked()
}

func (c *Client) resetSessionReadyTimerLocked() {
	if c.readyTimer != nil {
		c.readyTimer.Stop()
	}
	c.readyTimer = time.AfterFunc(sessionReadyIdle, c.fireSessionReady)
}

func (c *Client) fireSessionReady() {
	c.readyMu.Lock()
	if !c.readyArmed || c.readySent {
		c.readyMu.Unlock()
		return
	}
	c.readySent = true
	c.readyArmed = false
	if c.readyTimer != nil {
		c.readyTimer.Stop()
		c.readyTimer = nil
	}
	c.readyMu.Unlock()
	c.Conn.SendMessage(&Message{
		Id:           c.Conn.Uuid,
		Type:         TerminalReady,
		TerminalId:   c.TerminalId,
		KubernetesId: c.KubernetesId,
	})
}

func (c *Client) stopSessionReady() {
	c.readyMu.Lock()
	defer c.readyMu.Unlock()
	c.readyArmed = false
	if c.readyTimer != nil {
		c.readyTimer.Stop()
		c.readyTimer = nil
	}
}

func (c *Client) GetSessionInfo() *proxy.SessionInfo {
	c.sessionMu.RLock()
	defer c.sessionMu.RUnlock()
	return c.SessionInfo
}

func (c *Client) WinCh() <-chan ssh.Window {
	return c.WinChan
}

func (c *Client) LoginFrom() string {
	return "WT"
}

func (c *Client) RemoteAddr() string {
	return c.Conn.ClientIP()
}

func (c *Client) Read(p []byte) (n int, err error) {
	n, _, err = c.ReadWithSource(p)
	return n, err
}

func (c *Client) ReadWithSource(p []byte) (int, int, error) {
	n, source, _, err := c.ReadTerminalInput(p)
	return n, source, err
}

// ReadTerminalInput preserves the WebSocket input boundary across short pipe reads.
func (c *Client) ReadTerminalInput(p []byte) (int, int, bool, error) {
	c.Lock()
	defer c.Unlock()
	// A viewer can leave while its room subscription is being established.
	// Close replaces the pipe, so don't wait on the replacement.
	if c.ctx != nil && c.ctx.Err() != nil {
		return 0, model.CommandSourceManual, false, io.EOF
	}
	n, err := c.UserRead.Read(p)
	source := model.CommandSourceManual
	var fragment bool
	c.inputMu.Lock()
	if n > 0 && len(c.inputSources) > 0 {
		input := c.inputSources[0]
		source = input.source
		fragment = input.fragmented || n < input.remaining
		input.fragmented = fragment
		input.remaining -= n
		c.trimInputSources()
	}
	c.inputMu.Unlock()
	return n, source, fragment, err
}

// 向客户端发送数据进行1毫秒的防抖处理
func (c *Client) Write(p []byte) (n int, err error) {
	c.observerMu.RLock()
	observer := c.observer
	c.observerMu.RUnlock()
	if observer != nil {
		observer.Feed(p)
	}
	category := ""
	connectToken := c.Conn.ConnectToken
	if connectToken != nil {
		category = connectToken.Platform.Category.Value
	}

	if category == "database" {
		c.bufferMutex.Lock()
		c.buffer.Write(p)
		if c.timer == nil {
			c.timer = time.AfterFunc(time.Millisecond, c.flushBuffer)
		}
		c.bufferMutex.Unlock()
		return len(p), nil

	}

	messageType := TerminalBinary
	if c.KubernetesId != "" {
		messageType = TerminalK8SBinary
	}

	msg := Message{
		Id:           c.Conn.Uuid,
		Type:         messageType,
		Raw:          p,
		TerminalId:   c.TerminalId,
		KubernetesId: c.KubernetesId,
	}
	c.Conn.SendMessage(&msg)
	c.noteSessionOutput()
	return len(p), nil
}

func (c *Client) flushBuffer() {
	c.bufferMutex.Lock()
	defer c.bufferMutex.Unlock()

	if c.buffer.Len() > 0 {
		msg := Message{
			Id:         c.Conn.Uuid,
			Type:       TerminalBinary,
			Raw:        bytes.Clone(c.buffer.Bytes()),
			TerminalId: c.TerminalId,
		}
		c.Conn.SendMessage(&msg)
		c.buffer.Reset()
		c.noteSessionOutput()
	}

	if c.buffer.Len() == 0 && c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
}

func (c *Client) Pty() ssh.Pty {
	return c.pty
}

func (c *Client) Close() (err error) {
	c.closeOnce.Do(func() {
		c.cancel()
		c.stopSessionReady()
		_ = c.UserRead.Close()
		_ = c.UserWrite.Close()
		c.closeClientMCP()
		c.closeTerminalObserver()
		c.stopMetrics()
		c.initPipe()
	})
	return err
}

func (c *Client) initPipe() {
	c.Lock()
	defer c.Unlock()
	c.inputMu.Lock()
	defer c.inputMu.Unlock()
	c.UserRead, c.UserWrite = net.Pipe()
	c.inputSources = nil
}

func (c *Client) SetWinSize(size ssh.Window) {
	c.observerMu.RLock()
	observer := c.observer
	c.observerMu.RUnlock()
	if observer != nil {
		observer.Resize(int(size.Width), int(size.Height))
	}
	select {
	case c.WinChan <- size:
	default:
	}
}

func (c *Client) setMCP(dispatcher *sessiontools.MCPDispatcher) bool {
	c.mcpMu.Lock()
	defer c.mcpMu.Unlock()
	if c.mcpClosed || c.mcp != nil || dispatcher == nil {
		return false
	}
	c.mcp = dispatcher
	return true
}

func (c *Client) getMCP() *sessiontools.MCPDispatcher {
	c.mcpMu.RLock()
	defer c.mcpMu.RUnlock()
	return c.mcp
}

func (c *Client) closeMCP() {
	c.mcpMu.Lock()
	dispatcher := c.mcp
	c.mcp = nil
	c.mcpMu.Unlock()
	if dispatcher != nil {
		dispatcher.Close()
	}
}

func (c *Client) closeClientMCP() {
	c.mcpMu.Lock()
	c.mcpClosed = true
	dispatcher := c.mcp
	c.mcp = nil
	c.mcpMu.Unlock()
	if dispatcher != nil {
		dispatcher.Close()
	}
}

func (c *Client) ID() string {
	return c.Conn.Uuid
}

func (c *Client) WriteData(p []byte) {
	c.userWriteMu.Lock()
	defer c.userWriteMu.Unlock()
	c.inputMu.Lock()
	if c.ctx != nil && c.ctx.Err() != nil {
		c.inputMu.Unlock()
		return
	}
	if c.inputCancel != nil {
		cancel, confirm := c.inputCancel, c.databaseConfirmation
		c.inputMu.Unlock()
		if confirm != nil && confirm(p) {
			return
		}
		if len(p) == 1 && p[0] == 3 {
			cancel()
		}
		return
	}
	c.inputWriting = true
	writer := c.UserWrite
	c.inputMu.Unlock()
	defer func() {
		c.inputMu.Lock()
		c.inputWriting = false
		c.inputMu.Unlock()
	}()
	_, _ = c.writeInput(writer, p, model.CommandSourceManual)
}

// An active AI PTY call normally owns the keyboard. A native approval can
// accept the owner's human answer directly, without forwarding it to the child.
func (c *Client) SetDatabaseConfirmation(consume func([]byte) bool) {
	c.inputMu.Lock()
	defer c.inputMu.Unlock()
	c.databaseConfirmation = consume
}

func (c *Client) CancelDatabaseAgentInput() {
	c.inputMu.Lock()
	defer c.inputMu.Unlock()
	if c.inputCancel != nil {
		c.inputCancel()
	}
}

func (c *Client) WriteAgentToolData(ctx context.Context, p []byte) error {
	_, err := c.writeAgentToolData(ctx, p)
	return err
}

func (c *Client) writeAgentToolData(ctx context.Context, p []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	c.inputMu.Lock()
	writer := c.UserWrite
	c.inputMu.Unlock()
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = writer.SetWriteDeadline(time.Now())
		close(done)
	})
	defer func() {
		if !stop() {
			<-done
		}
		_ = writer.SetWriteDeadline(time.Time{})
	}()
	n, err := c.writeInput(writer, p, model.CommandSourceAI)
	if ctx.Err() != nil {
		return n, ctx.Err()
	}
	return n, err
}

func (c *Client) writeInput(writer net.Conn, p []byte, source int) (int, error) {
	// Keep source records in pipe write order, including partially cancelled writes.
	c.inputWriteMu.Lock()
	defer c.inputWriteMu.Unlock()
	input := &inputSource{remaining: len(p), source: source}
	c.inputMu.Lock()
	if len(p) > 0 {
		c.inputSources = append(c.inputSources, input)
	}
	c.inputMu.Unlock()
	n, err := writer.Write(p)
	c.inputMu.Lock()
	input.remaining -= len(p) - n
	c.trimInputSources()
	c.inputMu.Unlock()
	return n, err
}

// trimInputSources is called with inputMu held.
func (c *Client) trimInputSources() {
	for len(c.inputSources) > 0 && c.inputSources[0].remaining == 0 {
		c.inputSources[0] = nil
		c.inputSources = c.inputSources[1:]
	}
}

func (c *Client) closeInput() {
	c.inputMu.Lock()
	writer := c.UserWrite
	c.inputMu.Unlock()
	c.cancel()
	_ = writer.Close()
}

func (c *Client) setInputLock(cancel context.CancelFunc) bool {
	c.inputMu.Lock()
	defer c.inputMu.Unlock()
	if cancel != nil && (c.inputCancel != nil || c.inputWriting) {
		return false
	}
	c.inputCancel = cancel
	return true
}

func (c *Client) setTerminalObserver(observer *sessiontools.TerminalObserver) bool {
	c.observerMu.Lock()
	defer c.observerMu.Unlock()
	if c.observer != nil || observer == nil {
		return false
	}
	c.observer = observer
	return true
}

func (c *Client) getTerminalObserver() *sessiontools.TerminalObserver {
	c.observerMu.RLock()
	defer c.observerMu.RUnlock()
	return c.observer
}

func (c *Client) closeTerminalObserver() {
	c.observerMu.Lock()
	observer := c.observer
	c.observer = nil
	c.observerMu.Unlock()
	if observer != nil {
		_ = observer.Close()
	}
}

func (c *Client) Context() context.Context {
	return c.ctx
}

func (c *Client) subscribeRoom(room *exchange.Room) func() {
	conn := exchange.WrapperUserCon(c)
	if c.Conn.x11Frames != nil {
		unwatch := room.WatchX11(c.queueX11Frame)
		c.stopX11Watch = sync.OnceFunc(func() {
			unwatch()
			c.queueX11Frame(nil)
		})
		context.AfterFunc(c.ctx, c.stopX11Watch)
	}
	room.Subscribe(conn)
	return func() {
		if c.stopX11Watch != nil {
			c.stopX11Watch()
		}
		room.UnSubscribe(conn)
	}
}

// The room serializes publications. A slow viewer only needs the newest JPEG.
func (c *Client) queueX11Frame(frame []byte) {
	frames := c.Conn.x11Frames
	select {
	case <-frames:
	default:
	}
	frames <- &Message{Type: TerminalX11Frame, TerminalId: c.TerminalId, Raw: frame}
}

func (c *Client) HandleRoomEvent(event string, roomMsg *exchange.RoomMessage) {
	var (
		msgType string
		msgData string
	)
	switch event {
	case exchange.ShareJoin:
		msgType = TerminalShareJoin
		data, _ := json.Marshal(roomMsg.Meta)
		msgData = string(data)
	case exchange.ShareLeave:
		msgType = TerminalShareLeave
		data, _ := json.Marshal(roomMsg.Meta)
		msgData = string(data)
	case exchange.ShareUsers:
		msgType = TerminalShareUsers
		msgData = string(roomMsg.Body)
	case exchange.WindowsEvent:
		msgType = TerminalResize
		msgData = string(roomMsg.Body)
	case exchange.ActionEvent:
		msgType = TerminalAction
		msgData = string(roomMsg.Body)
	case exchange.ShareRemoveUser:
		msgType = TerminalShareUserRemove
		meta := roomMsg.Meta
		if meta.TerminalId != c.Conn.Uuid {
			logger.Debugf("Remove share user Ignore not self: %+v", meta.User)
			return
		}
		if c.stopX11Watch != nil {
			c.stopX11Watch()
		}
		logger.Infof("Remove share user self: %+v", meta.User)
		msgData = string(roomMsg.Body)
	case exchange.PauseEvent:
		msgType = TerminalSessionPause
		msgData = string(roomMsg.Body)
		logger.Debugf("Pause terminal session : %+v", roomMsg)
	case exchange.ResumeEvent:
		msgType = TerminalSessionResume
		msgData = string(roomMsg.Body)
		logger.Debugf("Resume terminal session : %+v", roomMsg)
	case exchange.PermValidEvent:
		msgType = TerminalPermValid
		msgData = string(roomMsg.Body)
		logger.Debugf("Terminal perm is valid : %+v", roomMsg)
	case exchange.PermExpiredEvent:
		msgType = TerminalPermExpired
		msgData = string(roomMsg.Body)
		logger.Debugf("Terminal perm is expired : %+v", roomMsg)
	default:
		logger.Infof("unsupported room msg %+v", roomMsg)
		return
	}
	var msg = Message{
		Id:           c.Conn.Uuid,
		Type:         msgType,
		Data:         msgData,
		TerminalId:   c.TerminalId,
		KubernetesId: c.KubernetesId,
	}
	c.Conn.SendMessage(&msg)
}
