package koko

import (
	"context"
	"errors"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jumpserver/koko/pkg/auth"
	"github.com/jumpserver/koko/pkg/chen"
	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/exchange"
	"github.com/jumpserver/koko/pkg/httpd"
	"github.com/jumpserver/koko/pkg/i18n"
	"github.com/jumpserver/koko/pkg/lion"
	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/pkg/proxy"
	"github.com/jumpserver/koko/pkg/replay"
	"github.com/jumpserver/koko/pkg/session"
	"github.com/jumpserver/koko/pkg/sshd"
	"github.com/jumpserver/koko/pkg/webproxy"
	"github.com/jumpserver/koko/pkg/x11"

	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

type Koko struct {
	webSrv     *httpd.Server
	sshSrv     *sshd.Server
	lion       *lion.Runtime
	chen       *chen.Runtime
	webProxy   *webproxy.Server
	appContext context.Context
	cancel     context.CancelFunc
}

func (k *Koko) Start() {
	k.chen.Start()
	go k.webSrv.Start()
	go k.sshSrv.Start()
	if k.webProxy != nil {
		go k.webProxy.Start()
	}
	k.lion.Start(k.appContext)
}

func (k *Koko) Stop() {
	var shutdown sync.WaitGroup
	shutdown.Go(x11.Shutdown)
	k.chen.Stop()
	k.webSrv.Stop()
	k.sshSrv.Stop()
	if k.webProxy != nil {
		k.webProxy.Stop()
	}
	if err := auth.CloseConnectTickets(); err != nil {
		logger.Errorf("Close connect tickets store failed: %s", err)
	}
	if err := exchange.Close(); err != nil {
		logger.Errorf("Close exchange manager failed: %s", err)
	}
	k.cancel()
	k.lion.Stop()
	shutdown.Wait()
	logger.Info("Quit The KoKo")
}

func RunForever(confPath string) {
	config.Setup(confPath)
	bootstrap()
	jmsService := MustJMService()
	gracefulStop := make(chan os.Signal, 1)
	signal.Notify(gracefulStop, syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT)
	bootstrapWithJMService(jmsService)
	lionRuntime := lion.NewRuntime(jmsService)
	chenRuntime, err := chen.NewRuntime(jmsService, config.GetConf())
	if err != nil {
		logger.Fatalf("Initialize Chen: %v", err)
	}
	webSrv := httpd.NewServer(jmsService, lionRuntime, chenRuntime)
	sshSrv := sshd.NewSSHServer(jmsService)
	var webProxySrv *webproxy.Server
	if conf := config.GetConf(); conf.WebProxyEnabled {
		var err error
		recordingRoot := ""
		if conf.WebProxyRecordingEnabled {
			recordingRoot = filepath.Join(conf.DataFolderPath, replay.SessionRecordingsDir)
		}
		webProxySrv, err = webproxy.NewServer(
			conf.WebProxyBindHost,
			conf.WebProxyPort,
			recordingRoot,
			conf.WebProxyFFmpegPath,
			webproxy.NewCoreService(jmsService),
		)
		if err != nil {
			logger.Fatalf("Invalid Web proxy configuration: %s", err)
		}
		webProxySrv.SetInternalTargets(internalWebProxyTargets(conf)...)
	}
	appContext, cancel := context.WithCancel(context.Background())
	app := &Koko{
		webSrv:     webSrv,
		sshSrv:     sshSrv,
		lion:       lionRuntime,
		chen:       chenRuntime,
		webProxy:   webProxySrv,
		appContext: appContext,
		cancel:     cancel,
	}
	session.InitCommandReports(config.GetConf().DataFolderPath)
	stopReports := session.StartFTPReports(appContext, config.GetConf().DataFolderPath, jmsService)
	defer stopReports()
	recoveryCutoff := time.Now()
	go proxy.RecoverFTPFiles(appContext, jmsService, recoveryCutoff)
	app.Start()
	runTasks(jmsService, lionRuntime, chenRuntime, recoveryCutoff)
	<-gracefulStop
	app.Stop()
}

func internalWebProxyTargets(conf config.Config) []string {
	targets := []string{
		conf.CoreHost,
		conf.VideoWorkerHost,
		net.JoinHostPort(conf.RedisHost, conf.RedisPort),
		net.JoinHostPort(conf.GuaHost, conf.GuaPort),
		conf.GuacdAddrs,
	}
	// REDIS_SENTINEL_HOSTS is "<master name>/host:port,host:port".
	if _, sentinels, ok := strings.Cut(conf.RedisSentinelHosts, "/"); ok {
		targets = append(targets, sentinels)
	}
	return append(targets, conf.RedisClusters...)
}

func bootstrap() {
	i18n.Initial()
	logger.Initial()
}

func bootstrapWithJMService(jmsService *service.JMService) {
	updateEncryptConfigValue(jmsService)
	exchange.Initial()
	if conf := config.GetConf(); strings.EqualFold(conf.ShareRoomType, "redis") {
		if err := auth.InitConnectTickets(conf); err != nil {
			logger.Fatal(err)
		}
	}
}

func updateEncryptConfigValue(jmsService *service.JMService) {
	cfg := config.GlobalConfig
	encryptKey := cfg.SecretEncryptKey
	if encryptKey != "" {
		redisPassword := cfg.RedisPassword
		ret, err := jmsService.GetEncryptedConfigValue(encryptKey, redisPassword)
		if err != nil {
			logger.Error("Get encrypted config value failed: " + err.Error())
			return
		}
		if ret.Value != "" {
			cfg.UpdateRedisPassword(ret.Value)
		} else {
			logger.Error("Get encrypted config value failed: empty value")
		}
	}
}

func runTasks(jmsService *service.JMService, lionRuntime *lion.Runtime, chenRuntime *chen.Runtime, recoveryCutoff time.Time) {
	if config.GetConf().UploadFailedReplay {
		go uploadRemainReplay(jmsService, recoveryCutoff, 10*time.Minute)
	}
	if config.GetConf().UploadFailedFTPFile {
		go uploadRemainFTPFile(recoveryCutoff)
	}
	go keepHeartbeat(jmsService, lionRuntime, chenRuntime.SetControlAvailable)

	go RunConnectTokensCheck(jmsService)
}

func MustJMService() *service.JMService {
	key := MustLoadValidAccessKey()
	jmsService, err := service.NewAuthJMService(
		service.JMSCoreHost(config.GlobalConfig.CoreHost),
		service.JMSTimeOut(time.Duration(config.GlobalConfig.HttpRequestTimeout)*time.Second),
		service.JMSAccessKey(key.ID, key.Secret),
	)
	if err != nil {
		logger.Fatal("创建JMS Service 失败 " + err.Error())
		os.Exit(1)
	}
	return jmsService
}

func MustLoadValidAccessKey() model.AccessKey {
	conf := config.GlobalConfig
	var key model.AccessKey
	if err := key.LoadFromFile(conf.AccessKeyFilePath); err != nil {
		return MustRegisterTerminalAccount()
	}
	// 校验accessKey
	return MustValidKey(key)
}

func MustRegisterTerminalAccount() (key model.AccessKey) {
	conf := config.GlobalConfig
	for i := 0; i < 10; i++ {
		terminal, err := service.RegisterTerminalAccount(conf.CoreHost, string(model.Koko),
			conf.Name, conf.BootstrapToken)
		if err != nil {
			logger.Error(err.Error())
			time.Sleep(5 * time.Second)
			continue
		}
		key.ID = terminal.ServiceAccount.AccessKey.ID
		key.Secret = terminal.ServiceAccount.AccessKey.Secret
		if err := key.SaveToFile(conf.AccessKeyFilePath); err != nil {
			logger.Error("保存key失败: " + err.Error())
		}
		return key
	}
	logger.Error("注册终端失败退出")
	os.Exit(1)
	return
}

func MustValidKey(key model.AccessKey) model.AccessKey {
	conf := config.GlobalConfig
	for i := 0; i < 10; i++ {
		if err := service.ValidAccessKey(conf.CoreHost, key); err != nil {
			switch {
			case errors.Is(err, service.ErrUnauthorized):
				logger.Error("Access key unauthorized, try to register new access key")
				return MustRegisterTerminalAccount()
			default:
				logger.Error("校验 access key failed: " + err.Error())
			}
			time.Sleep(5 * time.Second)
			continue
		}
		return key
	}
	logger.Error("校验 access key failed退出")
	os.Exit(1)
	return key
}
