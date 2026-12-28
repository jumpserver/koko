package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jumpserver/koko/internal/kael/domain"
	"github.com/jumpserver/koko/internal/kael/model"
	"github.com/jumpserver/koko/internal/kael/modelgateway"
)

func TestDesktopProbeCallLimit(t *testing.T) {
	var events []rpcMessage
	for i := 1; i <= 4; i++ {
		events = append(events, toolEvent(i, fmt.Sprint(i), "write", fmt.Sprintf(`{"value":%d}`, i)))
	}
	session, _ := testSession(events)
	calls := 0
	_, err := runTurn(context.Background(), session, "turn", Input{toolCallLimit: 3}, testContracts(t, false), callbacksFor(func(context.Context, domain.Registration, json.RawMessage, int64) (ToolObservation, error) {
		calls++
		return ToolObservation{Status: "success"}, nil
	}))
	if calls != 3 || !errors.Is(err, errDesktopProbeDone) {
		t.Fatalf("probe executed %d calls: %v", calls, err)
	}
}

func TestDesktopProbeConfirmation(t *testing.T) {
	for answer, want := range map[string]bool{
		"012345": true, "确认码是 **012345**。": true, "123456": false,
		"The code is 012345 or 123456.": false, "0012345": false, "Done.": false,
	} {
		if confirmsDesktopCode(answer, "012345") != want {
			t.Errorf("incorrect confirmation decision for %q", answer)
		}
	}
}

// The fixture transcribes six characters and locates the outlined text field
// using only the pixels delivered to its Responses endpoint.
func readProbeDigits(screen image.Image, at image.Point) (string, error) {
	alphabet, err := png.Decode(bytes.NewReader(desktopProbeDigits))
	if err != nil {
		return "", err
	}
	glyph := func(im image.Image, at image.Point) [32]byte {
		var pixels []byte
		for y := at.Y; y < at.Y+alphabet.Bounds().Dy(); y++ {
			for x := at.X; x < at.X+desktopProbeCellWidth; x++ {
				r, _, _, _ := im.At(x, y).RGBA()
				pixels = append(pixels, byte(r>>8))
			}
		}
		return sha256.Sum256(pixels)
	}
	known := map[[32]byte]byte{}
	for n := 0; n < 10; n++ {
		known[glyph(alphabet, image.Pt(n*desktopProbeCellWidth, 0))] = '0' + byte(n)
	}
	var result []byte
	for n := 0; n < 6; n++ {
		digit, ok := known[glyph(screen, at.Add(image.Pt(n*desktopProbeCellWidth, 0)))]
		if !ok {
			return "", errors.New("screen contains unknown glyph")
		}
		result = append(result, digit)
	}
	return string(result), nil
}

func readProbeField(screen image.Image) (image.Rectangle, error) {
	bounds := screen.Bounds()
	var rect image.Rectangle
	for y := 155; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			r, g, b, _ := screen.At(x, y).RGBA()
			if (r>>8 == 68 && g>>8 == 68 && b>>8 == 68) || (r>>8 == 24 && g>>8 == 92 && b>>8 == 192) {
				rect = rect.Union(image.Rect(x, y, x+1, y+1))
			}
		}
	}
	if rect.Empty() {
		return rect, errors.New("missing input field")
	}
	return rect, nil
}

const probeModel = "gpt-5.6-sol"

func writeProbeReply(w http.ResponseWriter, step int, tool, args string) {
	w.Header().Set("Content-Type", "text/event-stream")
	emit := func(kind string, item map[string]any) {
		item["type"] = kind
		raw, _ := json.Marshal(item)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, raw)
	}
	base := map[string]any{"id": fmt.Sprint("resp_", step), "object": "response", "created_at": 1, "status": "in_progress", "model": probeModel, "output": []any{}}
	emit("response.created", map[string]any{"response": base})
	item := map[string]any{"id": fmt.Sprint("call_", step), "type": "function_call", "name": tool, "call_id": fmt.Sprint("call_", step), "arguments": args, "status": "completed"}
	if tool == "" {
		item = map[string]any{"id": "final", "type": "message", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": args}}}
	}
	emit("response.output_item.added", map[string]any{"output_index": 0, "item": item})
	emit("response.output_item.done", map[string]any{"output_index": 0, "item": item})
	base["status"], base["output"] = "completed", []any{item}
	emit("response.completed", map[string]any{"response": base})
}

