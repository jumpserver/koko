// Package usqltls carries managed WebCLI certificates across exec without
// publishing their contents in argv, the environment, or a shared directory.
package usqltls

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"os"
	"strconv"
)

const (
	Env      = "KOKO_USQL_TLS_FD"
	CAFile   = "koko-tls:ca"
	CertFile = "koko-tls:cert"
	KeyFile  = "koko-tls:key"
)

type Material struct {
	CA, Cert, Key, KeyPassword string
}

// The bundled CLI serves exactly one terminal session per process. This is
// initialized before starting the CLI and never mutated afterwards.
var session Material

func Current() Material { return session }

func Load() error {
	value := os.Getenv(Env)
	if value == "" {
		return nil
	}
	fd, err := strconv.ParseUint(value, 10, 31)
	if err != nil || fd < 3 {
		return errors.New("invalid WebCLI TLS descriptor")
	}
	if err := protectSession(); err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), "usql-tls")
	if f == nil {
		return errors.New("missing WebCLI TLS descriptor")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return errors.New("WebCLI TLS descriptor must be a pipe")
	}
	if err := os.Unsetenv(Env); err != nil {
		return err
	}
	return json.NewDecoder(f).Decode(&session)
}

func ReadFile(path string) ([]byte, error) {
	var content string
	switch path {
	case CAFile:
		content = session.CA
	case CertFile:
		content = session.Cert
	case KeyFile:
		content = session.Key
	default:
		return os.ReadFile(path)
	}
	if content == "" {
		return nil, errors.New("missing WebCLI TLS material")
	}
	return []byte(content), nil
}

func LoadKeyPair(cert, key string) (tls.Certificate, error) {
	c, err := ReadFile(cert)
	if err != nil {
		return tls.Certificate{}, err
	}
	k, err := ReadFile(key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.X509KeyPair(c, k)
}

func (m Material) WriteToPipe(w *os.File) {
	defer w.Close()
	// The receiver rejects incomplete JSON; early child exit closes the pipe.
	_ = json.NewEncoder(w).Encode(m)
}
