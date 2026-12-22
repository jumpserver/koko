package srvconn

import (
	"os"
	"testing"

	"github.com/jumpserver-dev/sdk-go/model"
)

func TestWebSFTPUploadMode(t *testing.T) {
	const azure = "SSH-2.0-AzureSSH_1.0.0"
	for _, tc := range []struct {
		from          model.LabelField
		host, version string
		write, read   int
	}{
		{model.LoginFromWeb, "myaccount.blob.core.windows.net", "", os.O_WRONLY, os.O_RDONLY},
		{model.LoginFromWeb, "A.privatelink.blob.core.chinacloudapi.cn.", "", os.O_WRONLY, os.O_RDONLY},
		{model.LoginFromWeb, "files.example.org", azure, os.O_WRONLY, os.O_RDONLY},
		{model.LoginFromWeb, "host.example.org", "SSH-2.0-OpenSSH_9.6", os.O_RDWR, os.O_RDWR},
		{model.LoginFromWeb, "a.blob.core.windows.net.example.org", "", os.O_RDWR, os.O_RDWR},
		{model.LoginFromSSH, "myaccount.blob.core.windows.net", azure, os.O_RDWR, os.O_RDWR},
	} {
		conn := SftpConn{azureBlob: isAzureBlobWebSFTP(tc.from, tc.host, tc.version)}
		write, read := conn.uploadMode(os.O_WRONLY), conn.uploadMode(os.O_RDONLY)
		if write != tc.write || read != tc.read {
			t.Errorf("%s %s %s: write mode %d, read mode %d", tc.from, tc.host, tc.version, write, read)
		}
	}
}
