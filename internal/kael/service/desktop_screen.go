package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"io"
	"mime/multipart"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jumpserver/koko/internal/kael/domain"
	"github.com/jumpserver/koko/internal/kael/model"
	"github.com/jumpserver/koko/internal/kael/ports"
	agentruntime "github.com/jumpserver/koko/internal/kael/runtime"
)

const (
	MaxDesktopScreenBytes  = 1 << 20
	maxDesktopScreenPixels = 4_000_000
	maxDesktopScreens      = 16
	desktopScreenTTL       = 2 * time.Minute
)

type desktopScreen struct {
	ref, mediaType string
	width, height  int
	data           []byte
	expires        time.Time
}

// A call ID identifies one immutable, dispatched invocation on the original panel.
// Only the bound tool may upload a frame; the model cannot supply an image URL.
type desktopScreenCache struct {
	mu     sync.Mutex
	byCall map[string]desktopScreen
	closed bool
}

func (c *desktopScreenCache) prune(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for callID, item := range c.byCall {
		if !now.Before(item.expires) {
			delete(c.byCall, callID)
		}
	}
}

func (c *desktopScreenCache) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.byCall = nil
}

func (c *desktopScreenCache) remove(callID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.byCall, callID)
}

func (c *desktopScreenCache) put(callID string, item desktopScreen) (string, error) {
	now := time.Now()
	c.prune(now)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return "", serviceError(Unavailable, "screen_cache_closed", "desktop screenshot service is stopping", nil)
	}
	if old, ok := c.byCall[callID]; ok {
		if !bytes.Equal(old.data, item.data) {
			return "", serviceError(Conflict, "screen_upload_conflict", "this invocation already uploaded a different frame", nil)
		}
		return old.ref, nil
	}
	if len(c.byCall) >= maxDesktopScreens {
		return "", serviceError(RateLimited, "screen_cache_full", "desktop screenshot cache is full", nil)
	}
	if c.byCall == nil {
		c.byCall = make(map[string]desktopScreen)
	}
	item.ref, item.expires = uuid.NewString(), now.Add(desktopScreenTTL)
	c.byCall[callID] = item
	return item.ref, nil
}

func (c *desktopScreenCache) get(callID, ref string) (desktopScreen, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	item, ok := c.byCall[callID]
	if !ok || item.ref != ref || !time.Now().Before(item.expires) {
		return desktopScreen{}, false
	}
	return item, true
}

func desktopToolName(name string) bool {
	return name == "desktop_read_screen" || name == "desktop_act"
}

func desktopRegistration(r *domain.Registration) bool {
	return r.BindingKind == "panel" && r.Namespace == "luna.workspace" && desktopToolName(r.Name)
}

func desktopTool(run *domain.Run, call *domain.ToolCall) bool {
	return run.Profile == "workspace" && call.PanelSessionID == run.PanelSessionID &&
		call.RunID == run.ID && call.BindingKind != "service" && desktopToolName(call.ToolName)
}

