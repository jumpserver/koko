package service

import (
	"errors"
	"mime/multipart"
	"strings"
	"testing"

	"github.com/jumpserver/koko/internal/kael/domain"
	"github.com/jumpserver/koko/internal/kael/store"
)

func TestCreateTextArtifact(t *testing.T) {
	s := &Service{store: store.NewMemory(), artifactDir: t.TempDir(), maxArtifactBytes: 1 << 20}
	principal := domain.Principal{SubjectID: "user", OrganizationID: "org"}
	const size = 100 * 1024
	const header = "--form\r\nContent-Disposition: form-data; name=\"file\"; filename=\"main.py\"\r\nContent-Type: text/plain\r\n\r\n"
	const tail = "\n# 脚本结尾\n"
	script := strings.Repeat("#", size-len(tail)) + tail
	atLimit := strings.Repeat("#", domain.MaxExtractedTextBytes)
	for _, tc := range []struct {
		name, content, wantCode string
	}{
		{"100 KiB with UTF-8 suffix", script, ""},
		{"at text limit", atLimit, ""},
		{"over text limit", atLimit + "x", "artifact_text_too_large"},
		{"invalid UTF-8 at end", script + "\xff", "artifact_invalid_encoding"},
		{"sensitive content beyond 100 KiB", script + "password=test\n", "artifact_sensitive"},
		{"attribute reference", "    token = self.account.secret or ''\r\npassword = self.password", ""},
		{"variable cleanup", "token = token.strip()", ""},
		{"object reference and trim", "const password = this.account.password;\ntoken = token.trim();", ""},
		{"token requirement", "raise ValueError('A Kubernetes bearer token is required')", ""},
		{"credential after reference", "token = self.account.secret\ntoken = 'test-value'", "artifact_sensitive"},
		{"credential before reference", "password=test\ntoken = self.account.secret", "artifact_sensitive"},
		{"bearer before notice", "Bearer test-value\nBearer token is required", "artifact_sensitive"},
		{"literal fallback", "token = self.account.secret or 'test-value'", "artifact_sensitive"},
		{"same line credential", "token = token.strip(); password=test", "artifact_sensitive"},
		{"bearer credential", "Bearer test-value", "artifact_sensitive"},
		{"API key", "api_key = \"test-value\"", "artifact_sensitive"},
		{"private key", "-----BEGIN PRIVATE KEY-----\ntest\n-----END PRIVATE KEY-----", "artifact_sensitive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.NewReader(header + tc.content + "\r\n--form--\r\n")
			form, err := multipart.NewReader(body, "form").ReadForm(int64(len(tc.content)))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = form.RemoveAll() }()
			artifact, err := s.CreateArtifact(t.Context(), principal, form.File["file"][0], "file")
			if tc.wantCode != "" {
				var rejection *Error
				if !errors.As(err, &rejection) || rejection.Code != tc.wantCode {
					t.Fatalf("expected %s, got %v", tc.wantCode, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if artifact.ExtractedText != tc.content {
				t.Fatalf("incomplete script (%d bytes)", len(artifact.ExtractedText))
			}
		})
	}
}

func TestArtifactReferenceStillRedactedInAudit(t *testing.T) {
	if sanitizeAuditText("token = self.account.secret") != "[REDACTED]" {
		t.Fatal("attachment exceptions must not change audit redaction")
	}
}
