package httpd

import (
	"context"
	"errors"
	"strconv"
	"sync"

	"github.com/jumpserver/koko/pkg/common"
	"github.com/jumpserver/koko/pkg/proxy"
	"github.com/jumpserver/koko/pkg/srvconn"
	"github.com/jumpserver/koko/sdk-go/model"
)

// Only the owning terminal receives this handle. An exchanged file token still
// authorizes file operations and must identify the same user and remote account.
var terminalSFTPSessions sync.Map

type terminalSFTPIdentity struct {
	orgID, userID, assetID, accountID string
	username, address, gatewayID      string
	port                              int
}

func sftpIdentity(token *model.ConnectToken) (terminalSFTPIdentity, bool) {
	if token == nil || token.Account.SuFrom != nil || token.User.ID == "" || token.Asset.ID == "" ||
		(token.Protocol != model.ProtocolSSH && token.Protocol != model.ProtocolSFTP) {
		return terminalSFTPIdentity{}, false
	}
	port := token.Asset.ProtocolPort(model.ProtocolSFTP)
	if port <= 0 || port != token.Asset.ProtocolPort(token.Protocol) {
		return terminalSFTPIdentity{}, false
	}
	id := terminalSFTPIdentity{
		orgID: token.OrgId, userID: token.User.ID, assetID: token.Asset.ID,
		accountID: token.Account.ID, username: token.Account.Username, address: token.Asset.Address, port: port,
	}
	if token.Gateway != nil {
		id.gatewayID = token.Gateway.ID
	}
	return id, true
}

type terminalSFTPSession struct {
	identity terminalSFTPIdentity
	ctx      context.Context
	client   *srvconn.SSHClient
}

func registerTerminalSFTP(ctx context.Context, token *model.ConnectToken, client *srvconn.SSHClient) string {
	id, ok := sftpIdentity(token)
	if !ok || token.Protocol != model.ProtocolSSH || id.username != client.Cfg.Username ||
		id.address != client.Cfg.Host || strconv.Itoa(id.port) != client.Cfg.Port {
		return ""
	}
	handle := common.UUID()
	terminalSFTPSessions.Store(handle, terminalSFTPSession{identity: id, ctx: ctx, client: client})
	return handle
}

func terminalSFTPOption(handle string, token *model.ConnectToken) (srvconn.UserSftpOption, error) {
	value, _ := terminalSFTPSessions.Load(handle)
	parent, ok := value.(terminalSFTPSession)
	id, valid := sftpIdentity(token)
	if !ok || !valid || parent.ctx.Err() != nil || parent.identity != id {
		return nil, errors.New("SFTP terminal session is unavailable")
	}
	return srvconn.WithTerminalSSHClient(parent.ctx, parent.client), nil
}

// Connection setup belongs to the WebSocket adapter; file operations only
// receive an authenticated filesystem and its recorder.
func newWebSFTPVolume(ws *UserWebsocket) (*sftpVolume, error) {
	cfg, err := ws.apiClient.GetTerminalConfig()
	if err != nil {
		return nil, err
	}
	user := ws.CurrentUser()
	opts := []srvconn.UserSftpOption{
		srvconn.WithUser(user), srvconn.WithRemoteAddr(ws.ClientIP()),
		srvconn.WithLoginFrom(model.LoginFromWeb), srvconn.WithTerminalCfg(&cfg),
	}
	if handle := ws.wsParams.SFTPParent; handle != "" {
		opt, err := terminalSFTPOption(handle, ws.ConnectToken)
		if err != nil {
			return nil, err
		}
		// This token supplies the file policy; the parent already authenticated.
		ws.ConnectToken.ClearSSHCertificateCredential()
		opts = append(opts, opt)
	}
	if ws.ConnectToken != nil {
		opts = append(opts, srvconn.WithConnectToken(ws.ConnectToken))
	} else {
		assetID := ws.wsParams.AssetId
		if assetID == "" {
			assetID = ws.wsParams.TargetId
		}
		if common.ValidUUIDString(assetID) {
			asset, err := ws.apiClient.GetUserPermAssetDetailById(user.ID, assetID)
			if err != nil {
				return nil, ErrAssetIdInvalid
			}
			opts = append(opts, srvconn.WithAssets([]model.PermAsset{{
				ID: asset.ID, Name: asset.Name, Address: asset.Address, Comment: asset.Comment,
				Platform: asset.Platform, OrgID: asset.OrgID, OrgName: asset.OrgName,
				IsActive: asset.IsActive, Type: asset.Type, Category: asset.Category,
			}}))
		}
	}
	return newSFTPVolume(srvconn.NewUserSftpConn(ws.apiClient, opts...), proxy.NewFTPFileRecordFromConfig(ws.apiClient, &cfg)), nil
}
