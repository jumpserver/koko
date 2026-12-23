package core

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jumpserver/koko/internal/dbconn"
	"github.com/jumpserver/koko/pkg/chen/dialect"
	"github.com/jumpserver/koko/pkg/chen/mongoservice"
	"github.com/jumpserver/koko/sdk-go/model"
)

func managedConnectionConfig(token model.ConnectToken) (ConnectionConfig, error) {
	port := token.Asset.ProtocolPort(token.Protocol)
	if port < 1 || port > 65535 {
		return ConnectionConfig{}, errors.New("invalid_authorized_database_port")
	}
	protocol := token.Protocol
	settings := token.Platform.GetProtocol(protocol).Setting
	tenant := ""
	if strings.EqualFold(token.Platform.Type.Value, "oceanbase") {
		protocol = "oceanbase"
		tenant, _ = settings["tenant_mode"].(string)
	}
	d, err := dialect.ParseProtocol(protocol, tenant)
	if err != nil {
		return ConnectionConfig{}, err
	}
	c := dbconn.FromToken(token)
	c.Dialect = string(d)
	switch d {
	case dialect.MongoDB:
		method := token.ConnectMethod
		if method.Component != "chen" || method.Type != "web" || method.Value != "web_gui" {
			return ConnectionConfig{}, errors.New("workbench_method_required")
		}
		for name, target := range map[string]*string{
			"auth_source":        &c.MongoAuthSource,
			"connection_options": &c.MongoConnectionOptions,
		} {
			if raw, exists := settings[name]; exists {
				value, ok := raw.(string)
				if !ok {
					return ConnectionConfig{}, mongoservice.ConfigError("MongoDB " + name + " must be a string")
				}
				*target = value
			}
		}
		if err := mongoservice.ValidateConfig(c); err != nil {
			return ConnectionConfig{}, err
		}
	case dialect.ClickHouse:
		if value, configured := settings["transport"]; configured {
			transport, _ := value.(string)
			c.Transport = strings.ToLower(strings.TrimSpace(transport))
			if c.Transport != "http" && c.Transport != "native" {
				return ConnectionConfig{}, errors.New("invalid_clickhouse_transport_option")
			}
		} else {
			switch c.Port {
			case 8123, 8443:
				c.Transport = "http"
			case 9000, 9440:
				c.Transport = "native"
			default:
				c.Transport = "auto"
			}
		}
	case dialect.SQLServer:
		encrypt := true
		if value, ok := settings["encrypt"]; ok {
			encrypt, err = strconv.ParseBool(fmt.Sprint(value))
			if err != nil {
				return ConnectionConfig{}, errors.New("invalid_sqlserver_encrypt_option")
			}
		}
		if encrypt && !c.TLS.Enabled {
			c.TLS.Enabled = true
			c.TLS.InsecureSkipVerify = true
		}
	}
	return c, nil
}
