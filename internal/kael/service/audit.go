package service

import (
	"regexp"
	"strings"
)

var auditSecretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?is)-----BEGIN [^-]*PRIVATE KEY-----.*?-----END [^-]*PRIVATE KEY-----`),
	regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]+`),
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}\b`),
	regexp.MustCompile(`\bAKIA[A-Z0-9]{16}\b`),
	regexp.MustCompile(`(?i)\b(password|passphrase|secret|token|api[ _-]?key|authorization|cookie)\b\s*(?:is|[:=])\s*[^\s,;]+`),
	regexp.MustCompile(`(密码|口令|密钥|令牌|私钥)\s*(?:是|为|[:：=])\s*[^\s,，；;]+`),
}

// Only exempt complete expressions in attachments. Audit logs still redact every match.
var artifactReference = regexp.MustCompile(`^\w+[ \t]*=[ \t]*(?:` +
	`(?:self|this)(?:\.[a-zA-Z_]\w*)+(?:[ \t]+or[ \t]+(?:''|""))?|` +
	`[a-zA-Z_]\w*\.(?:strip|trim)\(\))[ \t]*;?[ \t]*\r?$`)

// "Bearer token is required" matches both the Bearer and the token assignment rules.
var artifactTokenRequirement = regexp.MustCompile(`(?i)^(?:bearer[ \t]+)?token[ \t]+is[ \t]+required[.!]?['")]*[ \t]*\r?$`)

func containsArtifactSecret(value string) bool {
	for _, pattern := range auditSecretPatterns {
		for _, match := range pattern.FindAllStringIndex(value, -1) {
			candidate, _, _ := strings.Cut(value[match[0]:], "\n")
			if artifactTokenRequirement.MatchString(candidate) {
				continue
			}
			if strings.Contains(value[match[0]:match[1]], "=") && artifactReference.MatchString(candidate) {
				continue
			}
			return true
		}
	}
	return false
}

func sanitizeAuditText(value string) string {
	result := value
	for _, pattern := range auditSecretPatterns {
		result = pattern.ReplaceAllString(result, "[REDACTED]")
	}
	return strings.TrimSpace(bounded(result, 32*1024))
}
