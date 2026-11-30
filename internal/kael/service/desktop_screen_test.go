package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"mime/multipart"
	"strconv"
	"testing"
	"time"

	"github.com/jumpserver/koko/internal/kael/domain"
)

func screenUpload(t *testing.T, data []byte) *multipart.FileHeader {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", "desktop.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	form, err := multipart.NewReader(&body, writer.Boundary()).ReadForm(MaxDesktopScreenBytes)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = form.RemoveAll() })
	return form.File["file"][0]
}

func TestDesktopScreenBoundResult(t *testing.T) {
	ctx := context.Background()
	s, principal, run, call, approval := approvalFixtureForTool(t, "desktop_read_screen")
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 3, 2))); err != nil {
		t.Fatal(err)
	}
	if _, err := readDesktopScreen(screenUpload(t, encoded.Bytes()[:40])); err == nil {
		t.Fatal("truncated PNG accepted")
	}
	header := screenUpload(t, encoded.Bytes())
	upload := func(p domain.Principal, panelID string) (string, error) {
		return s.UploadDesktopScreen(ctx, p, call.ID, run.ID, panelID, header)
	}
	if _, err := upload(principal, run.PanelSessionID); err == nil {
		t.Fatal("upload before dispatch")
	}
	if _, _, err := s.DecideApproval(ctx, principal, approval.ID, ApprovalDecisionRequest{Decision: "approve"}); err != nil {
		t.Fatal(err)
	}
	if err := s.dispatchToolCall(ctx, run, call); err != nil {
		t.Fatal(err)
	}
	if _, err := upload(domain.Principal{SubjectID: "other", OrganizationID: principal.OrganizationID}, run.PanelSessionID); err == nil {
		t.Fatal("cross-user upload")
	}
	if _, err := upload(principal, "other-panel"); err == nil {
		t.Fatal("cross-panel upload")
	}
	ref, err := upload(principal, run.PanelSessionID)
	if err != nil || ref == "" {
		t.Fatalf("upload: %q %v", ref, err)
	}
	if replay, err := upload(principal, run.PanelSessionID); err != nil || replay != ref {
		t.Fatalf("upload replay: %q %v", replay, err)
	}
	request := ToolResultRequest{RunID: run.ID, PanelSessionID: run.PanelSessionID, Sequence: 1, Done: true, Status: "success", Result: json.RawMessage(`{"frame_ref":"wrong","frame_id":"first","width":3,"height":2}`)}
	if _, _, err = s.SubmitToolResult(ctx, principal, call.ID, request); err == nil {
		t.Fatal("unbound reference accepted")
	}
	request.Result, _ = json.Marshal(desktopScreenResult{Ref: ref, FrameID: "first", Width: 30, Height: 2})
	if _, _, err = s.SubmitToolResult(ctx, principal, call.ID, request); err == nil {
		t.Fatal("accepted coordinates for a different image size")
	}
	request.Result, _ = json.Marshal(desktopScreenResult{Ref: ref, FrameID: "first", Width: 3, Height: 2})
	if _, duplicate, err := s.SubmitToolResult(ctx, principal, call.ID, request); err != nil || duplicate {
		t.Fatalf("receipt: %t %v", duplicate, err)
	}
	observation, err := s.waitToolResult(ctx, run, call)
	if err != nil || observation.Status != "success" || !bytes.Equal(observation.Result, request.Result) || observation.Image == nil || observation.Image.MediaType != "image/png" || observation.Image.Data != base64.StdEncoding.EncodeToString(encoded.Bytes()) {
		t.Fatalf("multimodal receipt: %+v %v", observation, err)
	}
	if _, ok := s.desktopScreens.get(call.ID, ref); ok {
		t.Fatal("screenshot retained after delivery")
	}
	if _, duplicate, err := s.SubmitToolResult(ctx, principal, call.ID, request); err != nil || !duplicate {
		t.Fatalf("metadata retry after frame removal: %t %v", duplicate, err)
	}
	if _, err = upload(principal, run.PanelSessionID); err == nil {
		t.Fatal("upload after terminal result")
	}
}

func TestDesktopActUnknownOutcome(t *testing.T) {
	ctx := context.Background()
	s, principal, run, call, approval := approvalFixtureForTool(t, "desktop_act")
	if _, _, err := s.DecideApproval(ctx, principal, approval.ID, ApprovalDecisionRequest{Decision: "approve"}); err != nil {
		t.Fatal(err)
	}
	if err := s.dispatchToolCall(ctx, run, call); err != nil {
		t.Fatal(err)
	}
	request := ToolResultRequest{RunID: run.ID, PanelSessionID: run.PanelSessionID, Sequence: 1, Done: true, Status: "success", Result: json.RawMessage(`{}`)}
	if _, _, err := s.SubmitToolResult(ctx, principal, call.ID, request); err == nil {
		t.Fatal("accepted a successful action without a post-action frame")
	}
	request.Status, request.Result = "error", nil
	request.Error = json.RawMessage(`{"message":"Input may already have reached the desktop. Read the screen."}`)
	if _, _, err := s.SubmitToolResult(ctx, principal, call.ID, request); err != nil {
		t.Fatal(err)
	}
	observation, err := s.waitToolResult(ctx, run, call)
	if err != nil || observation.Status != "error" || observation.Image != nil || !bytes.Equal(observation.Error, request.Error) {
		t.Fatalf("lost uncertain action outcome: %+v %v", observation, err)
	}
}

func TestDesktopScreenLimits(t *testing.T) {
	var cache desktopScreenCache
	item := desktopScreen{data: []byte("frame")}
	for i := 0; i < maxDesktopScreens; i++ {
		if _, err := cache.put(strconv.Itoa(i), item); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cache.put("0", desktopScreen{data: []byte("changed")}); err == nil {
		t.Fatal("replaced pending frame")
	}
	if _, err := cache.put("new", item); err == nil {
		t.Fatal("cache exceeded limit")
	}
	cache.prune(time.Now().Add(desktopScreenTTL))
	if len(cache.byCall) != 0 {
		t.Fatal("expired frames not pruned")
	}
	cache.close()
	if _, err := cache.put("new", item); err == nil {
		t.Fatal("stored a frame after shutdown")
	}
	if _, err := readDesktopScreen(screenUpload(t, []byte("not an image"))); err == nil {
		t.Fatal("non-image accepted")
	}
	if _, err := readDesktopScreen(&multipart.FileHeader{Size: MaxDesktopScreenBytes + 1}); err == nil {
		t.Fatal("oversize image accepted")
	}
}
