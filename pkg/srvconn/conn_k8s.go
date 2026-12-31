package srvconn

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/localcommand"
	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/sdk-go/model"
)

var (
	ErrValidToken = errors.New("invalid token")

	_ ServerConnection = (*K8sCon)(nil)
)

const (
	k8sInitFilename = "init-kubectl.sh"
)

func k8sServerProtocols(platform model.Platform, server *url.URL) model.PlatformProtocols {
	port, _ := strconv.Atoi(server.Port())
	if server.Port() == "" {
		switch server.Scheme {
		case "https":
			port = 443
		case "http":
			port = 80
		}
	}
	var all, matched model.PlatformProtocols
	for _, protocol := range platform.Protocols {
		if !strings.EqualFold(protocol.Name, ProtocolK8s) {
			continue
		}
		all = append(all, protocol)
		if port > 0 && protocol.Port == port {
			matched = append(matched, protocol)
		}
	}
	if len(matched) > 0 {
		return matched
	}
	// Assets can override the platform port. A single policy still applies.
	return all
}

// K8sTLSConfig keeps the original server identity when dialing through a gateway.
func K8sTLSConfig(platform model.Platform, server *url.URL) (rest.TLSClientConfig, error) {
	cfg := rest.TLSClientConfig{Insecure: true, ServerName: server.Hostname()}
	for i, protocol := range k8sServerProtocols(platform, server) {
		value, configured := protocol.Setting["allow_invalid_cert"]
		skip, valid := value.(bool)
		if configured && !valid {
			return rest.TLSClientConfig{}, errors.New("Kubernetes allow_invalid_cert must be a boolean")
		}
		skip = !configured || skip
		if i > 0 && cfg.Insecure != skip {
			return rest.TLSClientConfig{}, errors.New("conflicting Kubernetes certificate verification settings")
		}
		cfg.Insecure = skip
	}
	if !cfg.Insecure && (server.Scheme != "https" || cfg.ServerName == "") {
		return rest.TLSClientConfig{}, errors.New("Kubernetes certificate verification requires an HTTPS server URL")
	}
	return cfg, nil
}

// ValidateK8sUserToken checks API authentication and preserves certificate verification errors.
func ValidateK8sUserToken(k8sCfg *rest.Config) error {
	client, err := kubernetes.NewForConfig(k8sCfg)
	if err != nil {
		logger.Errorf("K8sCon new config err: %s", err)
		return ErrValidToken
	}
	sar := &authorizationv1.SelfSubjectAccessReview{
		Spec: authorizationv1.SelfSubjectAccessReviewSpec{
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Verb:     "get",
				Resource: "pods",
			},
		},
	}
	authClient := client.AuthorizationV1()
	resp, err := authClient.SelfSubjectAccessReviews().Create(context.TODO(), sar, metav1.CreateOptions{})
	if err != nil {
		logger.Errorf("K8sCon check token pods auth err: %s", err)
		var certErr *tls.CertificateVerificationError
		if errors.As(err, &certErr) {
			return certErr
		}
		return ErrValidToken
	}
	logger.Debugf("K8sCon check token pods auth resp: %+v", resp)
	return nil
}

// NewK8sConnection starts an interactive kubectl session through KoKo's local proxy.
func NewK8sConnection(cfg *rest.Config, ops ...K8sOption) (*K8sCon, error) {
	if !config.GetConf().KokoPrivileged {
		return nil, ErrK8sNoPrivileged
	}

	args := &k8sOptions{
		config:   cfg,
		Username: os.Getenv("USER"),
		ExtraEnv: map[string]string{},
	}
	for _, setter := range ops {
		setter(args)
	}

	if err := ValidateK8sUserToken(cfg); err != nil {
		return nil, err
	}
	kubeProxy := NewKubectlProxyConn(args)
	err := kubeProxy.Start()
	if err != nil {
		logger.Errorf("K8sCon start proxy err: %s", err)
		return nil, fmt.Errorf("K8sCon start proxy err: %w", err)
	}

	envs := kubeProxy.Env()
	lcmd, err := startK8SLocalCommand(envs)
	if err != nil {
		logger.Errorf("K8sCon start local pty err: %s", err)
		return nil, fmt.Errorf("K8sCon start local pty err: %w", err)
	}
	err = lcmd.SetWinSize(args.win.Width, args.win.Height)
	if err != nil {
		_ = lcmd.Close()
		return nil, err
	}
	return &K8sCon{options: args, LocalCommand: lcmd, proxy: kubeProxy}, nil
}

type K8sCon struct {
	proxy   *KubectlProxyConn
	options *k8sOptions
	*localcommand.LocalCommand
}

func (k *K8sCon) KeepAlive() error {
	return nil
}

func (k *K8sCon) Close() error {
	_ = k.LocalCommand.Close()
	return k.proxy.Close()
}

type k8sOptions struct {
	config   *rest.Config
	Username string // user 系统用户名
	ExtraEnv map[string]string
	DEBUG    bool

	win Windows
}

func startK8SLocalCommand(env []string) (*localcommand.LocalCommand, error) {
	pwd, _ := os.Getwd()
	shPath := filepath.Join(pwd, k8sInitFilename)
	argv := []string{
		"--fork",
		"--pid",
		"--mount-proc",
		shPath,
	}
	return localcommand.New("unshare", argv, localcommand.WithEnv(env))
}

type K8sOption func(*k8sOptions)

func K8sUsername(username string) K8sOption {
	return func(args *k8sOptions) {
		args.Username = username
	}
}

func K8sExtraEnvs(envs map[string]string) K8sOption {
	return func(args *k8sOptions) {
		args.ExtraEnv = envs
	}
}

func K8sPtyWin(win Windows) K8sOption {
	return func(args *k8sOptions) {
		args.win = win
	}
}

func K8sDebug(debug bool) K8sOption {
	return func(args *k8sOptions) {
		args.DEBUG = debug
	}
}
