package recorderstorage

import (
	"errors"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"

	"github.com/jumpserver/koko/pkg/logger"
)

type OSSReplayStorage struct {
	Endpoint  string
	Bucket    string
	AccessKey string
	SecretKey string
}

var ossClients clientCache[OSSReplayStorage, oss.Bucket]

func (o OSSReplayStorage) Upload(gZipFilePath, target string) (err error) {
	// 创建OSSClient实例。如果 endpoint 是空，会造成 panic，所以需要检查一下
	if o.Endpoint == "" {
		logger.Error("OSS endpoint is empty")
		return ErrEmptyEndpoint
	}
	bucket, err := ossClients.get(o, func() (*oss.Bucket, error) {
		client, err := oss.New(o.Endpoint, o.AccessKey, o.SecretKey, oss.Timeout(30, 120))
		if err != nil {
			return nil, err
		}
		return client.Bucket(o.Bucket)
	})
	if err != nil {
		return err
	}
	return bucket.PutObjectFromFile(target, gZipFilePath)
}

func (o OSSReplayStorage) TypeName() string {
	return "oss"
}

var ErrEmptyEndpoint = errors.New("oss endpoint is empty")
