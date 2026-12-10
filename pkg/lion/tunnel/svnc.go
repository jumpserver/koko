package tunnel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/jumpserver-dev/sdk-go/model"
	"github.com/jumpserver/koko/pkg/common"
	"github.com/jumpserver/koko/pkg/lion/gateway"
	"github.com/jumpserver/koko/pkg/lion/guacd"
	"github.com/jumpserver/koko/pkg/lion/session"
	"github.com/jumpserver/koko/pkg/logger"
	"golang.org/x/crypto/ssh"
)

func forwardSVNC(ctx context.Context, sess *session.TunnelSession, conf *guacd.Configuration, guacdAddr string) (func(), error) {
	settings := sess.SVNC
	sshPort := sess.Asset.ProtocolPort(session.TypeSVNC)
	if settings == nil || settings.SSHUsername == "" || settings.SSHPrivateKey == "" || sshPort < 1 || sshPort > 65535 || (!settings.DesktopSession && (settings.VNCPort < 1 || settings.VNCPort > 65535)) {
		return nil, errors.New("missing or invalid SVNC connection settings")
	}
	// Use the same host trust policy as a Koko SSH login. guacd's independent
	// SFTP connection must present the key of this session's desktop Agent.
	trust := common.NewTrustHostKeyCallback()
	var hostKey ssh.PublicKey
	verify := func(host string, remote net.Addr, key ssh.PublicKey) error {
		if hostKey != nil {
			return ssh.FixedHostKey(hostKey)(host, remote, key)
		}
		if err := trust(host, remote, key); err != nil {
			return err
		}
		hostKey = key
		return nil
	}

	guacdHost, _, err := net.SplitHostPort(guacdAddr)
	if err != nil {
		return nil, err
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	peers, err := net.DefaultResolver.LookupNetIP(lookupCtx, "ip", guacdHost)
	if err != nil {
		return nil, err
	}
	if len(peers) == 0 {
		return nil, errors.New("guacd address did not resolve")
	}
	bindHost := ""
	for i, addr := range peers {
		peers[i] = addr.Unmap()
	}
	if allLoopback(peers) {
		bindHost = peers[0].String()
	}
	vncPassword := conf.GetParameter(guacd.VNCPassword)
	desktop := &gateway.DomainGateway{
		SVNCPassword: &vncPassword,
		BindHost:     bindHost, OnlyPeers: peers, SelectedGateway: sess.Gateway, VerifyDestinationHostKey: verify,
		DesktopSession: settings.DesktopSession,
		Destination: &model.Gateway{
			Name: sess.Asset.Name, Address: sess.Asset.Address,
			Protocols: model.Protocols{{Name: "ssh", Port: sshPort}},
			Account: model.Account{BaseAccount: model.BaseAccount{
				Username: settings.SSHUsername, Secret: settings.SSHPrivateKey, SecretType: model.LabelValue{Value: "ssh_key"},
			}},
		},
	}
	if !settings.DesktopSession {
		desktop.DstAddr = net.JoinHostPort("127.0.0.1", strconv.Itoa(settings.VNCPort))
	}
	if err = desktop.StartContext(ctx); err != nil {
		return nil, err
	}
	if settings.DesktopSession {
		conf.SetParameter(guacd.VNCPassword, vncPassword)
	}
	addr := desktop.GetListenAddr()
	conf.SetParameter(guacd.Hostname, addr.IP.String())
	conf.SetParameter(guacd.Port, strconv.Itoa(addr.Port))
	action := sess.ActionPerm
	if !action.EnableDownload && !action.EnableUpload {
		return desktop.Stop, nil
	}
	if !desktop.SupportsSFTP(ctx) {
		logger.Infof("Session %s: SVNC Agent SFTP subsystem unavailable", sess.ID)
		return desktop.Stop, nil
	}

	// guacd owns a second authenticated SSH session for file transfer. Across a
	// domain gateway only the outer gateway forwards this connection to the Agent.
	sftpHost, sftpPort := sess.Asset.Address, sshPort
	stop := desktop.Stop
	if sess.Gateway != nil {
		file := &gateway.DomainGateway{
			BindHost: bindHost, OnlyPeers: peers, SelectedGateway: sess.Gateway,
			DstAddr: net.JoinHostPort(sftpHost, strconv.Itoa(sftpPort)),
		}
		if err = file.StartContext(ctx); err != nil {
			logger.Warnf("Session %s: SVNC file forward unavailable: %v", sess.ID, err)
			return stop, nil
		}
		local := file.GetListenAddr()
		sftpHost, sftpPort = local.IP.String(), local.Port
		stop = func() { file.Stop(); desktop.Stop() }
	}

	conf.SetParameter(guacd.EnableSftp, session.BoolTrue)
	conf.SetParameter(guacd.SftpHostname, sftpHost)
	conf.SetParameter(guacd.SftpPort, strconv.Itoa(sftpPort))
	conf.SetParameter(guacd.SftpHostKey, fmt.Sprintf("[%s]:%d %s", sftpHost, sftpPort, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostKey)))))
	conf.SetParameter(guacd.SftpUsername, settings.SSHUsername)
	conf.SetParameter(guacd.SftpPrivateKey, settings.SSHPrivateKey)
	conf.SetParameter(guacd.SftpRootDirectory, "/")
	conf.SetParameter(guacd.SftpDisableDownload, session.ConvertBoolToString(!action.EnableDownload))
	conf.SetParameter(guacd.SftpDisableUpload, session.ConvertBoolToString(!action.EnableUpload))
	return stop, nil
}

func allLoopback(ips []netip.Addr) bool {
	for _, ip := range ips {
		if !ip.IsLoopback() {
			return false
		}
	}
	return true
}
