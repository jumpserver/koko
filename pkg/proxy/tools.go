package proxy

import (
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/jumpserver/koko/pkg/srvconn"
)

const (
	UnAuth            = "unable to authenticate"
	ConnectRefusedErr = "connection refused" // 无监听端口或者端口被防火墙阻断
	IoTimeoutErr      = "i/o timeout"
	NoRouteErr        = "No route to host" //

	LoginFailed = "failed login" // telnet 连接失败

	networkUnreachable = "network is unreachable"
)

func (s *Server) ConvertErrorToReadableMsg(e error) string {
	if e == nil {
		return ""
	}
	errMsg := e.Error()
	lang := s.connOpts.getLang()
	if errors.Is(e, srvconn.ErrK8sNoPrivileged) {
		return lang.T("Deployment permission denied")
	}
	if strings.Contains(errMsg, UnAuth) || strings.Contains(errMsg, LoginFailed) {
		return lang.T("Authentication failed")
	}
	if strings.Contains(errMsg, ConnectRefusedErr) {
		return lang.T("Connection refused")
	}
	if strings.Contains(errMsg, IoTimeoutErr) {
		return lang.T("i/o timeout")
	}
	if strings.Contains(errMsg, NoRouteErr) {
		return lang.T("No route to host")
	}
	if strings.Contains(errMsg, networkUnreachable) {
		return lang.T("network is unreachable")
	}
	return errMsg
}

func ReplaceURLHostAndPort(originUrl *url.URL, ip string, port int) string {
	if originUrl == nil {
		return ""
	}
	cleanHost := strings.Trim(ip, "[]")
	isDefaultPort := (strings.EqualFold(originUrl.Scheme, "https") && port == 443) ||
		(strings.EqualFold(originUrl.Scheme, "http") && port == 80)
	var newHost string
	if isDefaultPort {
		if strings.Contains(cleanHost, ":") {
			newHost = "[" + cleanHost + "]"
		} else {
			newHost = cleanHost
		}
	} else {
		newHost = net.JoinHostPort(cleanHost, strconv.Itoa(port))
	}
	newUrl := *originUrl
	newUrl.Host = newHost
	return newUrl.String()
}
