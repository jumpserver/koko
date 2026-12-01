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
	prefix := strings.Repeat("#", domain.MaxExtractedTextBytes-1)
	for _, tc := range []struct {
		name, start, want string
		sensitive         bool
	}{
		{name: "plain text", start: prefix + "#", want: prefix + "#"},
		{name: "split UTF-8 character", start: prefix + "你", want: prefix},
		{name: "sensitive content beyond 32 KiB", start: prefix[:33*1024] + "\npassword=test\n", sensitive: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := tc.start + strings.Repeat("#", size-len(tc.start))
			body := strings.NewReader(header + content + "\r\n--form--\r\n")
			form, err := multipart.NewReader(body, "form").ReadForm(size)
			if err != nil {
				t.Fatal(err)
			}
			artifact, err := s.CreateArtifact(t.Context(), principal, form.File["file"][0], "file")
			if tc.sensitive {
				var rejection *Error
				if !errors.As(err, &rejection) || rejection.Code != "artifact_sensitive" {
					t.Fatalf("expected sensitive artifact rejection, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if artifact.ExtractedText != tc.want {
				t.Fatalf("incorrect script excerpt (%d bytes)", len(artifact.ExtractedText))
			}
		})
	}
}