func readDesktopScreen(header *multipart.FileHeader) (desktopScreen, error) {
	if header == nil || header.Size <= 0 {
		return desktopScreen{}, serviceError(Invalid, "invalid_screen", "desktop screenshot is empty", nil)
	}
	if header.Size > MaxDesktopScreenBytes {
		return desktopScreen{}, serviceError(Invalid, "screen_too_large", "desktop screenshot must contain at most 1 MiB", nil)
	}
	file, err := header.Open()
	if err != nil {
		return desktopScreen{}, serviceError(Invalid, "invalid_screen", "desktop screenshot could not be opened", err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, MaxDesktopScreenBytes+1))
	if err != nil || int64(len(data)) != header.Size {
		return desktopScreen{}, serviceError(Invalid, "invalid_screen", "desktop screenshot has invalid content", err)
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || format != "png" && format != "jpeg" || config.Width < 1 || config.Height < 1 || config.Width > maxDesktopScreenPixels/config.Height {
		return desktopScreen{}, serviceError(Invalid, "invalid_screen", "desktop screenshot must be a PNG or JPEG of at most 4 megapixels", err)
	}
	if _, _, err = image.Decode(bytes.NewReader(data)); err != nil {
		return desktopScreen{}, serviceError(Invalid, "invalid_screen", "desktop screenshot is incomplete or invalid", err)
	}
	return desktopScreen{mediaType: "image/" + format, width: config.Width, height: config.Height, data: data}, nil
}

func (s *Service) UploadDesktopScreen(ctx context.Context, principal domain.Principal, callID, runID, panelID string, file *multipart.FileHeader) (string, error) {
	if callID == "" || runID == "" || panelID == "" {
		return "", serviceError(Invalid, "screen_binding_required", "the original desktop call, run, and panel are required", nil)
	}
	frame, err := readDesktopScreen(file)
	if err != nil {
		return "", err
	}
	var ref string
	err = s.store.View(ctx, func(tx ports.Tx) error {
		run, err := tx.Run(runID, principal, false)
		if err != nil {
			return err
		}
		call, err := tx.ToolCall(callID, false)
		if err != nil {
			return err
		}
		if !desktopTool(run, call) || !principal.Owns(call.SubjectID, call.OrganizationID) || call.PanelSessionID != panelID {
			return serviceError(Forbidden, "screen_binding_mismatch", "screenshot does not belong to this desktop invocation", nil)
		}
		panel, err := tx.Panel(panelID, principal, false)
		if err != nil {
			return err
		}
		if run.State != "waiting_capability" || call.State != "dispatched" && call.State != "running" || validatePanelBinding(panel, run.ConversationID, time.Now()) != nil {
			return serviceError(Conflict, "screen_call_inactive", "the desktop invocation is no longer active", nil)
		}
		ref, err = s.desktopScreens.put(call.ID, frame)
		return err
	})
	if err != nil {
		return "", translateOrService(err)
	}
	return ref, nil
}

type desktopScreenResult struct {
	Ref     string `json:"frame_ref"`
	FrameID string `json:"frame_id"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
}

func (s *Service) validateScreenReceipt(run *domain.Run, call *domain.ToolCall, request ToolResultRequest) error {
	if !desktopTool(run, call) || !request.Done || request.Status != "success" {
		return nil
	}
	var result desktopScreenResult
	if json.Unmarshal(request.Result, &result) != nil {
		return serviceError(Invalid, "invalid_screen_result", "invalid desktop result metadata", nil)
	}
	item, ok := s.desktopScreens.get(call.ID, result.Ref)
	if !ok || request.RunID != run.ID || request.PanelSessionID != call.PanelSessionID {
		return serviceError(Conflict, "screen_binding_mismatch", "the screenshot reference is unavailable for this invocation", nil)
	}
	if result.FrameID == "" || len(result.FrameID) > domain.MaxIdentifierBytes || result.Width != item.width || result.Height != item.height {
		return serviceError(Invalid, "invalid_screen_result", "desktop frame ID and matching screenshot dimensions are required", nil)
	}
	return nil
}

func (s *Service) panelToolObservation(run *domain.Run, call *domain.ToolCall, result *domain.ToolResult) agentruntime.ToolObservation {
	observation := agentruntime.ToolObservation{ToolCallID: call.ID, Status: result.Status, Result: result.Result, Error: result.ErrorJSON}
	if desktopTool(run, call) && result.Status == "success" {
		var meta desktopScreenResult
		if json.Unmarshal(result.Result, &meta) == nil && meta.Ref != "" {
			if item, ok := s.desktopScreens.get(call.ID, meta.Ref); ok {
				observation.Image = &model.ContentPart{Type: "image", MediaType: item.mediaType, Data: base64.StdEncoding.EncodeToString(item.data)}
			} else {
				observation.Error = json.RawMessage(`{"code":"screen_expired","message":"The captured frame expired. Read the current screen. Previously submitted input may have taken effect; do not replay it."}`)
				if call.ToolName == "desktop_read_screen" {
					observation.Status = "error"
				}
			}
		}
	}
	return observation
}