func TestCheckDesktopModel(t *testing.T) {
	binary := codexBinary(t)
	for _, tc := range []struct {
		name, want string
		requests   int
	}{
		{"read, locate, enter and verify", DesktopModelReady, 4},
		{"wrong click", DesktopModelTargetUnverified, 2},
		{"cannot see screen", DesktopModelImageUnverified, 2},
		{"skips confirmation", DesktopModelConfirmationUnverified, 4},
		{"fourth tool call", DesktopModelConfirmationUnverified, 4},
		{"no tool", string(DesktopModelToolsUnverified), 1},
		{"wrong digits", DesktopModelImageUnverified, 3},
		{"image refused", string(DesktopModelImageRejected), 2},
		{"Responses refused", string(DesktopModelResponsesUnavailable), 1},
		{"authentication", DesktopModelCheckUnavailable, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := int(requests.Add(1))
				var body struct {
					Model string
					Input []map[string]any
					Tools []map[string]any
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}
				if r.URL.Path != "/v1/responses" || body.Model != probeModel || len(body.Input) == 0 {
					t.Error("invalid Responses request")
					return
				}
				if n == 1 {
					var act string
					for _, tool := range body.Tools {
						if tool["name"] == "kael_desktop_act" {
							raw, _ := json.Marshal(tool["parameters"])
							act = string(raw)
						}
					}
					if !strings.Contains(act, `"anyOf"`) || !strings.Contains(act, `"type_text"`) {
						t.Error("missing representative action schema")
					}
					switch tc.name {
					case "no tool":
						writeProbeReply(w, n, "", "Done.")
					case "authentication":
						http.Error(w, "private provider detail", 401)
					case "Responses refused":
						http.Error(w, `{"error":{"message":"Responses API is not supported"}}`, 400)
					default:
						writeProbeReply(w, n, "kael_desktop_read_screen", "{}")
					}
					return
				}
				for _, previous := range body.Input[:len(body.Input)-1] {
					if parts, ok := previous["output"].([]any); ok && len(parts) == 2 {
						if part, _ := parts[1].(map[string]any); part["type"] == "input_image" {
							t.Error("expired desktop image sent with the latest screen")
						}
					}
				}
				last := body.Input[len(body.Input)-1]
				parts, ok := last["output"].([]any)
				if last["type"] != "function_call_output" || !ok || len(parts) != 2 {
					t.Error("missing registered tool image")
					return
				}
				meta, _ := parts[0].(map[string]any)
				img, _ := parts[1].(map[string]any)
				var receipt struct {
					Result struct {
						FrameID string `json:"frame_id"`
					}
				}
				if err := json.Unmarshal([]byte(fmt.Sprint(meta["text"])), &receipt); err != nil {
					t.Error(err)
					return
				}
				pngBytes, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(fmt.Sprint(img["image_url"]), "data:image/png;base64,"))
				if err != nil {
					t.Error(err)
					return
				}
				screen, err := png.Decode(bytes.NewReader(pngBytes))
				if err != nil {
					t.Error(err)
					return
				}
				digits, err := readProbeDigits(screen, image.Pt(24, 52))
				if err != nil {
					t.Error(err)
					return
				}
				field, err := readProbeField(screen)
				if err != nil {
					t.Error(err)
					return
				}
				if strings.Contains(fmt.Sprint(meta["text"]), digits) {
					t.Error("challenge appeared in text")
				}
				var action map[string]any
				switch n {
				case 2:
					if tc.name == "image refused" {
						http.Error(w, `{"error":{"message":"input_image is not supported"}}`, 400)
						return
					}
					if tc.name == "cannot see screen" {
						writeProbeReply(w, n, "", "I cannot see the image.")
						return
					}
					x := 1000 * (field.Min.X + field.Dx()/2) / (screen.Bounds().Dx() - 1)
					y := 1000 * (field.Min.Y + field.Dy()/2) / (screen.Bounds().Dy() - 1)
					if tc.name == "wrong click" {
						x, y = 0, 0
					}
					action = map[string]any{"kind": "click", "x": x, "y": y}
				case 3:
					if tc.name == "wrong digits" {
						digits = "wrong"
					}
					action = map[string]any{"kind": "type_text", "text": digits}
				case 4:
					entered, err := readProbeDigits(screen, field.Min.Add(image.Pt(20, 9)))
					submitted := body.Input[len(body.Input)-2]
					var typed struct{ Action struct{ Text string } }
					if err != nil || json.Unmarshal([]byte(fmt.Sprint(submitted["arguments"])), &typed) != nil || entered != typed.Action.Text || entered == digits {
						t.Error("result screen needs the entered text and a different confirmation code")
						return
					}
					if tc.name == "skips confirmation" {
						digits = "Done."
					}
					if tc.name == "fourth tool call" {
						writeProbeReply(w, n, "kael_desktop_read_screen", "{}")
						return
					}
					writeProbeReply(w, n, "", digits)
					return
				default:
					t.Errorf("unexpected model request %d", n)
					return
				}
				args, _ := json.Marshal(map[string]any{"frame_id": receipt.Result.FrameID, "action": action})
				writeProbeReply(w, n, "kael_desktop_act", string(args))
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			h := fixtureHarness(t, ctx, binary, server.URL, modelgateway.Responses, probeModel)
			got, err := h.CheckDesktopModel(ctx)
			if got != tc.want || int(requests.Load()) != tc.requests || (err != nil) != (tc.name == "authentication") {
				t.Fatalf("got %s, requests=%d, err=%v", got, requests.Load(), err)
			}
			if tc.name == "authentication" {
				var provider *model.ProviderError
				if !errors.As(err, &provider) || (provider.Status != 401 && provider.Kind != model.ErrorAuthentication) || strings.Contains(err.Error(), "private") {
					t.Fatalf("unsafe or unclassified authentication error: %#v", err)
				}
			}
			dirs, err := os.ReadDir(h.root)
			if err != nil || len(dirs) != 0 || len(h.sessions) != 0 {
				t.Fatal("probe retained a session")
			}
		})
	}
}

