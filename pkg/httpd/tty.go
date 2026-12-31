package httpd

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync"

	"github.com/jumpserver/koko/pkg/srvconn"

	"github.com/gliderlabs/ssh"
	"github.com/jumpserver/koko/internal/sessiontools"
	"github.com/jumpserver/koko/pkg/auth"
	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/exchange"
	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/pkg/proxy"
	"github.com/jumpserver/koko/pkg/x11"
	"github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/model"
)

var _ Handler = (*tty)(nil)

const maxTerminalsPerWebsocket = 64

type tty struct {
	ws *UserWebsocket

	initialed bool
	wg        sync.WaitGroup

	shareInfo *ShareInfo

	K8sClients map[string]*Client
	clients    map[uint32]*Client
	nextID     uint32
	clientsMu  sync.RWMutex
}

type metricsSubscribeParams struct {
	IntervalSeconds int `json:"intervalSeconds"`
}

func (h *tty) CleanUp() {
	h.clientsMu.Lock()
	clients := make([]*Client, 0, len(h.clients))
	for _, client := range h.clients {
		clients = append(clients, client)
	}
	h.clients = nil
	h.K8sClients = nil
	h.clientsMu.Unlock()
	for _, client := range clients {
		_ = client.Close()
	}
	h.wg.Wait()
}

func (h *tty) CheckValidation() error {
	var err error
	params := h.ws.wsParams
	switch params.TargetType {
	case TargetTypeMonitor:
		return h.CheckMonitorReadPerm(h.ws.user.ID, params.TargetId)
	case TargetTypeShare:
		if _, ok := h.ws.ctx.Get(auth.ContextKeyShareRecord); !ok {
			return ErrPermissionDenied
		}
		return nil
	default:
		if h.ws.ConnectToken == nil {
			return errors.New("connect token is nil")
		}
	}
	return err
}

func (h *tty) HandleMessage(msg *Message) {
	switch msg.Type {
	case TerminalCreate:
		h.handleTerminalCreate(msg)
		return
	case MCPRequest, MCPCancel:
		h.handleMCPMessage(msg)
		return
	case TerminalInit:
		if msg.Id != h.ws.Uuid {
			logger.Errorf("Ws[%s] terminal initial unknown message id %s", h.ws.Uuid, msg.Id)
			return
		}
		if h.initialed {
			logger.Errorf("Ws[%s] terminal has been already initialed", h.ws.Uuid)
			return
		}

		connectInfo, err := h.validateAndInitSession(msg)
		if err != nil {
			return
		}

		h.initialed = true
		h.handleTerminalInit(connectInfo, "", "", "", "", h.allocateTerminalID(), "")
		return

	case TerminalK8SInit:
		if msg.Id != h.ws.Uuid {
			logger.Errorf("Ws[%s] terminal initial unknown message id %s", h.ws.Uuid, msg.Id)
			return
		}

		connectInfo, err := h.validateAndInitSession(msg)
		if err != nil {
			return
		}

		h.handleTerminalInit(
			connectInfo, msg.KubernetesId, msg.Namespace, msg.Pod, msg.Container,
			h.allocateTerminalID(), "",
		)
		return
	}

	if h.initialed || h.getClient(msg.TerminalId) != nil ||
		h.getK8sClient(msg.KubernetesId) != nil {
		h.handleTerminalMessage(msg)
	}
}

func (h *tty) allocateTerminalID() uint32 {
	h.clientsMu.Lock()
	defer h.clientsMu.Unlock()
	h.nextID++
	if h.nextID == 0 {
		h.nextID = 1
	}
	return h.nextID
}

func (h *tty) handleMCPMessage(message *Message) {
	client := h.getClient(message.TerminalId)
	if client == nil {
		sendMCPFrameError(h.ws, message, errors.New("terminal resource is unavailable"))
		return
	}
	dispatcher := client.getMCP()
	info := client.GetSessionInfo()
	if dispatcher == nil || info == nil || info.Session == nil ||
		message.ResourceSessionID != info.Session.ID {
		sendMCPFrameError(h.ws, message, errors.New("terminal tools are unavailable"))
		return
	}
	if message.Version != sessiontools.MCPProtocolVersion {
		sendMCPFrameError(h.ws, message, errors.New("unsupported MCP frame version"))
		return
	}
	var err error
	if message.Type == MCPRequest {
		err = dispatcher.HandleRequest([]byte(message.Data))
	} else {
		err = dispatcher.HandleCancel([]byte(message.Data))
	}
	if err != nil {
		sendMCPFrameError(h.ws, message, err)
	}
}

