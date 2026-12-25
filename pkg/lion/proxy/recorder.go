package proxy

import (
	"github.com/jumpserver/koko/pkg/config"
	rootproxy "github.com/jumpserver/koko/pkg/proxy"
	"github.com/jumpserver/koko/sdk-go/service"
	"github.com/jumpserver/koko/sdk-go/storage"
)

const FTPTargetPrefix = rootproxy.FtpTargetPrefix

type FTPFileInfo = rootproxy.FTPFileInfo

type FTPFileRecorder struct {
	*rootproxy.FTPFileRecorder
	MaxStoreFileSize int64
}

func NewFTPFileRecord(jmsService *service.JMService, store storage.FTPFileStorage, maxStore int64) *FTPFileRecorder {
	inner := rootproxy.NewFTPFileRecordWithDir(jmsService, store, maxStore, func() string {
		return config.GetConf().FTPFilePath
	})
	return &FTPFileRecorder{
		FTPFileRecorder:  inner,
		MaxStoreFileSize: maxStore,
	}
}

func GetFTPFileRecorder(jmsService *service.JMService) *FTPFileRecorder {
	terminalConfig, _ := jmsService.GetTerminalConfig()
	maxSize := int64(terminalConfig.MaxStoreFTPFileSize) * 1024 * 1024
	ftpStorage := storage.NewFTPFileStorage(jmsService, terminalConfig.ReplayStorage)
	return NewFTPFileRecord(jmsService, ftpStorage, maxSize)
}

func (r *FTPFileRecorder) RemoveFtpLog(id string) {
	r.DiscardFTPFile(id)
}
