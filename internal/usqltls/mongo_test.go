package usqltls

import (
	"crypto/x509"
	"encoding/pem"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/youmark/pkcs8"
)

func TestMongoSessionCertificates(t *testing.T) {
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	cert := server.TLS.Certificates[0]
	der, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	crt := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}))
	key := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	u := &url.URL{Scheme: "mongodb", Host: "localhost", Path: "/", RawQuery: url.Values{
		"tls": {"true"}, "tlsCAFile": {CAFile}, "tlsCertificateKeyFile": {KeyFile},
	}.Encode()}
	encrypted, err := pkcs8.MarshalPrivateKey(cert.PrivateKey, []byte("fixture"), nil)
	if err != nil {
		t.Fatal(err)
	}
	encryptedPEM := string(pem.EncodeToMemory(&pem.Block{Type: "ENCRYPTED PRIVATE KEY", Bytes: encrypted}))
	for _, m := range []Material{
		{CA: crt, Key: crt + key},
		{CA: crt, Cert: crt, Key: key},
		{CA: crt, Key: crt + encryptedPEM, KeyPassword: "fixture"},
	} {
		opts, err := m.MongoOptions(u)
		if err != nil {
			t.Fatal(err)
		}
		if opts.TLSConfig.RootCAs == nil || len(opts.TLSConfig.Certificates) != 1 {
			t.Fatal("MongoDB must load the session CA and client identity")
		}
	}
	if _, err := (Material{}).MongoOptions(u); err == nil {
		t.Fatal("missing session certificates must fail")
	}
}