func (h *tty) getClient(terminalID uint32) *Client {
	h.clientsMu.RLock()
	defer h.clientsMu.RUnlock()
	return h.clients[terminalID]
}

func (h *tty) getK8sClient(kubernetesID string) *Client {
	h.clientsMu.RLock()
	defer h.clientsMu.RUnlock()
	return h.K8sClients[kubernetesID]
}

func (h *tty) removeClient(terminalID uint32) *Client {
	h.clientsMu.Lock()
	defer h.clientsMu.Unlock()
	client := h.clients[terminalID]
	if client == nil {
		return nil
	}
	delete(h.clients, terminalID)
	if client.KubernetesId != "" && h.K8sClients[client.KubernetesId] == client {
		delete(h.K8sClients, client.KubernetesId)
	}
	return client
}

func (h *tty) removeK8sClient(kubernetesID string) *Client {
	h.clientsMu.Lock()
	defer h.clientsMu.Unlock()
	client := h.K8sClients[kubernetesID]
	if client == nil {
		return nil
	}
	delete(h.K8sClients, kubernetesID)
	delete(h.clients, client.TerminalId)
	return client
}

func (h *tty) handleTerminalCreate(msg *Message) {
	var request terminalCreateEnvelope
	if err := json.Unmarshal([]byte(msg.Data), &request); err != nil {
		h.ws.SendMessage(&Message{
			Type: TerminalError, RequestId: msg.RequestId, Err: err.Error(),
		})
		return
	}
	h.clientsMu.RLock()
	activeTerminals := len(h.clients)
	h.clientsMu.RUnlock()
	if activeTerminals >= maxTerminalsPerWebsocket {
		h.ws.SendMessage(&Message{
			Type: TerminalError, RequestId: request.RequestID,
			Err: "terminal limit reached for this websocket",
		})
		return
	}
	terminalID := h.allocateTerminalID()
	kubernetes := request.Params.Kubernetes
	isKubernetesConnection := h.ws.ConnectToken != nil &&
		h.ws.ConnectToken.Protocol == srvconn.ProtocolK8s
	if (kubernetes.ID != "") != isKubernetesConnection {
		h.ws.SendMessage(&Message{
			Type: TerminalError, RequestId: request.RequestID,
			Err: "terminal type does not match the connection protocol",
		})
		return
	}
	if kubernetes.ID == "" {
		if h.initialed &&
			(h.ws.wsParams.TargetType == TargetTypeMonitor ||
				h.ws.wsParams.TargetType == TargetTypeShare) {
			h.ws.SendMessage(&Message{
				Type: TerminalError, RequestId: request.RequestID,
				Err: "this session type supports only one terminal",
			})
			return
		}
		h.initialed = true
	}
	connectInfo := TerminalConnectData{
		Rows: request.Params.Rows, Cols: request.Params.Cols, X11: request.Params.X11,
		X11Watch: request.Params.X11Watch,
	}
	if h.ws.wsParams.TargetType == TargetTypeShare {
		data, _ := json.Marshal(connectInfo)
		validated, err := h.validateAndInitSession(&Message{
			Data: string(data), TerminalId: terminalID,
		})
		if err != nil {
			return
		}
		connectInfo = validated
	}
	h.handleTerminalInit(
		connectInfo, kubernetes.ID, kubernetes.Namespace, kubernetes.Pod,
		kubernetes.Container, terminalID, request.RequestID,
	)
}

func (h *tty) sendCloseMessage(terminalID uint32, reason string) {
	closedMsg := Message{
		Id: h.ws.Uuid, Type: CLOSE, TerminalId: terminalID, Data: reason,
	}
	h.ws.SendMessage(&closedMsg)
}

func (h *tty) closeTerminal(client *Client, reason string) {
	// Database output is buffered. Queue the final diagnostic before CLOSE.
	client.flushBuffer()
	h.removeClient(client.TerminalId)
	h.sendCloseMessage(client.TerminalId, reason)
}

