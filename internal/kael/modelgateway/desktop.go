package modelgateway

import (
	"bytes"
	"encoding/json"
	"strings"
)

type desktopHistory struct {
	screens, items, outputs int
	lastTool                string
}

// Codex resends tool results with the thread. Only the newest desktop frame
// can be acted on. Keep the receipts and call IDs so earlier actions are not
// lost, and leave partial or ambiguous histories alone. Statistics describe
// the original input and omit all user-provided tool names.
func compactDesktopScreens(body []byte) ([]byte, desktopHistory) {
	if !bytes.Contains(body, []byte(`"input_image"`)) || !bytes.Contains(body, []byte(`"kael_desktop_`)) {
		return body, desktopHistory{}
	}
	var request struct {
		Input, Conversation json.RawMessage
		PreviousResponseID  json.RawMessage `json:"previous_response_id"`
	}
	if json.Unmarshal(body, &request) != nil || request.PreviousResponseID != nil || request.Conversation != nil {
		return body, desktopHistory{}
	}
	input := request.Input
	dec := json.NewDecoder(bytes.NewReader(input))
	if token, err := dec.Token(); err != nil || token != json.Delim('[') {
		return body, desktopHistory{}
	}
	calls := make(map[string]string)
	pending := 0
	type frame struct{ start, end int }
	var frames []frame
	var history desktopHistory
	for dec.More() {
		start := int(dec.InputOffset())
		var item chatInputItem
		if dec.Decode(&item) != nil {
			return body, desktopHistory{}
		}
		history.items++
		history.lastTool = ""
		switch item.Type {
		case "item_reference":
			return body, desktopHistory{}
		case "function_call":
			if _, seen := calls[item.CallID]; seen || item.CallID == "" || item.Name == "" {
				return body, desktopHistory{}
			}
			calls[item.CallID] = item.Name
			pending++
		case "function_call_output":
			name := calls[item.CallID]
			if name == "" {
				return body, desktopHistory{}
			}
			calls[item.CallID] = ""
			pending--
			history.outputs++
			if name != "kael_desktop_read_screen" && name != "kael_desktop_act" {
				history.lastTool = "other"
				continue
			}
			history.lastTool = strings.TrimPrefix(name, "kael_")
			if !bytes.Contains(item.Output, []byte(`"input_image"`)) {
				continue
			}
			// The harness emits exactly one text receipt and one inline PNG
			// or JPEG. Locate only that image, preserving unknown fields.
			image := desktopImage(item.Output)
			if image == nil {
				return body, desktopHistory{}
			}
			raw := input[start:dec.InputOffset()]
			pos := bytes.Index(raw, image)
			if pos < 0 || pos != bytes.LastIndex(raw, image) {
				return body, desktopHistory{}
			}
			frames = append(frames, frame{start + pos, start + pos + len(image)})
		}
	}
	if pending != 0 {
		return body, desktopHistory{}
	}
	history.screens = len(frames)
	if len(frames) < 2 {
		return body, history
	}
	// Replace only the image objects. This also avoids re-encoding the full
	// request (including arbitrary metadata and attachments).
	offset := bytes.Index(body, input)
	if offset < 0 || offset != bytes.LastIndex(body, input) {
		return body, desktopHistory{}
	}
	const expired = `{"type":"input_text","text":"This screenshot expired."}`
	size := len(body)
	for _, old := range frames[:len(frames)-1] {
		size -= old.end - old.start - len(expired)
	}
	if size >= len(body) {
		return body, desktopHistory{}
	}
	compact := make([]byte, 0, size)
	start := 0
	for _, old := range frames[:len(frames)-1] {
		compact = append(compact, body[start:offset+old.start]...)
		compact = append(compact, expired...)
		start = offset + old.end
	}
	return append(compact, body[start:]...), history
}

func desktopImage(output []byte) json.RawMessage {
	dec := json.NewDecoder(bytes.NewReader(output))
	if token, err := dec.Token(); err != nil || token != json.Delim('[') {
		return nil
	}
	var receipt struct{ Type, Text string }
	var image json.RawMessage
	if dec.Decode(&receipt) != nil || receipt.Type != "input_text" || receipt.Text == "" || dec.Decode(&image) != nil || dec.More() {
		return nil
	}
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
