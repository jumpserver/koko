package httpd

import (
	"time"

	"github.com/jumpserver/koko/pkg/exchange"

	"github.com/jumpserver/koko/sdk-go/model"
)

type Message struct {
	Id                string `json:"id"`
	Type              string `json:"type"`
	Version           int    `json:"version,omitempty"`
	ResourceSessionID string `json:"resource_session_id,omitempty"`
	Data              string `json:"data"`
	Raw               []byte `json:"-"` // Binary frames only.
	Err               string `json:"err"`
	ErrorCode         string `json:"error_code,omitempty"`

	TerminalId uint32 `json:"terminalId,omitempty"`
	RequestId  string `json:"requestId,omitempty"`

	//K8s
	KubernetesId string `json:"k8s_id"`
	Namespace    string `json:"namespace"`
	Pod          string `json:"pod"`
	Container    string `json:"container"`

	// Sftp
	Cmd         string `json:"cmd"`
	CurrentPath string `json:"current_path"`
}

const (
	PING    = "PING"
	PONG    = "PONG"
	CONNECT = "CONNECT"
	CLOSE   = "CLOSE"
	ERROR   = "ERROR"

	TerminalInit     = "TERMINAL_INIT"
	TerminalData     = "TERMINAL_DATA"
	TerminalResize   = "TERMINAL_RESIZE"
	TerminalBinary   = "TERMINAL_BINARY"
	TerminalAction   = "TERMINAL_ACTION"
	TerminalSession  = "TERMINAL_SESSION"
	TerminalReady    = "TERMINAL_READY"
	TerminalX11      = "TERMINAL_X11"
	TerminalX11Frame = "TERMINAL_X11_FRAME"

	TerminalSessionPause  = "TERMINAL_SESSION_PAUSE"
	TerminalSessionResume = "TERMINAL_SESSION_RESUME"

	TerminalPermValid   = "TERMINAL_PERM_VALID"
	TerminalPermExpired = "TERMINAL_PERM_EXPIRED"

	TerminalShare        = "TERMINAL_SHARE"
	TerminalShareJoin    = "TERMINAL_SHARE_JOIN"
	TerminalShareLeave   = "TERMINAL_SHARE_LEAVE"
	TerminalShareUsers   = "TERMINAL_SHARE_USERS"
	TerminalGetShareUser = "TERMINAL_GET_SHARE_USER"

	TerminalShareUserRemove = "TERMINAL_SHARE_USER_REMOVE"

	TerminalSyncUserPreference = "TERMINAL_SYNC_USER_PREFERENCE"
	TerminalMetricsSubscribe   = "TERMINAL_METRICS_SUBSCRIBE"
	TerminalMetricsUnsubscribe = "TERMINAL_METRICS_UNSUBSCRIBE"
	TerminalMetricsUpdate      = "TERMINAL_METRICS_UPDATE"
	TerminalMetricsStatus      = "TERMINAL_METRICS_STATUS"
	TerminalLatencyPing        = "TERMINAL_LATENCY_PING"
	TerminalLatencyPong        = "TERMINAL_LATENCY_PONG"

	TerminalError = "TERMINAL_ERROR"

	MessageNotify = "MESSAGE_NOTIFY"

	TerminalK8SInit   = "TERMINAL_K8S_INIT"
	TerminalK8STree   = "TERMINAL_K8S_TREE"
	TerminalK8SData   = "TERMINAL_K8S_DATA"
	TerminalK8SBinary = "TERMINAL_K8S_BINARY"
	TerminalK8SResize = "TERMINAL_K8S_RESIZE"
	K8SClose          = "K8S_CLOSE"

	SFTPData   = "SFTP_DATA"
	SFTPBinary = "SFTP_BINARY"

	TerminalCreate = "TERMINAL_CREATE"

	MCPManifest     = "mcp.manifest"
	MCPRequest      = "mcp.request"
	MCPResponse     = "mcp.response"
	MCPCancel       = "mcp.cancel"
	MCPCancelResult = "mcp.cancel_result"
)

type WindowSize struct {
	Cols int `json:"cols"`
	Rows int `json:"rows"`
}

type TerminalConnectData struct {
	X11      bool `json:"x11,omitempty"`
	X11Watch bool `json:"x11Watch,omitempty"`
	Cols     int  `json:"cols"`
	Rows     int  `json:"rows"`
}

type ShareRequestMeta struct {
	Users []string `json:"users"`
}

type ShareRequestParams struct {
	model.SharingSessionRequest
}

type GetUserParams struct {
	Query string `json:"query"`
}

type RemoveSharingUserParams struct {
	SessionId string               `json:"session"`
	UserMeta  exchange.MetaMessage `json:"user_meta"`
}

type ShareResponse struct {
	ShareId string `json:"share_id"`
	Code    string `json:"code"`
}

type ShareInfo struct {
	Record model.ShareRecord
}

type UserKoKoPreferenceParam struct {
	ThemeName string `json:"terminal_theme_name"`
}

const (
	TargetTypeMonitor = "monitor"

	TargetTypeShare = "share"
)

const (
	maxReadTimeout  = 5 * time.Minute
	maxWriteTimeOut = 5 * time.Minute
)

type WsRequestParams struct {
	TargetType string `form:"type"`
	TargetId   string `form:"target_id"`
	Token      string `form:"token"`

	AssetId    string `form:"asset"`
	SFTPParent string `form:"sftp_parent"`

	// k8s container
	Pod       string `form:"pod"`
	Namespace string `form:"namespace"`
	Container string `form:"container"`

	// mysql database
	DisableAutoHash string `form:"disableautohash"`
}