func (h *tty) sendK8SCloseMessage(client *Client) {
	if client == nil {
		return
	}
	closedMsg := Message{
		Id:           h.ws.Uuid,
		Type:         K8SClose,
		TerminalId:   client.TerminalId,
		KubernetesId: client.KubernetesId,
	}
	h.ws.SendMessage(&closedMsg)
}

func (h *tty) sendSessionMessage(data string, KubernetesId string, terminalID uint32) {
	msg := Message{
		Id:           h.ws.Uuid,
		Type:         TerminalSession,
		Data:         data,
		TerminalId:   terminalID,
		KubernetesId: KubernetesId,
	}
	h.ws.SendMessage(&msg)
}

func (h *tty) validateAndInitSession(msg *Message) (TerminalConnectData, error) {
	var connectInfo TerminalConnectData
	err := json.Unmarshal([]byte(msg.Data), &connectInfo)
	if err != nil {
		logger.Errorf("Ws[%s] terminal initial message data unmarshal err: %s",
			h.ws.Uuid, err)
		return connectInfo, err
	}

	params := h.ws.wsParams

	if params.TargetType == TargetTypeShare {
		value, ok := h.ws.ctx.Get(auth.ContextKeyShareRecord)
		if !ok {
			h.sendCloseMessage(msg.TerminalId, "connect_failed")
			return connectInfo, ErrPermissionDenied
		}
		h.shareInfo = &ShareInfo{Record: value.(model.ShareRecord)}
		sessionDetail, err3 := h.ws.apiClient.GetSessionById(h.shareInfo.Record.Session.ID)
		if err3 != nil {
			logger.Errorf("Ws[%s] terminal get session %s err: %s",
				h.ws.Uuid, h.shareInfo.Record.Session.ID, err3)
			h.ws.SendErrMessage(err3.Error())
			_ = h.ws.conn.Close()
			return connectInfo, err3
		}
		sessionInfo := proxy.SessionInfo{
			Session: &sessionDetail,
		}
		data, _ := json.Marshal(sessionInfo)
		h.sendSessionMessage(string(data), msg.KubernetesId, msg.TerminalId)
	}
	return connectInfo, nil
}

func (h *tty) handleTerminalInit(
	connectInfo TerminalConnectData,
	KubernetesId, namespace, pod, container string,
	terminalID uint32, requestID string,
) {
	win := ssh.Window{
		Width:  connectInfo.Cols,
		Height: connectInfo.Rows,
	}
	userR, userW := net.Pipe()
	ctx, cancel := context.WithCancel(h.ws.ctx.Request.Context())
	client := &Client{
		WinChan: make(chan ssh.Window, 100), Conn: h.ws,
		UserRead: userR, UserWrite: userW,
		ctx: ctx, cancel: cancel,
		pty:          ssh.Pty{Term: "xterm", Window: win},
		KubernetesId: KubernetesId, Namespace: namespace,
		Pod: pod, Container: container, TerminalId: terminalID,
	}
	if connectInfo.X11 && h.supportsX11() {
		client.display = &x11.Web{Clipboard: x11Clipboard(h.ws.ConnectToken), Send: func(data []byte) {
			h.ws.SendMessage(&Message{Type: TerminalX11, TerminalId: terminalID, Raw: data})
		}}
		client.ctx = x11.WithWeb(ctx, client.display)
	} else if requestID != "" && connectInfo.X11Watch && h.supportsX11Watch() {
		// Shares and monitors each have a single terminal. Its writer starts
		// draining frames only after sending the created acknowledgement.
		h.ws.x11Frames = make(chan *Message, 1)
	}
	h.clientsMu.Lock()
	if h.clients == nil {
		h.clients = make(map[uint32]*Client)
	}
	h.clients[terminalID] = client
	if KubernetesId != "" {
		if h.K8sClients == nil {
			h.K8sClients = make(map[string]*Client)
		}
		h.K8sClients[KubernetesId] = client
	}
	h.clientsMu.Unlock()
	if requestID != "" {
		created, _ := json.Marshal(map[string]any{
			"success": true, "requestId": requestID,
		})
		h.ws.SendMessage(&Message{
			Type: "created", TerminalId: terminalID,
			RequestId: requestID, Data: string(created),
		})
	}

	h.wg.Add(1)
	go h.proxy(&h.wg, client)
}

