package proxy

import (
	"regexp"
	"strings"

	"github.com/jumpserver-dev/sdk-go/model"
	"github.com/jumpserver/koko/pkg/srvconn"
)

// Only a complete, single credential assignment with an unambiguous boundary is
// reviewable. Dialect extensions, dynamic SQL and multi-statement batches that
// contain credential syntax get a fixed label so their values never enter Core.
const sqlPrincipal = "(?:[a-z_][a-z_0-9$#]*|`[a-z_0-9.$#-]+`" + `|"[a-z_0-9.$#-]+"|'[a-z_0-9.$#-]+'|\[[a-z_0-9.$#-]+\])`

var credentialAssignment = regexp.MustCompile(`(?is)^(\s*(?:create|alter)\s+(?:user|role|login)\s+` + sqlPrincipal +
	`(?:\s*@\s*'(?:[a-z_0-9.%-]+)')?\s+(?:(?:with\s+)?(?:encrypted\s+)?password\s*(?:=\s*)?|identified\s+(?:with\s+[a-z_0-9]+\s+)?(?:by|as)\s+))` +
	`(?:N?'(?:[^'\\]|'')*'|"(?:[^"\\]|"")*"|[a-z_0-9$#]+)(\s*;?\s*)$`)

var credentialSyntax = regexp.MustCompile(`(?i)\b(?:identified|password(?:_hash)?|passwd|pwd|passphrase|credentials?|secret|` +
	`(?:aws[ _-]?)?(?:access|secret|api|private|master)[ _-]?key(?:[ _-]?id)?|(?:aws[ _-]?)?secret[ _-]?access[ _-]?key|` +
	`(?:api|access|auth|refresh|session|security)[ _-]?token|client[ _-]?secret|authentication_string|` +
	`sp_(?:addlogin|password|addlinkedsrvlogin)|dblink(?:_connect(?:_u)?)?|openrowset|opendatasource|createuser|updateuser|changeuserpassword)\b|` +
	`[a-z][a-z0-9+.-]*://[^\s/'"]+:[^\s/'"]+@|\b(?:s3(?:Cluster)?|remote(?:Secure)?|mysql|postgresql|odbc|jdbc|mongodb|redis|azureBlobStorage)\s*\(|` +
	`-----BEGIN [^-]*PRIVATE KEY-----`)

// These client commands can take a new credential as an unnamed argument.
var redisCredentialSyntax = regexp.MustCompile(`(?i)^\s*["']?(?:(?:auth|hello|migrate)["']?\s+|acl["']?\s+["']?setuser\b|` +
	`(?:config|sentinel)["']?\s+["']?(?:set|config)\b.*(?:pass|auth|secret))`)
var mongoCredentialSyntax = regexp.MustCompile(`(?i)\b(?:auth|authenticate|saslStart|saslContinue|connect|Mongo|getnonce|copydb|keyMaterial|authorization)\b`)

func databaseCommandSource(source int) string {
	if source == model.CommandSourceAI {
		return "ai"
	}
	return "manual"
}

func (s *Server) isDatabaseSession() bool {
	return s.connOpts != nil && s.connOpts.authInfo != nil && isDatabaseProtocol(s.connOpts.authInfo.Protocol)
}

func (s *Server) containsSessionCredential(text string) bool {
	token := s.connOpts.authInfo
	secrets := []string{token.Value, token.Asset.SecretInfo.ClientKey, token.Account.Secret}
	if s.account != nil {
		secrets = append(secrets, s.account.Secret)
	}
	if s.gateway != nil {
		secrets = append(secrets, s.gateway.Account.Secret)
	}
	for _, secret := range secrets {
		if secret != "" && strings.Contains(text, secret) {
			return true
		}
	}
	return false
}

func (s *Server) databaseDisplayInput(text string) (string, bool) {
	if s.containsSessionCredential(text) {
		return "[command contains a session credential]", false
	}
	switch s.connOpts.authInfo.Protocol {
	case srvconn.ProtocolRedis:
		if redisCredentialSyntax.MatchString(text) {
			return "[Redis administrative command]", false
		}
	case srvconn.ProtocolMongoDB:
		if mongoCredentialSyntax.MatchString(text) {
			return "[MongoDB credential command]", false
		}
	}
	if !credentialSyntax.MatchString(text) {
		return text, true
	}
	switch s.connOpts.authInfo.Protocol {
	case srvconn.ProtocolRedis, srvconn.ProtocolMongoDB:
	default:
		if match := credentialAssignment.FindStringSubmatch(text); match != nil {
			return match[1] + "'[redacted]'" + match[2], true
		}
	}
	return "[database command contains credentials]", false
}

// CommandDisplay returns the representation safe to include in tool progress or a result.
func (s *Server) CommandDisplay(command string) string {
	if !s.isDatabaseSession() {
		return command
	}
	display, _ := s.databaseDisplayInput(command)
	return display
}
