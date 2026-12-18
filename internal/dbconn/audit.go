package dbconn

import "regexp"

var credentialSyntax = regexp.MustCompile(`(?i)\b(?:identified|password(?:_hash)?|passwd|pwd|passphrase|credentials?|secret|` +
	`(?:aws[ _-]?)?(?:access|secret|api|private|master)[ _-]?key(?:[ _-]?id)?|(?:aws[ _-]?)?secret[ _-]?access[ _-]?key|` +
	`(?:api|access|auth|refresh|session|security)[ _-]?token|client[ _-]?secret|authentication_string|` +
	`sp_(?:addlogin|password|addlinkedsrvlogin)|dblink(?:_connect(?:_u)?)?|openrowset|opendatasource|createuser|updateuser|changeuserpassword)\b|` +
	`[a-z][a-z0-9+.-]*://[^\s/'"]+:[^\s/'"]+@|\b(?:s3(?:Cluster)?|remote(?:Secure)?|mysql|postgresql|odbc|jdbc|mongodb|redis|azureBlobStorage)\s*\(|` +
	`-----BEGIN [^-]*PRIVATE KEY-----`)

var mongoCredentialSyntax = regexp.MustCompile(`(?i)mongodb(?:\+srv)?://|\b(?:api[_-]?secret|auth|authenticate|saslStart|saslContinue|connect|Mongo|getnonce|copydb|keyMaterial|authorization)\b`)

// HasCredentialSyntax identifies command text that may include a credential.
func HasCredentialSyntax(text string) bool { return credentialSyntax.MatchString(text) }

// MongoAuditInput protects credentials in terminal and workbench commands.
func MongoAuditInput(text string) (string, bool) {
	if mongoCredentialSyntax.MatchString(text) {
		return "[MongoDB credential command]", false
	}
	if HasCredentialSyntax(text) {
		return "[database command contains credentials]", false
	}
	return text, true
}