func x11Clipboard(token *model.ConnectToken) x11.Clipboard {
	access := x11.Clipboard{Copy: token.Actions.EnableCopy(), Paste: token.Actions.EnablePaste()}
	for _, action := range token.Actions {
		if action.Value == model.ActionALL {
			access.Copy, access.Paste = true, true
			break
		}
	}
	if policy := token.ClipboardPolicy; policy != nil {
		if policy.Copy != nil {
			access.Copy = access.Copy && policy.Copy.Enabled
		}
		if policy.Paste != nil {
			access.Paste = access.Paste && policy.Paste.Enabled
			if policy.Paste.ACLAction != nil {
				access.PasteLimit = policy.Paste.TextLimit
			}
		}
	}
	return access
}

func (h *tty) supportsX11() bool {
	return h.ws.envelopeProtocol && h.ws.ConnectToken != nil && h.ws.ConnectToken.Protocol == srvconn.ProtocolSSH &&
		h.ws.wsParams.TargetType != TargetTypeShare && h.ws.wsParams.TargetType != TargetTypeMonitor &&
		config.GetConf().EnableX11Forward
}

func (h *tty) supportsX11Watch() bool {
	target := h.ws.wsParams.TargetType
	return h.ws.envelopeProtocol && (target == TargetTypeShare || target == TargetTypeMonitor) &&
		config.GetConf().EnableX11Forward
}

func (h *tty) WebsocketCapabilities() map[string]any {
	return map[string]any{"x11": h.supportsX11(), "x11Watch": h.supportsX11Watch()}
}

func (h *tty) handleTerminalMessage(msg *Message) {
	switch msg.Type {
	case TerminalX11:
		if client := h.getClient(msg.TerminalId); client != nil && client.display != nil {
			client.display.Input(msg.Raw)
		}
	case TerminalData, TerminalBinary:
		data := getDataBytes(msg)
		if client := h.getClient(msg.TerminalId); client != nil {
			client.WriteData(data)
		}
	case TerminalResize, TerminalK8SResize:
		h.handleResize(msg)
	case TerminalK8SData, TerminalK8SBinary:
		h.handleK8SMessage(msg)
	case TerminalShare:
		var shareData ShareRequestParams

		err := json.Unmarshal([]byte(msg.Data), &shareData)
		if err != nil {
			logger.Errorf("Ws[%s] message(%s) data unmarshal err: %s", h.ws.Uuid,
				msg.Type, msg.Data)
			return
		}
		logger.Debugf("Ws[%s] receive share request %s", h.ws.Uuid, msg.Data)
		go h.createShareSession(msg.TerminalId, &shareData)
		return
	case TerminalGetShareUser:
		var query GetUserParams
		err := json.Unmarshal([]byte(msg.Data), &query)
		if err != nil {
			logger.Errorf("Ws[%s] message(%s) data unmarshal err: %s", h.ws.Uuid,
				msg.Type, msg.Data)
			return
		}
		logger.Debugf("Ws[%s] receive share request %s", h.ws.Uuid, msg.Data)
		go h.getShareUserInfo(msg.TerminalId, query)
		return
	case TerminalShareUserRemove:
		var query RemoveSharingUserParams
		err := json.Unmarshal([]byte(msg.Data), &query)
		if err != nil {
			logger.Errorf("Ws[%s] message(%s) data unmarshal err: %s", h.ws.Uuid,
				msg.Type, msg.Data)
			return
		}
		logger.Debugf("Ws[%s] receive share remove user request %s", h.ws.Uuid, msg.Data)
		go h.removeShareUser(&query)
		return
	case TerminalSyncUserPreference:
		var preference UserKoKoPreferenceParam
		err := json.Unmarshal([]byte(msg.Data), &preference)
		if err != nil {
			logger.Errorf("Ws[%s] message(%s) data unmarshal err: %s", h.ws.Uuid,
				msg.Type, msg.Data)
			return
		}
		logger.Debugf("Ws[%s] receive sync user preference request %s", h.ws.Uuid, msg.Data)
		go h.syncUserPreference(msg.TerminalId, &preference)
		return
	case TerminalMetricsSubscribe:
		client := h.getClient(msg.TerminalId)
		if client == nil {
			return
		}
		var params metricsSubscribeParams
		if msg.Data != "" {
			_ = json.Unmarshal([]byte(msg.Data), &params)
		}
		client.startMetrics(params.IntervalSeconds)
		return
	case TerminalMetricsUnsubscribe:
		if client := h.getClient(msg.TerminalId); client != nil {
			client.unsubscribeMetrics()
		}
		return
	case TerminalLatencyPing:
		if h.getClient(msg.TerminalId) != nil {
			h.ws.SendMessage(&Message{
				Type: TerminalLatencyPong, TerminalId: msg.TerminalId, Data: msg.Data,
			})
		}
		return
	case CLOSE:
		if client := h.removeClient(msg.TerminalId); client != nil {
			_ = client.Close()
		}
	case K8SClose:
		if k8sClient := h.removeK8sClient(msg.KubernetesId); k8sClient != nil {
			_ = k8sClient.Close()
		}
	default:
		logger.Infof("Ws[%s] handle unknown message(%s) data %s", h.ws.Uuid,
			msg.Type, msg.Data)
	}
}

