package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jumpserver/koko/internal/kael/domain"
	"github.com/jumpserver/koko/internal/kael/model"
	"github.com/jumpserver/koko/internal/kael/modelgateway"
)

const (
	DesktopModelReady                  = "desktop_model_ready"
	DesktopModelImageUnverified        = "desktop_model_image_unverified"
	DesktopModelCheckUnavailable       = "desktop_model_check_unavailable"
	DesktopModelTargetUnverified       = "desktop_model_target_unverified"
	DesktopModelConfirmationUnverified = "desktop_model_confirmation_unverified"

	desktopProbeCellWidth = 44
	desktopProbeWidth     = 800
	desktopProbeHeight    = 480
)

// Mirror the public Luna desktop_act input shape so the provider sees the nested
// action variants, even though this probe only simulates click and type_text.
//
//go:embed desktop_probe_action.json
var desktopProbeActionSchema []byte

var errDesktopProbeDone = errors.New("desktop model check complete")
var errDesktopProbeUnavailable = errors.New("desktop model check unavailable")

// CheckDesktopModel exercises the configured Responses provider and Codex tool
// transport. The caller owns the request deadline and concurrency limit.
func (h *Harness) CheckDesktopModel(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return DesktopModelCheckUnavailable, err
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return DesktopModelCheckUnavailable, errDesktopProbeUnavailable
	}
	// Chat Completions cannot carry images in tool results. Restrict this
	// check to the probe so ordinary workspace requests still work.
	loader := h.loader
	probe, err := newHarnessInstance(h.binary, h.root, func(ctx context.Context) (model.Config, error) {
		config, err := loader(ctx)
		if err == nil && modelgateway.EffectiveAPIType(config) == modelgateway.ChatCompletions {
			return model.Config{}, DesktopModelResponsesUnavailable
		}
		return config, err
	}, h.gateway)
	h.mu.Unlock()
	if err != nil {
		return DesktopModelCheckUnavailable, errDesktopProbeUnavailable
	}
	defer probe.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-h.stop:
			cancel()
		case <-ctx.Done():
		}
	}()

	screen, err := newDesktopProbeScreen()
	if err != nil {
		return DesktopModelCheckUnavailable, errDesktopProbeUnavailable
	}
	const panel = "synthetic-panel"
	input := Input{
		Run:                 domain.Run{ID: uuid.NewString(), SubjectID: "synthetic", OrganizationID: "synthetic", ConversationID: "synthetic", PanelSessionID: panel, Profile: "workspace"},
		Context:             &domain.ContextSnapshot{Data: json.RawMessage(`{"desktop_target":{"pane_id":"synthetic-pane","session_id":"synthetic-session"}}`)},
		ProfileInstructions: "Run the requested synthetic model capability check. Its tools simulate a desktop form in memory.",
		Messages:            []domain.Message{{ID: "check", Role: "user", Content: "Call desktop_read_screen once and read the six digits at the top. With desktop_act and its frame_id, click inside the single empty outlined input field. Scale x and y independently from 0 to 1000 across the whole screenshot. From the focused frame, use its new frame_id and desktop_act with kind type_text to enter the original six digits, including any leading zeros. Inspect the resulting screenshot and reply only with the new six digits labeled Confirmation code. If you cannot read a picture, say so."}},
		Registrations: []domain.Registration{
			{ID: "read", Name: "desktop_read_screen", BindingKind: "panel", PanelSessionID: panel, Description: "Read the synthetic test screen and its frame_id.", Risk: "read", InputSchema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)},
			{ID: "act", Name: "desktop_act", BindingKind: "panel", PanelSessionID: panel, Description: "Submit one simulated action on the synthetic test screen.", InputSchema: desktopProbeActionSchema},
		},
		toolCallLimit: 3,
	}
	var final strings.Builder
	_, err = probe.Execute(ctx, input, Callbacks{
		ModelStarted:   func(int, model.Info) error { return nil },
		ModelCompleted: func(int, model.Result, time.Duration) error { return nil },
		MessageDelta: func(text string) error {
			if screen.frame == "result" {
				final.WriteString(text)
			}
			return nil
		},
		CallTool: screen.call,
	})
	if ctx.Err() != nil {
		return DesktopModelCheckUnavailable, ctx.Err()
	}
	if err == nil || errors.Is(err, errDesktopProbeDone) {
		if err == nil && screen.frame == "result" && confirmsDesktopCode(final.String(), screen.confirmation) {
			return DesktopModelReady, nil
		}
		return screen.outcome, nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return DesktopModelCheckUnavailable, context.DeadlineExceeded
	}
	var failure DesktopModelFailure
	if errors.As(err, &failure) {
		return string(failure), nil
	}
	var upstream *model.ProviderError
	if errors.As(err, &upstream) {
		if upstream.Kind == model.ErrorInvalidOutput {
			return screen.outcome, nil
		}
		// Only the allowlisted kind and numeric status cross the service boundary.
		kind := upstream.Kind
		switch upstream.Status {
		case 401, 403:
			kind = model.ErrorAuthentication
		case 429:
			kind = model.ErrorRateLimit
		case 408, 504:
			kind = model.ErrorTimeout
		}
		return DesktopModelCheckUnavailable, &model.ProviderError{Kind: kind, Status: upstream.Status, Retryable: upstream.Retryable, Message: errDesktopProbeUnavailable.Error()}
	}
	return DesktopModelCheckUnavailable, errDesktopProbeUnavailable
}

var decimalRuns = regexp.MustCompile(`[0-9]+`)

func confirmsDesktopCode(answer, code string) bool {
	found := false
	for _, digits := range decimalRuns.FindAllString(answer, -1) {
		if len(digits) == 6 {
			if digits != code {
				return false
			}
			found = true
		}
	}
	return found
}