func TestCheckDesktopModelConfigurationAndCancellation(t *testing.T) {
	started := make(chan struct{})
	h, err := newHarnessInstance("unused", t.TempDir(), func(ctx context.Context) (model.Config, error) {
		close(started)
		<-ctx.Done()
		return model.Config{}, ctx.Err()
	}, &modelgateway.Gateway{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		code, err := h.CheckDesktopModel(ctx)
		if code != DesktopModelCheckUnavailable {
			t.Errorf("cancelled probe returned %s", code)
		}
		done <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	h.loader = func(context.Context) (model.Config, error) {
		return model.Config{}, errors.New("secret configuration detail")
	}
	if code, err := h.CheckDesktopModel(context.Background()); code != DesktopModelCheckUnavailable || !errors.Is(err, errDesktopProbeUnavailable) {
		t.Fatalf("configuration failure: %s %v", code, err)
	}
	for _, config := range []model.Config{
		{APIType: modelgateway.ChatCompletions, BaseURL: "https://example.invalid/v1"},
		{APIType: modelgateway.Auto, Provider: "chat_completions", BaseURL: "https://example.invalid/v1"},
		{BaseURL: "https://example.invalid/v1/chat/completions/"},
	} {
		config.Model, config.APIKey = "configured", "fixture"
		h.loader = func(context.Context) (model.Config, error) { return config, nil }
		if code, err := h.CheckDesktopModel(context.Background()); code != string(DesktopModelResponsesUnavailable) || err != nil {
			t.Errorf("configured chat completions adapter %q: %s %v", config.APIType, code, err)
		}
	}
	for status, kind := range map[int]model.ErrorKind{429: model.ErrorRateLimit, 504: model.ErrorTimeout} {
		h.loader = func(context.Context) (model.Config, error) {
			return model.Config{}, &model.ProviderError{Status: status, Message: "secret provider detail"}
		}
		code, err := h.CheckDesktopModel(context.Background())
		var upstream *model.ProviderError
		if code != DesktopModelCheckUnavailable || !errors.As(err, &upstream) || upstream.Kind != kind || strings.Contains(err.Error(), "secret") {
			t.Fatalf("HTTP %d produced %s, %v", status, code, err)
		}
	}
}
