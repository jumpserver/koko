package handler

import (
	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/pkg/proxy"
	"github.com/jumpserver/koko/sdk-go/model"
)

func (d *DirectHandler) LoginConnectToken(connectToken *model.ConnectToken) {
	defer connectToken.ClearSSHCertificateCredential()
	if d.sess.Context().Err() != nil {
		return
	}
	i18nLang := d.i18nLang
	proxyOpts := make([]proxy.ConnectionOption, 0, 3)
	proxyOpts = append(proxyOpts, proxy.ConnectTokenAuthInfo(connectToken))
	proxyOpts = append(proxyOpts, proxy.ConnectI18nLang(i18nLang))
	srv, err := proxy.NewServer(d.wrapperSess, d.jmsService, proxyOpts...)
	if err != nil {
		logger.Errorf("create proxy server err: %s", err)
		return
	}
	srv.Proxy()
	logger.Infof("Request %s: token %s  asset %s proxy end", d.wrapperSess.Uuid,
		connectToken.Id, connectToken.Asset.String())

}
