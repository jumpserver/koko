package go_ora

import (
	"context"
	"fmt"
	"strconv"

	"github.com/sijms/go-ora/v2/configurations"
	"github.com/sijms/go-ora/v2/network"
)

type DBVersion struct {
	Info            string
	Text            string
	Number          uint16
	MajorVersion    int
	MinorVersion    int
	PatchsetVersion int
	// isDb10gR20OrHigher bool
	// isDb11gR10OrHigher bool
}

// loginVersion uses the server's release number from this session's login
// reply. The driver consumes only the numeric version. Callers of GetDBVersion
// still get the full product banner via the explicit version request.
func (conn *Connection) loginVersion(ctx context.Context) (*DBVersion, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s, cfg := conn.session, conn.connOption
	if s.TTCVersion == 16 && s.HasEOSCapability && s.HasFSAPCapability &&
		cfg.AuthType == configurations.Normal && cfg.DBAPrivilege == configurations.NONE &&
		cfg.JSONAsText && cfg.Lob == configurations.STREAM {
		value := conn.SessionProperties["AUTH_VERSION_NO"]
		// A canonical decimal release for major 23 is always nine digits.
		if n, err := strconv.ParseUint(value, 10, 32); err == nil && len(value) == 9 && n>>24 == 23 {
			return decodeDBVersion("", int(n)), nil
		}
	}
	return GetDBVersion(s)
}

// GetDBVersion requests the server's version and full product banner.
func GetDBVersion(session *network.Session) (*DBVersion, error) {
	session.ResetBuffer()
	session.PutBytes(3, 0x3B, 0, 1)
	// session.PutUint(1, 1, false, false)
	session.PutUint(0x100, 2, true, true)
	session.PutBytes(1, 1)
	// session.PutUint(1, 1, false, false)
	// session.PutUint(1, 1, false, false)
	if session.TTCVersion >= 11 {
		session.PutUint(1, 4, true, true)
	}
	err := session.Write()
	if err != nil {
		return nil, err
	}
	msg, err := session.GetByte()
	if err != nil {
		return nil, err
	}
	if msg != 8 {
		return nil, fmt.Errorf("message code error: received code %d and expected code is 8", msg)
	}
	length, err := session.GetInt(2, true, true)
	if err != nil {
		return nil, err
	}
	info, err := session.GetString(int(length))
	if err != nil {
		return nil, err
	}
	number, err := session.GetInt(4, true, true)
	if err != nil {
		return nil, err
	}
	return decodeDBVersion(info, number), nil
}

func decodeDBVersion(info string, number int) *DBVersion {
	version := (number>>24&0xFF)*1000 + (number>>20&0xF)*100 + (number>>12&0xF)*10 + (number >> 8 & 0xF)
	text := fmt.Sprintf("%d.%d.%d.%d.%d", number>>24&0xFF, number>>20&0xF,
		number>>12&0xF, number>>8&0xF, number&0xFF)

	return &DBVersion{
		Info:            info,
		Text:            text,
		Number:          uint16(version),
		MajorVersion:    int(number >> 24 & 0xFF),
		MinorVersion:    int(number >> 20 & 0xF),
		PatchsetVersion: int(number >> 8 & 0xF),
	}
}
