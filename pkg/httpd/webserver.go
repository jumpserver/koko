package httpd

import (
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/jumpserver/koko/internal/agentexec"
	"github.com/jumpserver/koko/pkg/auth"
	"github.com/jumpserver/koko/pkg/chen"
	"github.com/jumpserver/koko/pkg/common"
	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/httpd/ws"
	"github.com/jumpserver/koko/pkg/lion"
	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

const (
	defaultBufferSize = 1024
	WebsocketErrorf   = "Websocket upgrade err: %s"
)

func normalizeHost(h string) string {
	h = strings.TrimSpace(strings.ToLower(h))
	host, _, err := net.SplitHostPort(h)
	if err == nil {
		return strings.Trim(host, "[]")
	}
	return strings.Trim(h, "[]")
}

func hostMatches(allowedHost, originHost string) bool {
	allowedName := normalizeHost(allowedHost)
	originName := normalizeHost(originHost)
	if allowedName == "" || originName == "" {
		return false
	}
	return allowedName == originName
}

func isInternalHost(host string) bool {
	host = normalizeHost(host)
	if host == "localhost" {
		return true
	}

	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast()
}

func domainsAllowOrigin(originHost, domains string) bool {
	for _, domain := range strings.Split(domains, ",") {
		domain = strings.TrimSpace(domain)
		if domain == "" {
			continue
		}
		if domain == "*" || hostMatches(domain, originHost) {
			return true
		}
	}
	return false
}

func checkOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	// 允许非浏览器，客户端访问
	if len(origin) == 0 {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	originHost := normalizeHost(u.Host)
	reqHost := normalizeHost(r.Host)
	if hostMatches(originHost, reqHost) {
		return true
	}
	if isInternalHost(originHost) {
		return true
	}

	return domainsAllowOrigin(originHost, config.GetConf().DOMAINS)
}

var upGrader = websocket.Upgrader{
	ReadBufferSize:  defaultBufferSize,
	WriteBufferSize: defaultBufferSize,
	Subprotocols:    []string{"JMS-KOKO"},
	CheckOrigin:     checkOrigin,
}

func NewServer(
	jmsService *service.JMService,
	lionRuntime *lion.Runtime,
	chenRuntimes ...*chen.Runtime,
) *Server {
	conf := config.GetConf()
	srv := &Server{apiClient: jmsService, agentRequests: make(chan struct{}, conf.MCPMaxRequests+conf.MCPControlRequests)}
	eng := createRouter(jmsService, srv, lionRuntime, chenRuntimes...)
	addr := net.JoinHostPort(conf.BindHost, conf.HTTPPort)
	srv.Srv = &http.Server{Addr: addr, Handler: eng}
	srv.startAgentRefresh()
	return srv
}

type Server struct {
	Srv           *http.Server
	apiClient     *service.JMService
	lionMonitor   graphicalMonitor
	lionShare     graphicalShare
	agentRuntime  *agentexec.Runtime
	agentHTTP     atomic.Pointer[agentexec.HTTP]
	agentMu       sync.Mutex
	agentStopped  bool
	agentRequests chan struct{}
	agentRoutes   gin.RoutesInfo
	agentCancel   context.CancelFunc
	agentDone     chan struct{}
}

func (s *Server) Start() {
	logger.Info("Start HTTP Server at ", s.Srv.Addr)
	log.Print(s.Srv.ListenAndServe())
}

func (s *Server) Stop() {
	s.agentMu.Lock()
	s.agentStopped = true
	s.agentHTTP.Store(nil)
	runtime := s.agentRuntime
	s.agentMu.Unlock()
	if s.agentCancel != nil {
		s.agentCancel()
	}
	ctx, cancelFunc := context.WithTimeout(context.TODO(), 10*time.Second)
	defer cancelFunc()
	if s.Srv != nil {
		if err := s.Srv.Shutdown(ctx); err != nil {
			_ = s.Srv.Close()
		}
	}
	s.waitAgentRefresh(ctx)
	if runtime != nil {
		if err := runtime.Close(); err != nil {
			logger.Errorf("Close Agent execution service: %v", err)
		}
	}
}

func (s *Server) ProcessTerminalWebsocket(ctx *gin.Context) {
	userConn, err := s.UpgradeUserWsConn(ctx)
	if err != nil {
		logger.Errorf(WebsocketErrorf, err)
		return
	}
	userConn.envelopeProtocol = true
	s.runTTY(userConn)
}

func (s *Server) ProcessSftpWebsocket(ctx *gin.Context) {
	userConn, err := s.UpgradeUserWsConn(ctx)
	if err != nil {
		logger.Errorf(WebsocketErrorf, err)
		return
	}
	// Let legacy Base64 saves reach the upgrade notice. Binary payload limits are checked separately.
	userConn.conn.SetReadLimit(sftpBinaryJSONMax + int64(base64.StdEncoding.EncodedLen(maxWebEditorFileSize)))
	userConn.handler = newWebSFTP(userConn)
	userConn.Run()
}

func (s *Server) UpgradeUserWsConn(ctx *gin.Context) (*UserWebsocket, error) {
	underWsCon, err := upGrader.Upgrade(ctx.Writer, ctx.Request, ctx.Writer.Header())
	if err != nil {
		return nil, err
	}
	wsSocket := ws.NewSocket(underWsCon, ctx.Request)

	apiClient := s.apiClient.Copy()
	langCode := config.GetConf().LanguageCode
	for key, value := range auth.RequestAuthHeaders(ctx.Request) {
		apiClient.SetHeader(key, value)
	}
	if acceptLang := ctx.GetHeader("Accept-Language"); acceptLang != "" {
		apiClient.SetHeader("Accept-Language", acceptLang)
		langCode = ParseAcceptLanguageCode(acceptLang)
	}
	if cookieLang, err2 := ctx.Cookie("django_language"); err2 == nil {
		apiClient.SetCookie("django_language", cookieLang)
		langCode = cookieLang
	}

	//设置 websocket 协议层面对应的ping和pong 处理方法
	underWsCon.SetPingHandler(func(appData string) error {
		logger.Debugf("Websocket ping %s", appData)
		return wsSocket.WritePong([]byte(appData), maxWriteTimeOut)
	})
	underWsCon.SetPongHandler(func(appData string) error {
		logger.Debugf("Websocket pong %s", appData)
		return nil
	})

	userValue := ctx.MustGet(auth.ContextKeyUser)
	currentUser := userValue.(*model.User)
	setting := s.getPublicSetting()
	userConn := &UserWebsocket{
		Uuid:           common.UUID(),
		conn:           wsSocket,
		ctx:            ctx.Copy(),
		messageChannel: make(chan *Message, 10),
		user:           currentUser,
		setting:        &setting,
		apiClient:      apiClient,
		langCode:       langCode,
	}
	return userConn, nil
}

func (s *Server) runTTY(userConn *UserWebsocket) {
	ttyHandler := &tty{
		ws: userConn,
	}
	userConn.handler = ttyHandler
	userConn.Run()
}

var upTime = time.Now()

func (s *Server) HealthStatusHandler(ctx *gin.Context) {
	status := make(map[string]interface{})
	now := time.Now()
	status["timestamp"] = now.UTC()
	status["uptime"] = now.Sub(upTime).String()
	ctx.JSON(http.StatusOK, status)
}

func (s *Server) CreateConnectTicket(ctx *gin.Context) {
	if ctx.GetBool(auth.ContextKeyConnectTicket) {
		ctx.AbortWithStatusJSON(http.StatusForbidden, gin.H{"detail": "connect ticket cannot issue another ticket"})
		return
	}
	var payload struct {
		TokenID string `json:"token_id"`
		OrgID   string `json:"org_id"`
	}

	if err := ctx.ShouldBindJSON(&payload); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{
			"detail": fmt.Sprintf("invalid request body: %s", err),
		})
		return
	}

	userValue := ctx.MustGet(auth.ContextKeyUser)
	currentUser := userValue.(*model.User)
	credentials, _ := ctx.Get(auth.ContextKeyHTTPAuthHeaders)
	headers, _ := credentials.(map[string]string)
	if headers["Authorization"] == "" && headers["Cookie"] == "" {
		ctx.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"detail": "authentication required"})
		return
	}
	ticket, err := auth.ConnectTickets.Create(currentUser, headers, payload.TokenID, payload.OrgID)
	if err != nil {
		logger.Errorf("Create connect ticket failed: %s", err)
		ctx.JSON(http.StatusServiceUnavailable, gin.H{"detail": "connect ticket store unavailable"})
		return
	}

	ctx.JSON(http.StatusCreated, gin.H{
		"ticket":     ticket.ID,
		"token_id":   ticket.TokenID,
		"org_id":     ticket.OrgID,
		"expires_at": ticket.ExpiresAt.UTC(),
		"expires_in": int(time.Until(ticket.ExpiresAt).Seconds()),
	})
}

func (s *Server) getPublicSetting() model.PublicSetting {
	setting, err := s.apiClient.GetPublicSetting()
	if err != nil {
		logger.Errorf("Get Public setting err: %s", err)
	}
	return setting
}

func ParseAcceptLanguageCode(language string) string {
	// en,zh-TW;q=0.9,zh-CN;q=0.8,zh;q=0.7
	// 解析出第一个语言代码
	if language == "" {
		return "zh-CN"
	}
	languages := strings.SplitN(language, ";", 2)
	lang := strings.TrimSpace(languages[0])
	languages = strings.SplitN(lang, ",", 2)
	return languages[0]
}