func getDataBytes(msg *Message) []byte {
	if msg.Type == TerminalData || msg.Type == TerminalK8SData {
		return []byte(msg.Data)
	}
	return msg.Raw
}

func (h *tty) handleK8SMessage(msg *Message) {
	if k8sClient := h.getK8sClient(msg.KubernetesId); k8sClient != nil {
		k8sClient.WriteData(getDataBytes(msg))
	}
}

func (h *tty) handleResize(msg *Message) {
	var size WindowSize
	err := json.Unmarshal([]byte(msg.Data), &size)
	if err != nil {
		logger.Errorf("Ws[%s] message(%s) data unmarshal err: %s", h.ws.Uuid, msg.Type, msg.Data)
		return
	}
	if msg.Type == TerminalResize {
		if client := h.getClient(msg.TerminalId); client != nil {
			client.SetWinSize(ssh.Window{Width: size.Cols, Height: size.Rows})
		}
	} else if msg.Type == TerminalK8SResize {
		if k8sClient := h.getK8sClient(msg.KubernetesId); k8sClient != nil {
			k8sClient.SetWinSize(ssh.Window{Width: size.Cols, Height: size.Rows})
		}
	}
}

func (h *tty) removeShareUser(query *RemoveSharingUserParams) {
	if room := exchange.GetRoom(query.SessionId); room != nil {
		var data = make(map[string]interface{})
		data["primary_user"] = h.ws.user.String()
		data["share_user"] = query.UserMeta.User
		data["terminal_id"] = query.UserMeta.TerminalId
		body, _ := json.Marshal(data)
		room.Broadcast(&exchange.RoomMessage{
			Event: exchange.ShareRemoveUser,
			Body:  body,
			Meta:  query.UserMeta,
		})
	}
}

func (h *tty) syncUserPreference(terminalID uint32, preference *UserKoKoPreferenceParam) {
	/*
		{"basic":{"file_name_conflict_resolution":"replace","terminal_theme_name":"Flat"}}
	*/
	reqCookies := h.ws.ctx.Request.Cookies()
	var cookies = make(map[string]string)
	for _, cookie := range reqCookies {
		cookies[cookie.Name] = cookie.Value
	}
	data := model.UserKokoPreference{
		Basic: model.KokoBasic{
			ThemeName: preference.ThemeName,
		},
	}
	var msg struct {
		EventName string `json:"event_name"`
	}
	msg.EventName = "sync_user_preference"
	errMsg := ""
	err := h.ws.apiClient.SyncUserKokoPreference(cookies, data)
	if err != nil {
		logger.Errorf("Ws[%s] sync user preference err: %s", h.ws.Uuid, err)
		errMsg = err.Error()
	}
	msgNotify, _ := json.Marshal(msg)

	h.ws.SendMessage(&Message{
		Id: h.ws.Uuid, Type: MessageNotify, Data: string(msgNotify),
		Err: errMsg, TerminalId: terminalID,
	})

}

func (h *tty) createShareSession(terminalID uint32, shareData *ShareRequestParams) {
	// 创建 共享连接
	res, err := h.handleShareRequest(shareData)
	if err != nil {
		logger.Errorf("Ws[%s] handle share request err: %s", h.ws.Uuid, err)
	}
	data, _ := json.Marshal(res)
	h.ws.SendMessage(&Message{
		Id: h.ws.Uuid, Type: TerminalShare, Data: string(data),
		TerminalId: terminalID,
	})
}

