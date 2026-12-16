package service

import (
	"errors"
	"mime/multipart"
	"strings"
	"testing"

	"github.com/jumpserver/koko/internal/kael/domain"
	"github.com/jumpserver/koko/internal/kael/store"
)

func TestCreateLargeScriptArtifact(t *testing.T) {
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
