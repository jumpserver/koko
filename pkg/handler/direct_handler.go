package handler

import (
	"fmt"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gliderlabs/ssh"
	"golang.org/x/term"

	"github.com/jumpserver/koko/pkg/common"
	"github.com/jumpserver/koko/pkg/i18n"
	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/pkg/proxy"
	"github.com/jumpserver/koko/pkg/srvconn"
	"github.com/jumpserver/koko/pkg/sshcert"
	"github.com/jumpserver/koko/pkg/utils"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

/*
直接连接资产使用的登录名，支持使用以下格式：

1. JMS_username[@mysql|ssh|redis]@account_username@asset_target
2. JMS_username[#mysql|ssh|redis]#account_username#asset_target

JMS_username: 			JumpServer 平台上的用户名
account_username：	    对应账号的用户名
asset_target: 			对应资产的ip 或者 id

FormatNORMAL: 使用 account_username 和 asset_ip 的登录方式，即1和2的方式

FormatToken:  使用 JMS-{token} 的方式登陆方式

*/

type FormatType int

const (
	FormatNORMAL FormatType = iota
	FormatToken
)

type DirectOpt func(*directOpt)

type directOpt struct {
	formatType    FormatType
	protocol      string
	targetAccount string
	User          *model.User
	terminalConf  *model.TerminalConfig

	tokenInfo      *model.ConnectToken
	wrapperSession *WrapperSession

	sftpMode bool

	assets []model.PermAsset
}

func (d directOpt) IsTokenConnection() bool {
	return d.formatType == FormatToken
}

func DirectAssets(assets []model.PermAsset) DirectOpt {
	return func(opts *directOpt) {
		opts.assets = assets
	}
}

func DirectTargetAccount(username string) DirectOpt {
	return func(opts *directOpt) {
		opts.targetAccount = username
	}
}

func DirectUser(User *model.User) DirectOpt {
	return func(opts *directOpt) {
		opts.User = User
	}
}

func DirectTerminalConf(conf *model.TerminalConfig) DirectOpt {
	return func(opts *directOpt) {
		opts.terminalConf = conf
	}
}

func DirectFormatType(format FormatType) DirectOpt {
	return func(opts *directOpt) {
		opts.formatType = format
	}
}

func DirectConnectToken(tokenInfo *model.ConnectToken) DirectOpt {
	return func(opts *directOpt) {
		opts.tokenInfo = tokenInfo
	}
}

func DirectWrapperSession(wrapper *WrapperSession) DirectOpt {
	return func(opts *directOpt) {
		opts.wrapperSession = wrapper
	}
}

func DirectConnectProtocol(protocol string) DirectOpt {
	return func(opts *directOpt) {
		opts.protocol = protocol
	}
}

func DirectConnectSftpMode(sftpMode bool) DirectOpt {
	return func(opts *directOpt) {
		opts.sftpMode = sftpMode
	}
}

func NewDirectHandler(sess ssh.Session, jmsService *service.JMService, setters ...DirectOpt) *DirectHandler {
	opts := &directOpt{}
	for i := range setters {
		setters[i](opts)
	}
	i18nLang := getUserDefaultLangCode(opts.User)
	jmsService = newLangAPIClient(jmsService, i18nLang)
	var (
		wrapperSess *WrapperSession
		termVt      *term.Terminal
	)

	if !opts.sftpMode {
		wrapperSess = opts.wrapperSession
		if wrapperSess == nil {
			wrapperSess = NewWrapperSession(sess)
		}
		termVt = term.NewTerminal(wrapperSess, "Opt> ")
	}
	d := &DirectHandler{
		opts:       opts,
		sess:       sess,
		jmsService: jmsService,
		i18nLang:   i18nLang,

		wrapperSess: wrapperSess,
		term:        termVt,
	}
	return d

}

type DirectHandler struct {
	term        *term.Terminal
	sess        ssh.Session
	wrapperSess *WrapperSession
	opts        *directOpt
	jmsService  *service.JMService

	i18nLang string

	selectAsset   *model.PermAsset
	selectAccount *model.PermAccount
}

func (d *DirectHandler) NewSFTPHandler(extra ...srvconn.UserSftpOption) *SftpHandler {
	addr, _, _ := net.SplitHostPort(d.sess.RemoteAddr().String())
	opts := make([]srvconn.UserSftpOption, 0, 5)
	opts = append(opts, srvconn.WithUser(d.opts.User))
	opts = append(opts, srvconn.WithRemoteAddr(addr))
	opts = append(opts, srvconn.WithLoginFrom(model.LoginFromSSH))
	opts = append(opts, srvconn.WithTerminalCfg(d.opts.terminalConf))
	if !d.opts.IsTokenConnection() {
		opts = append(opts, srvconn.WithAssets(d.opts.assets))
		if len(d.opts.assets) == 1 {
			asset := d.opts.assets[0]
			if permAssetDetail, err := d.jmsService.GetUserPermAssetDetailById(d.opts.User.ID, asset.ID); err == nil {
				matchedAccount := GetMatchedAccounts(permAssetDetail.PermedAccounts, d.opts.targetAccount)
				if len(matchedAccount) == 1 {
					selectAccount := &matchedAccount[0]
					req := service.SuperConnectTokenReq{
						UserId:        d.opts.User.ID,
						AssetId:       asset.ID,
						Account:       selectAccount.Alias,
						Protocol:      model.ProtocolSFTP,
						ConnectMethod: model.ProtocolSSH,
						RemoteAddr:    addr,
					}
					if tokenInfo, err1 := d.jmsService.CreateSuperConnectToken(&req); err1 == nil {
						if connectToken, err2 := sshcert.GetConnectTokenInfo(d.jmsService, tokenInfo.ID, true); err2 == nil {
							opts = append(opts, srvconn.WithConnectToken(&connectToken))
							opts = append(opts, srvconn.WithAssets(nil))
						}
					}
				}
			}
		}
		opts = append(opts, srvconn.WithAccountUsername(d.opts.targetAccount))
	} else {
		opts = append(opts, srvconn.WithConnectToken(d.opts.tokenInfo))
	}
	return &SftpHandler{
		UserSftpConn: srvconn.NewUserSftpConn(d.jmsService, append(opts, extra...)...),
		recorder:     proxy.GetFTPFileRecorder(d.jmsService),
	}
}

func (d *DirectHandler) Dispatch() {
	_, winChan, _ := d.sess.Pty()
	go d.WatchWinSizeChange(winChan)
	if d.opts.IsTokenConnection() {
		d.LoginConnectToken(d.opts.tokenInfo)
		return
	}
	d.LoginAsset()
}

func (d *DirectHandler) GetPtyWinSize() (width, height int) {
	pty := d.wrapperSess.Pty()
	return pty.Window.Width, pty.Window.Height
}

func (d *DirectHandler) WatchWinSizeChange(winChan <-chan ssh.Window) {
	defer logger.Infof("Request %s: Windows change watch close", d.wrapperSess.Uuid)
	for {
		select {
		case <-d.sess.Context().Done():
			return
		case win, ok := <-winChan:
			if !ok {
				return
			}
			d.wrapperSess.SetWin(win)
			logger.Debugf("Term window size change: %d*%d", win.Height, win.Width)
			_ = d.term.SetSize(win.Width, win.Height)
		}
	}
}

func (d *DirectHandler) LoginAsset() {
	switch len(d.opts.assets) {
	case 1:
		d.Proxy(d.opts.assets[0])
	default:
		checkChan := make(chan bool)
		go d.checkMaxIdleTime(checkChan)
		for {
			d.displayAssets(d.opts.assets)
			checkChan <- true
			num, err := d.term.ReadLine()
			if err != nil {
				logger.Error(err)
				return
			}
			checkChan <- false
			if indexNum, err2 := strconv.Atoi(num); err2 == nil && len(d.opts.assets) > 0 {
				if indexNum > 0 && indexNum <= len(d.opts.assets) {
					d.Proxy(d.opts.assets[indexNum-1])
					return
				}
			}
			switch num {
			case "q", "quit", "exit":
				logger.Infof("User %s enter %s to exit ", d.opts.User, num)
				return
			}
		}
	}
}

func (d *DirectHandler) checkMaxIdleTime(checkChan chan bool) {
	maxIdleMinutes := d.opts.terminalConf.MaxIdleTime
	checkMaxIdleTime(maxIdleMinutes, d.i18nLang, d.opts.User,
		d.sess, checkChan)
}

func (d *DirectHandler) chooseAccount(permAccounts []model.PermAccount) (model.PermAccount, bool) {
	lang := i18n.NewLang(d.i18nLang)
	length := len(permAccounts)
	switch length {
	case 0:
		warningInfo := lang.T("No Account found.")
		_, _ = io.WriteString(d.term, warningInfo+"\n\r")
		return model.PermAccount{}, false
	case 1:
		return permAccounts[0], true
	default:
	}
	displayAccounts := model.PermAccountList(permAccounts)
	sort.Sort(displayAccounts)

	idLabel := lang.T("ID")
	nameLabel := lang.T("Name")
	usernameLabel := lang.T("Username")

	labels := []string{idLabel, nameLabel, usernameLabel}
	fields := []string{"ID", "Name", "Username"}

	data := make([]map[string]string, len(displayAccounts))
	for i, j := range displayAccounts {
		row := make(map[string]string)
		row["ID"] = strconv.Itoa(i + 1)
		row["Name"] = j.Name
		row["Username"] = j.Username
		data[i] = row
	}
	w, _ := d.GetPtyWinSize()
	table := common.WrapperTable{
		Fields: fields,
		Labels: labels,
		FieldsSize: map[string][3]int{
			"ID":       {0, 0, 5},
			"Name":     {0, 8, 0},
			"Username": {0, 10, 0},
		},
		Data:        data,
		TotalSize:   w,
		TruncPolicy: common.TruncMiddle,
	}
	table.Initial()

	d.term.SetPrompt("ID> ")
	selectTip := fmt.Sprintf(lang.T("Tips: Enter asset[%s] account ID"), d.selectAsset.String())
	backTip := lang.T("Back: B/b")
	for {
		utils.IgnoreErrWriteString(d.term, table.Display())
		utils.IgnoreErrWriteString(d.term, utils.WrapperString(selectTip, utils.Green))
		utils.IgnoreErrWriteString(d.term, utils.CharNewLine)
		utils.IgnoreErrWriteString(d.term, utils.WrapperString(backTip, utils.Green))
		utils.IgnoreErrWriteString(d.term, utils.CharNewLine)
		line, err := d.term.ReadLine()
		if err != nil {
			logger.Errorf("select account err: %s", err)
			return model.PermAccount{}, false
		}
		line = strings.TrimSpace(line)
		switch strings.ToLower(line) {
		case "q", "b", "quit", "exit", "back":
			logger.Info("select account cancel")
			return model.PermAccount{}, false
		}
		if num, err2 := strconv.Atoi(line); err2 == nil {
			if num > 0 && num <= len(displayAccounts) {
				return displayAccounts[num-1], true
			}
		} else {
			logger.Errorf("select account not right number %s", line)
			return model.PermAccount{}, false
		}
	}
}

func (d *DirectHandler) displayAssets(assets []model.PermAsset) {
	assetListSortBy := d.opts.terminalConf.AssetListSortBy
	model.PermAssetList(assets).SortBy(assetListSortBy)

	vt := d.term
	lang := i18n.NewLang(d.i18nLang)
	idLabel := lang.T("ID")
	hostLabel := lang.T("Hostname")
	ipLabel := lang.T("Address")
	commentLabel := lang.T("Comment")

	Labels := []string{idLabel, hostLabel, ipLabel, commentLabel}
	fields := []string{"ID", "Hostname", "Address", "Comment"}
	data := make([]map[string]string, len(assets))
	for i := range assets {
		row := make(map[string]string)
		row["ID"] = strconv.Itoa(i + 1)
		row["Hostname"] = assets[i].Name
		row["Address"] = assets[i].Address
		row["Comment"] = joinMultiLineString(assets[i].Comment)
		data[i] = row
	}
	w, _ := d.GetPtyWinSize()

	table := common.WrapperTable{
		Fields: fields,
		Labels: Labels,
		FieldsSize: map[string][3]int{
			"ID":       {0, 0, 5},
			"Hostname": {0, 40, 0},
			"Address":  {0, 15, 40},
			"Comment":  {0, 0, 0},
		},
		Data:        data,
		TotalSize:   w,
		TruncPolicy: common.TruncMiddle,
	}
	table.Initial()
	loginTip := lang.T("select one asset to login")

	_, _ = vt.Write([]byte(utils.CharClear))
	_, _ = vt.Write([]byte(table.Display()))
	utils.IgnoreErrWriteString(vt, utils.WrapperString(loginTip, utils.Green))
	utils.IgnoreErrWriteString(vt, utils.CharNewLine)
}

func (d *DirectHandler) Proxy(asset model.PermAsset) {
	d.selectAsset = &asset
	lang := i18n.NewLang(d.i18nLang)
	permAssetDetail, err := d.jmsService.GetUserPermAssetDetailById(d.opts.User.ID, asset.ID)
	if err != nil {
		logger.Errorf("Get account failed: %s", err)
		utils.IgnoreErrWriteString(d.term, lang.T("Core API failed"))
		return
	}
	matched := GetMatchedAccounts(permAssetDetail.PermedAccounts, d.opts.targetAccount)
	if len(matched) == 0 {
		msg := fmt.Sprintf(lang.T("not found matched username %s"), d.opts.targetAccount)
		utils.IgnoreErrWriteString(d.term, msg+"\r\n")
		logger.Errorf("Get account failed: %s", msg)
		return
	}
	selectAccount, ok := d.chooseAccount(matched)
	if !ok {
		logger.Info("Do not select account")
		return
	}
	d.selectAccount = &selectAccount
	protocol := d.opts.protocol
	req := service.SuperConnectTokenReq{
		UserId:        d.opts.User.ID,
		AssetId:       asset.ID,
		Account:       selectAccount.Alias,
		Protocol:      protocol,
		ConnectMethod: model.ProtocolSSH,
		RemoteAddr:    d.wrapperSess.RemoteAddr(),
		Params:        map[string]string{"acl_stepwise": "true"},
	}
	if selectAccount.IsInputUser() {
		inputUsername, err1 := GetInputUsername(d.wrapperSess)
		if err1 != nil {
			logger.Errorf("Get input username err: %s", err1)
			return
		}
		req.InputUsername = inputUsername
	}

	tokenInfo, err := d.jmsService.CreateSuperConnectToken(&req)
	if err != nil {
		if tokenInfo.Code == "" {
			logger.Errorf("Create connect token and auth info failed: %s", err)
			utils.IgnoreErrWriteString(d.term, lang.T("Core API failed"))
			return
		}
		switch tokenInfo.Code {
		case model.ACLReject:
			logger.Errorf("Create connect token and auth info failed: %s", tokenInfo.Detail)
			utils.IgnoreErrWriteString(d.term, lang.T("ACL reject"))
			utils.IgnoreErrWriteString(d.term, utils.CharNewLine)
			return
		case model.ACLFaceVerify:
			// todo: 需要人脸验证 后续需要发站内信通知用户，并且等待用户人脸验证通过
			logger.Errorf("Create connect token and auth info failed: %s %s", tokenInfo.Code, tokenInfo.Detail)
			msg := lang.T("Face verification is not supported yet. Please use the WebTerminal to connect the asset.")
			utils.IgnoreErrWriteString(d.term, msg)
			utils.IgnoreErrWriteString(d.term, utils.CharNewLine)
			return
		default:
			logger.Errorf("Create connect token and auth info failed: %s", tokenInfo.Detail)
			return
		}
	}
	if err := completeConnectionACL(d.sess.Context(), d.jmsService, tokenInfo.ID, d.wrapperSess, d.i18nLang); err != nil {
		utils.IgnoreErrWriteString(d.term, connectionACLErrorMessage(d.i18nLang, err)+"\r\n")
		return
	}
	if d.sess.Context().Err() != nil {
		return
	}
	connectToken, err := sshcert.GetConnectTokenInfo(d.jmsService, tokenInfo.ID, true)
	if err != nil {
		logger.Errorf("Create connect token and auth info failed: %s", err)
		utils.IgnoreErrWriteString(d.term, lang.T("get connect token err"))
		return
	}
	d.LoginConnectToken(&connectToken)
}

func GetMatchedAccounts(accounts []model.PermAccount, username string) []model.PermAccount {
	matched := make([]model.PermAccount, 0, len(accounts))
	for i := range accounts {
		account := accounts[i]
		if account.Username == username {
			matched = append(matched, account)
		}
	}
	return matched
}

func checkMaxIdleTime(maxIdleMinutes int, langCode string, user *model.User, sess ssh.Session, checkChan <-chan bool) {
	maxIdleTime := time.Duration(maxIdleMinutes) * time.Minute
	tick := time.NewTicker(maxIdleTime)
	defer tick.Stop()
	checkStatus := true
	for {
		select {
		case <-tick.C:
			if checkStatus {
				lang := i18n.NewLang(langCode)
				msg := fmt.Sprintf(lang.T("Connect idle more than %d minutes, disconnect"), maxIdleMinutes)
				_, _ = io.WriteString(sess, "\r\n"+msg+"\r\n")
				_ = sess.Close()
				logger.Infof("User %s input idle more than %d minutes", user.Name, maxIdleMinutes)
			}
		case <-sess.Context().Done():
			logger.Infof("Stop checking user %s input idle time", user.Name)
			return
		case checkStatus = <-checkChan:
			if !checkStatus {
				logger.Debugf("Stop checking user %s idle time if more than %d minutes", user.Name, maxIdleMinutes)
				continue
			}
			tick.Reset(maxIdleTime)
			logger.Debugf("Start checking user %s idle time if more than %d minutes", user.Name, maxIdleMinutes)
		}
	}
}

func joinMultiLineString(lines string) string {
	lines = strings.ReplaceAll(lines, "\r", "\n")
	lines = strings.ReplaceAll(lines, "\n\n", "\n")
	lineArray := strings.Split(strings.TrimSpace(lines), "\n")
	lineSlice := make([]string, 0, len(lineArray))
	for _, item := range lineArray {
		cleanLine := strings.TrimSpace(item)
		if cleanLine == "" {
			continue
		}
		lineSlice = append(lineSlice, strings.ReplaceAll(cleanLine, " ", ","))
	}
	return strings.Join(lineSlice, "|")
}
