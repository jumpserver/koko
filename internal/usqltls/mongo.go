package usqltls

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/url"
	"slices"
	"strings"

	"github.com/youmark/pkcs8"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/topology"

	"github.com/jumpserver/koko/internal/dbconn"
)

// MongoServerErrors makes each node's last handshake failure available to
// error classifiers. ServerSelectionError itself unwraps only the wait error.
func MongoServerErrors(err error) error {
	var selection topology.ServerSelectionError
	if !errors.As(err, &selection) {
		return err
	}
	causes := []error{err}
	for _, server := range selection.Desc.Servers {
		if server.LastError != nil {
			causes = append(causes, server.LastError)
		}
	}
	return errors.Join(causes...)
}

func IsMongoKeyPassword(name string) bool {
	return strings.EqualFold(name, "tlsCertificateKeyFilePassword") || strings.EqualFold(name, "sslClientCertificateKeyPassword")
}

// MongoOptions also serves KoKo's account check, before the WebCLI is started.
// Leave ordinary file-based MongoDB URIs to the driver.
func (m Material) MongoOptions(u *url.URL) (*options.ClientOptions, error) {
	q := u.Query()
	ca, key := q.Get("tlsCAFile") == CAFile, q.Get("tlsCertificateKeyFile") == KeyFile
	if !ca && !key {
		return options.Client().ApplyURI(u.String()), nil
	}
	if ca {
		q.Del("tlsCAFile")
	}
	if key {
		q.Del("tlsCertificateKeyFile")
	}
	clean := *u
	clean.RawQuery = q.Encode()
	opts := options.Client().ApplyURI(clean.String())
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	if opts.TLSConfig == nil {
		return nil, dbconn.ErrInvalidTLSConfig
	}
	if ca {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(m.CA)) {
			return nil, dbconn.ErrInvalidCACertificate
		}
		opts.TLSConfig.RootCAs = pool
	}
	if key {
		certPEM := m.Cert
		if certPEM == "" {
			certPEM = m.Key // Existing MongoDB assets store a combined PEM.
		}
		keyPEM, err := mongoKeyPEM([]byte(m.Key), m.KeyPassword)
		if err != nil {
			return nil, dbconn.ErrInvalidClientCertificate
		}
		pair, err := tls.X509KeyPair([]byte(certPEM), keyPEM)
		if err != nil {
			return nil, dbconn.ErrInvalidClientCertificate
		}
		opts.TLSConfig.Certificates = []tls.Certificate{pair}
		if opts.Auth != nil && strings.EqualFold(opts.Auth.AuthMechanism, "MONGODB-X509") && opts.Auth.Username == "" {
			leaf, err := x509.ParseCertificate(pair.Certificate[0])
			if err != nil {
				return nil, dbconn.ErrInvalidClientCertificate
			}
			parts := strings.Split(leaf.Subject.String(), ",")
			slices.Reverse(parts)
			opts.Auth.Username = strings.Join(parts, ",")
		}
	}
	return opts, nil
}

func mongoKeyPEM(data []byte, password string) ([]byte, error) {
	for rest := data; len(rest) != 0; {
		block, next := pem.Decode(rest)
		if block == nil {
			break
		}
		rest = next
		if !strings.HasSuffix(block.Type, "PRIVATE KEY") {
			continue
		}
		if x509.IsEncryptedPEMBlock(block) {
			der, err := x509.DecryptPEMBlock(block, []byte(password))
			if err != nil {
				return nil, errors.New("cannot decrypt MongoDB client key")
			}
			return pem.EncodeToMemory(&pem.Block{Type: block.Type, Bytes: der}), nil
		}
		if block.Type == "ENCRYPTED PRIVATE KEY" {
			k, err := pkcs8.ParsePKCS8PrivateKey(block.Bytes, []byte(password))
			if err != nil {
				return nil, errors.New("cannot decrypt MongoDB client key")
			}
			der, err := x509.MarshalPKCS8PrivateKey(k)
			if err != nil {
				return nil, err
			}
			return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
		}
		break
	}
	return data, nil
}
