package proxy

import (
	"net/url"
	"strings"

	storage "github.com/jumpserver/koko/pkg/proxy/recorderstorage"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

type StorageType interface {
	TypeName() string
}

type Storage interface {
	Upload(gZipFile, target string) error
	StorageType
}

type ReplayStorage interface {
	Storage
}

type FTPFileStorage interface {
	Storage
}

func GetStorage(conf *model.TerminalConfig) Storage {
	cfg := conf.ReplayStorage
	switch cfg.TypeName {
	case "azure":
		var (
			accountName    string
			accountKey     string
			containerName  string
			endpointSuffix string
		)
		endpointSuffix = cfg.EndpointSuffix
		accountName = cfg.AccountName
		accountKey = cfg.AccountKey
		containerName = cfg.ContainerName
		if endpointSuffix == "" {
			endpointSuffix = "core.chinacloudapi.cn"
		}
		return storage.AzureReplayStorage{
			AccountName:    accountName,
			AccountKey:     accountKey,
			ContainerName:  containerName,
			EndpointSuffix: endpointSuffix,
		}
	case "oss":
		var (
			endpoint  string
			bucket    string
			accessKey string
			secretKey string
		)

		endpoint = cfg.Endpoint
		bucket = cfg.Bucket
		accessKey = cfg.AccessKey
		secretKey = cfg.SecretKey

		return storage.OSSReplayStorage{
			Endpoint:  endpoint,
			Bucket:    bucket,
			AccessKey: accessKey,
			SecretKey: secretKey,
		}
	case "s3", "swift", "cos":
		var (
			region    string
			endpoint  string
			bucket    string
			accessKey string
			secretKey string
		)

		bucket = cfg.Bucket
		endpoint = cfg.Endpoint
		region = cfg.Region
		accessKey = cfg.AccessKey
		secretKey = cfg.SecretKey

		if region == "" && endpoint != "" {
			region = ParseEndpointRegion(endpoint)
		}
		if bucket == "" {
			bucket = "jumpserver"
		}
		return storage.S3ReplayStorage{
			Bucket:    bucket,
			Region:    region,
			AccessKey: accessKey,
			SecretKey: secretKey,
			Endpoint:  endpoint,
		}
	case "obs":
		var (
			endpoint  string
			bucket    string
			accessKey string
			secretKey string
		)

		endpoint = cfg.Endpoint
		bucket = cfg.Bucket
		accessKey = cfg.AccessKey
		secretKey = cfg.SecretKey

		return storage.OBSReplayStorage{
			Endpoint:  endpoint,
			Bucket:    bucket,
			AccessKey: accessKey,
			SecretKey: secretKey,
		}
	case "null":
		return storage.NewNullStorage()
	default:
		return nil
	}
}

func NewReplayStorage(jmsService *service.JMService, conf *model.TerminalConfig) ReplayStorage {
	replayStorage := GetStorage(conf)
	if replayStorage == nil {
		replayStorage = storage.ServerStorage{StorageType: "server", JmsService: jmsService}
	}
	return replayStorage
}

func NewFTPFileStorage(jmsService *service.JMService, conf *model.TerminalConfig) FTPFileStorage {
	ftpStorage := GetStorage(conf)
	if ftpStorage == nil {
		ftpStorage = storage.FTPServerStorage{StorageType: "server", JmsService: jmsService}
	}
	return ftpStorage
}

func ParseEndpointRegion(s string) string {
	if strings.Contains(s, amazonawsSuffix) {
		return ParseAWSURLRegion(s)
	}
	endpoint, err := url.Parse(s)
	if err != nil {
		return s
	}
	endpoints := strings.Split(endpoint.Hostname(), ".")
	if len(endpoints) >= 3 {
		return endpoints[len(endpoints)-3]
	}
	return endpoints[0]
}

func ParseAWSURLRegion(s string) string {
	endpoint, err := url.Parse(s)
	if err != nil {
		return ""
	}
	s = endpoint.Hostname()
	s = strings.TrimSuffix(s, amazonawsCNSuffix)
	s = strings.TrimSuffix(s, amazonawsSuffix)
	regions := strings.Split(s, ".")
	return regions[len(regions)-1]
}

const (
	amazonawsCNSuffix = ".amazonaws.com.cn"
	amazonawsSuffix   = ".amazonaws.com"
)

// parseBoolValue 解析配置值为布尔类型，支持布尔值和字符串类型
func parseBoolValue(value any) bool {
	switch v := value.(type) {
	case bool:
		return v
	case string:
		return v == "true"
	default:
		return false
	}
}
