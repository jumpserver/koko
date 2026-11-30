package modelgateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/jumpserver/koko/internal/kael/domain"
)

type desktopHistory struct {
	screens, sent, items, outputs int
	lastTool                      string
}

// A 1 MiB screenshot fits in 2 MiB after base64 encoding and JSON framing.
// Bound the extra wire traffic to one full tool budget, even across turns.
const (
	maxFrameBytes          = 2 << 20
	maxDesktopRequestBytes = maxRequestBytes + domain.MaxToolCalls*maxFrameBytes
)

// Codex resends tool results with the thread. For known oversized histories,
// stream directly. For chunked requests keep at most one normal request as a
// fallback until we know whether an exact, unmodified pass-through is possible.
func readModelRequest(r *http.Request, responses bool) ([]byte, desktopHistory) {
	if r.ContentLength > maxRequestBytes {
		if !responses || r.ContentLength > maxDesktopRequestBytes {
			return nil, desktopHistory{}
		}
		return readDesktopScreens(r.Body)
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
	if err != nil {
		return nil, desktopHistory{}
	}
	if !responses || !bytes.Contains(body, []byte(`"input_image"`)) || !bytes.Contains(body, []byte(`"kael_desktop_`)) {
		return body, desktopHistory{}
	}
	if len(body) > maxRequestBytes {
		return readDesktopScreens(io.MultiReader(bytes.NewReader(body), r.Body))
	}
	if compact, history := readDesktopScreens(bytes.NewReader(body)); compact != nil {
		return compact, history
	}
	return body, desktopHistory{}
}

func readDesktopScreens(r io.Reader) ([]byte, desktopHistory) {
	// Hold space for the previous frame and its candidate replacement. Only
	// credit actual removals, and never read beyond the absolute wire limit.
	var body bytes.Buffer
	wire := &io.LimitedReader{R: r, N: maxDesktopRequestBytes + 1}
	source := &io.LimitedReader{R: wire, N: maxRequestBytes + 2*maxFrameBytes}
	dec := json.NewDecoder(io.TeeReader(source, &body))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil, desktopHistory{}
	}
	var history desktopHistory
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return nil, desktopHistory{}
		}
		switch strings.ToLower(key) {
		case "previous_response_id", "conversation":
			return nil, desktopHistory{}
		case "input":
			if history.screens != 0 || !history.compactInput(dec, &body, source) {
				return nil, desktopHistory{}
			}
		default:
			var value json.RawMessage
			if dec.Decode(&value) != nil {
				return nil, desktopHistory{}
			}
		}
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') || history.screens == 0 {
		return nil, desktopHistory{}
	}
	// Require a real EOF after trailing whitespace, before either limit.
	if _, err := dec.Token(); err != io.EOF || source.N == 0 || wire.N == 0 {
		return nil, desktopHistory{}
	}
	return body.Bytes(), history
}

// Remove only a fully matched earlier desktop image. Leave all other wire
// bytes intact, including unknown fields, user attachments and call IDs.
func (h *desktopHistory) compactInput(dec *json.Decoder, body *bytes.Buffer, source *io.LimitedReader) bool {
	if token, err := dec.Token(); err != nil || token != json.Delim('[') {
		return false
	}
	calls := make(map[string]string)
	var pending, removed, lastStart, lastEnd int
	expire := func() bool {
		if h.sent == 0 {
			return true
		}
		const expired = `{"type":"input_text","text":"This screenshot expired."}`
		delta := lastEnd - lastStart - len(expired)
		if delta <= 0 {
			return false
		}
		// Move any decoder read-ahead with the current item. Credit only
		// the bytes actually discarded.
		b := body.Bytes()
		copy(b[lastStart:], expired)
		copy(b[lastStart+len(expired):], b[lastEnd:])
		body.Truncate(len(b) - delta)
		removed += delta
		source.N += int64(delta)
		h.sent = 0
		return true
	}
	for dec.More() {
		start := int(dec.InputOffset())
		var item chatInputItem
		if dec.Decode(&item) != nil {
			return false
		}
		h.items++
		h.lastTool = ""
		switch item.Type {
		case "", "message":
			// Luna invalidates the last frame ID on each new user turn,
			// even when Codex reuses the thread.
			if item.Role == "user" && (pending != 0 || !expire()) {
				return false
			}
		case "item_reference":
			return false
		case "function_call":
			if _, seen := calls[item.CallID]; seen || item.CallID == "" || item.Name == "" {
				return false
			}
			calls[item.CallID] = item.Name
			pending++
		case "function_call_output":
			name := calls[item.CallID]
			if name == "" {
				return false
			}
			calls[item.CallID] = ""
			pending--
			h.outputs++
			if name != "kael_desktop_read_screen" && name != "kael_desktop_act" {
				h.lastTool = "other"
				continue
			}
			h.lastTool = strings.TrimPrefix(name, "kael_")
			if !bytes.Contains(item.Output, []byte(`"input_image"`)) {
				continue
			}
			// The harness emits exactly one text receipt and one inline PNG
			// or JPEG. Locate only that image, preserving unknown fields.
			image := desktopImage(item.Output)
			if image == nil {
				return false
			}
			raw := body.Bytes()[start-removed : int(dec.InputOffset())-removed]
			pos := bytes.Index(raw, image)
			if pos < 0 || pos != bytes.LastIndex(raw, image) || !expire() {
				return false
			}
			lastStart = start - removed + pos
			lastEnd = lastStart + len(image)
			h.sent = 1
			h.screens++
		}
	}
	token, err := dec.Token()
	return err == nil && token == json.Delim(']') && pending == 0 && h.screens > 0
}

func desktopImage(output []byte) json.RawMessage {
	// A third slot detects extra parts without buffering an arbitrary array.
	var parts [3]json.RawMessage
	var receipt struct{ Type, Text string }
	if json.Unmarshal(output, &parts) != nil || parts[2] != nil ||
		json.Unmarshal(parts[0], &receipt) != nil || receipt.Type != "input_text" || receipt.Text == "" {
		return nil
	}
	image := parts[1]
	var part struct {
		Type string
		URL  string `json:"image_url"`
	}
	if json.Unmarshal(image, &part) != nil || part.Type != "input_image" ||
		!(strings.HasPrefix(part.URL, "data:image/png;base64,") || strings.HasPrefix(part.URL, "data:image/jpeg;base64,")) {
		return nil
	}
	return image
}