func (h *tty) getShareUserInfo(terminalID uint32, query GetUserParams) {
	client := h.getClient(terminalID)
	if client == nil {
		logger.Errorf("Ws[%s] get share User info without sessioninfo", h.ws.Uuid)
		return
	}
	sessionInfo := client.GetSessionInfo()
	if sessionInfo == nil || sessionInfo.Perms == nil {
		logger.Errorf("Ws[%s] get share User info without permissions", h.ws.Uuid)
		return
	}
	if !sessionInfo.Perms.EnableShare() {
		logger.Errorf("Ws[%s] get share User info without permissions", h.ws.Uuid)
		return
	}
	shareUserResp, err := h.ws.apiClient.GetSuggestionUsers(query.Query)
	if err != nil {
		logger.Error(err)
		return
	}
	data, _ := json.Marshal(shareUserResp)
	h.ws.SendMessage(&Message{
		Id: h.ws.Uuid, Type: TerminalGetShareUser, Data: string(data),
		TerminalId: terminalID,
	})
}

func (h *tty) handleShareRequest(data *ShareRequestParams) (res ShareResponse, err error) {
	client := h.ws.apiClient.Copy()
	client.SetHeader("X-JMS-SHARE-COMPONENT", "koko")
	shareResp, err := client.CreateShareRoom(data.SharingSessionRequest)
	if err != nil {
		logger.Error(err)
		return res, err
	}
	res.ShareId = shareResp.ID
	res.Code = shareResp.Code
	return
}

func (h *tty) getK8sContainerInfo(client *Client) *proxy.ContainerInfo {
	pod := client.Pod
	namespace := client.Namespace
	container := client.Container
	if pod == "" || namespace == "" || container == "" {
		return nil
	}
	info := proxy.ContainerInfo{
		PodName:   pod,
		Namespace: namespace,
		Container: container,
	}
	return &info
}

func (h *tty) getConnectionParams() *proxy.ConnectionParams {
	wsParams := h.ws.wsParams
	disableAutoHash := wsParams.DisableAutoHash
	if disableAutoHash == "" {
		return nil
	}
	params := proxy.ConnectionParams{
		DisableMySQLAutoHash: true,
	}
	return &params
}

func (h *tty) proxy(wg *sync.WaitGroup, client *Client) {
	defer wg.Done()
	defer client.cancel()
	params := h.ws.wsParams
	closeReason := "session_closed"
	switch params.TargetType {
	case TargetTypeMonitor:
		h.Monitor(client, params.TargetId)
	case TargetTypeShare:
		roomID := h.shareInfo.Record.Session.ID
		h.JoinRoom(client, roomID)
	default:
		connectToken := h.ws.ConnectToken
		proxyOpts := make([]proxy.ConnectionOption, 0, 10)
		proxyOpts = append(proxyOpts, proxy.ConnectTokenAuthInfo(connectToken))
		proxyOpts = append(proxyOpts, proxy.ConnectI18nLang(h.ws.langCode))
		proxyOpts = append(proxyOpts, proxy.ConnectParams(h.getConnectionParams()))
		proxyOpts = append(proxyOpts, proxy.ConnectContainer(h.getK8sContainerInfo(client)))
		srv, err := proxy.NewServer(client, h.ws.apiClient, proxyOpts...)
		if err != nil {
			logger.Errorf("Create proxy server failed: %s", err)
			h.closeTerminal(client, "connect_failed")
			return
		}
		toolController, toolErr := newTerminalToolController(client, h.ws, srv)
		if toolErr != nil {
			logger.Errorf("Terminal %d tools unavailable: %s", client.TerminalId, toolErr)
		}
		if toolController != nil {
			defer toolController.Close()
		}
		fileCtx, stopFiles := context.WithCancel(client.Context())
		var sftpParent string
		srv.OnSessionInfo = func(info *proxy.SessionInfo) {
			info.SFTPParent = sftpParent
			client.SetSessionInfo(info)
			h.sendSessionMessage(
				marshalTerminalSessionInfo(info), client.KubernetesId, client.TerminalId,
			)
			if toolController != nil {
				toolController.setResourceSession(info)
			}
		}
		client.configureMetrics(srv.SupportsBackgroundExecution(), srv.CheckBackgroundExecution)
		srv.OnSSHClient = func(sshClient *srvconn.SSHClient) {
			sftpParent = registerTerminalSFTP(fileCtx, connectToken, sshClient)
			client.setMetricsSSHClient(sshClient)
			if toolController != nil {
				toolController.attachSSH(sshClient)
			}
		}
		srv.OnWinRMConnection = func(conn *srvconn.WinRMConnection) {
			if toolController != nil {
				toolController.attachWinRM(conn)
			}
		}
		srv.Proxy()
		stopFiles()
		if sftpParent != "" {
			terminalSFTPSessions.Delete(sftpParent)
		}
		closeReason = string(srv.SessionEndReason)
		srv.CloseBackgroundRecorder()
	}

	if params.TargetType == srvconn.ProtocolK8s {
		h.removeClient(client.TerminalId)
		h.sendK8SCloseMessage(client)
		return
	}
	h.closeTerminal(client, closeReason)
	logger.Info("Ws tty proxy end")
}