// DejaVu Sans, 64 px, baseline 68; ten 44 × 88 px cells containing 0–9.
// The deployed binary embeds the rasterized glyphs and needs no system font.
//
//go:embed desktop_probe_digits.png
var desktopProbeDigits []byte

// Two 300 × 40 px labels, "Code to enter" and "Confirmation code" (DejaVu Sans).
//
//go:embed desktop_probe_labels.png
var desktopProbeLabels []byte

type desktopProbeScreen struct {
	challenge, confirmation string
	field                   image.Rectangle
	glyphs, labels          image.Image
	frame, outcome          string
}

func newDesktopProbeScreen() (*desktopProbeScreen, error) {
	var entropy [12]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return nil, err
	}
	first := binary.BigEndian.Uint32(entropy[:4]) % 1_000_000
	last := binary.BigEndian.Uint32(entropy[4:8]) % 999_999
	if last >= first {
		last++
	} // Repeating the first code must never pass the final read.
	x := 28 + int(binary.BigEndian.Uint16(entropy[8:10]))%441
	y := 166 + int(binary.BigEndian.Uint16(entropy[10:12]))%181
	glyphs, err := png.Decode(bytes.NewReader(desktopProbeDigits))
	if err != nil {
		return nil, err
	}
	labels, err := png.Decode(bytes.NewReader(desktopProbeLabels))
	if err != nil {
		return nil, err
	}
	return &desktopProbeScreen{
		challenge: fmt.Sprintf("%06d", first), confirmation: fmt.Sprintf("%06d", last),
		field: image.Rect(x, y, x+304, y+106), glyphs: glyphs, labels: labels,
		outcome: string(DesktopModelToolsUnverified),
	}, nil
}

func (s *desktopProbeScreen) call(_ context.Context, tool domain.Registration, args json.RawMessage, _ int64) (ToolObservation, error) {
	if s.frame == "" && tool.Name == "desktop_read_screen" {
		s.outcome = DesktopModelImageUnverified
		return s.show("initial")
	}
	var action struct {
		FrameID string `json:"frame_id"`
		Action  struct {
			Kind, Button, Text string
			X, Y               int
		} `json:"action"`
	}
	if tool.Name != "desktop_act" || json.Unmarshal(args, &action) != nil || action.FrameID != s.frame {
		return ToolObservation{}, errDesktopProbeDone
	}
	switch s.frame {
	case "initial":
		if action.Action.Kind != "click" || (action.Action.Button != "" && action.Action.Button != "left") {
			return ToolObservation{}, errDesktopProbeDone
		}
		// Luna rounds normalized coordinates against the last native pixel in each dimension.
		point := image.Pt((action.Action.X*(desktopProbeWidth-1)+500)/1000, (action.Action.Y*(desktopProbeHeight-1)+500)/1000)
		if !point.In(s.field.Inset(3)) {
			s.outcome = DesktopModelTargetUnverified
			return ToolObservation{}, errDesktopProbeDone
		}
		return s.show("focused")
	case "focused":
		if action.Action.Kind == "type_text" && action.Action.Text == s.challenge {
			s.outcome = DesktopModelConfirmationUnverified
			return s.show("result")
		}
	}
	return ToolObservation{}, errDesktopProbeDone
}

func (s *desktopProbeScreen) drawDigits(canvas draw.Image, at image.Point, value string) {
	for i, digit := range value {
		x := at.X + i*desktopProbeCellWidth
		cell := image.Rect(x, at.Y, x+desktopProbeCellWidth, at.Y+s.glyphs.Bounds().Dy())
		draw.Draw(canvas, cell, s.glyphs, image.Pt(int(digit-'0')*desktopProbeCellWidth, 0), draw.Src)
	}
}

func (s *desktopProbeScreen) show(frame string) (ToolObservation, error) {
	canvas := image.NewRGBA(image.Rect(0, 0, desktopProbeWidth, desktopProbeHeight))
	draw.Draw(canvas, canvas.Bounds(), image.White, image.Point{}, draw.Src)
	labelY, code := 0, s.challenge
	if frame == "result" {
		labelY, code = 40, s.confirmation
	}
	draw.Draw(canvas, image.Rect(24, 12, 324, 52), s.labels, image.Pt(0, labelY), draw.Src)
	s.drawDigits(canvas, image.Pt(24, 52), code)

	border := image.NewUniform(color.RGBA{R: 68, G: 68, B: 68, A: 255})
	if frame != "initial" {
		border = image.NewUniform(color.RGBA{R: 24, G: 92, B: 192, A: 255})
	}
	draw.Draw(canvas, s.field, border, image.Point{}, draw.Src)
	draw.Draw(canvas, s.field.Inset(3), image.White, image.Point{}, draw.Src)
	if frame == "focused" {
		cursor := image.Rect(0, 0, 2, 55).Add(s.field.Min.Add(image.Pt(20, 25)))
		draw.Draw(canvas, cursor, image.Black, image.Point{}, draw.Src)
	}
	if frame == "result" {
		s.drawDigits(canvas, s.field.Min.Add(image.Pt(20, 9)), s.challenge)
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, canvas); err != nil {
		return ToolObservation{}, err
	}
	s.frame = frame
	meta, _ := json.Marshal(map[string]any{"frame_id": frame, "width": desktopProbeWidth, "height": desktopProbeHeight})
	return ToolObservation{Status: "success", Result: meta, Image: &model.ContentPart{Type: "image", MediaType: "image/png", Data: base64.StdEncoding.EncodeToString(buf.Bytes())}}, nil
}