func (h *tty) CheckMonitorReadPerm(uerId, roomId string) error {
	ret, err := h.ws.apiClient.ValidateJoinSessionPermission(uerId, roomId)
	if err != nil {
		logger.Errorf("Create share room %s failed: %s", roomId, err)
		return ErrPermissionDenied
	}
	if !ret.Ok {
		return ErrPermissionDenied
	}
	return nil
}

/*
	1. ask join room id (session id)
	2. room receive msg send to client
	3. client emit msg to room
*/

func (h *tty) JoinRoom(c *Client, roomID string) {
	defer h.ws.conn.Close()
	user := h.ws.user
	writable := h.shareInfo.Record.Writeable()
	meta := exchange.MetaMessage{
		UserId:     user.ID,
		User:       user.String(),
		Created:    common.NewNowUTCTime().String(),
		RemoteAddr: c.RemoteAddr(),
		TerminalId: h.ws.Uuid,
		Primary:    false,
		Writable:   writable,
		Source:     model.CommandSourceManual,
	}
	if room := exchange.GetRoom(roomID); room != nil {
		unsubscribe := c.subscribeRoom(room)
		defer unsubscribe()
		room.Broadcast(&exchange.RoomMessage{
			Event: exchange.ShareJoin,
			Body:  nil,
			Meta:  meta,
		})
		logObj := model.SessionLifecycleLog{User: h.ws.user.String()}
		h.ws.RecordLifecycleLog(roomID, model.UserJoinSession, logObj)
		for {
			buf := make([]byte, 1024)
			nr, source, fragment, err := c.ReadTerminalInput(buf)
			if nr > 0 && writable {
				inputMeta := meta
				inputMeta.Source = source
				inputMeta.InputFragment = fragment
				room.Receive(&exchange.RoomMessage{
					Event: exchange.DataEvent, Body: buf[:nr],
					Meta: inputMeta})
			}
			if err != nil {
				logger.Error(err)
				break
			}
		}
		room.Broadcast(&exchange.RoomMessage{
			Event: exchange.ShareLeave,
			Body:  nil,
			Meta:  meta,
		})
		h.ws.RecordLifecycleLog(roomID, model.UserLeaveSession, logObj)
		logger.Infof("Conn[%s] user read end", c.ID())
	} else {
		h.ws.SendErrMessage("Shared session is unavailable")
	}
}

func (h *tty) Monitor(c *Client, roomID string) {
	if room := exchange.GetRoom(roomID); room != nil {
		unsubscribe := c.subscribeRoom(room)
		defer unsubscribe()
		logObj := model.SessionLifecycleLog{User: h.ws.user.String()}
		h.ws.RecordLifecycleLog(roomID, model.AdminJoinMonitor, logObj)
		for {
			buf := make([]byte, 1024)
			_, err := c.Read(buf)
			if err != nil {
				logger.Error(err)
				break
			}
			logger.Debugf("Conn[%s] user monitor", c.ID())
		}
		logger.Infof("Conn[%s] user read end", c.ID())
		h.ws.RecordLifecycleLog(roomID, model.AdminExitMonitor, logObj)
	}
}
