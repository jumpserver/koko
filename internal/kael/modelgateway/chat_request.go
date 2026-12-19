package modelgateway

import (
	"encoding/json"
	"errors"
	"strings"
)

var errChatInput = errors.New("unsupported Responses input for Chat Completions")

type chatFunctionSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      bool            `json:"strict,omitempty"`
}

type chatInputItem struct {
	Type      string
	Role      string
	Content   json.RawMessage
	Name      string
	CallID    string `json:"call_id"`
	Arguments string
	Output    json.RawMessage
}

type chatInputMessage struct {
	Role       string           `json:"role"`
	Content    any              `json:"content,omitempty"`
	ToolCalls  []map[string]any `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
}

// Only forward fields with a Chat equivalent. Codex also sends local turn
// metadata, cache keys and Responses-specific reasoning options.
func chatRequest(body []byte) ([]byte, error) {
	var req struct {
		Model              string
		Instructions       string
		Input              json.RawMessage
		PreviousResponseID string `json:"previous_response_id"`
		Stream             bool
		MaxOutputTokens    int   `json:"max_output_tokens"`
		ParallelToolCalls  *bool `json:"parallel_tool_calls"`
		ToolChoice         any   `json:"tool_choice"`
		Temperature        *float64
		TopP               *float64 `json:"top_p"`
		Tools              []struct {
			Type string
			chatFunctionSpec
		}
	}
	if json.Unmarshal(body, &req) != nil || req.PreviousResponseID != "" || len(req.Input) == 0 || req.MaxOutputTokens < 0 {
		return nil, errChatInput
	}
	messages, err := chatMessages(req.Instructions, req.Input)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"model": req.Model, "messages": messages, "stream": req.Stream}
	if req.Stream {
		out["stream_options"] = map[string]bool{"include_usage": true}
	}
	if req.MaxOutputTokens > 0 {
		out["max_tokens"] = req.MaxOutputTokens
	}
	if req.Temperature != nil {
		out["temperature"] = req.Temperature
	}
	if req.TopP != nil {
		out["top_p"] = req.TopP
	}
	tools := make([]map[string]any, 0, len(req.Tools))
	for _, tool := range req.Tools {
		if tool.Type != "function" || tool.Name == "" {
			return nil, errChatInput
		}
		tools = append(tools, map[string]any{"type": "function", "function": tool.chatFunctionSpec})
	}
	if len(tools) > 0 {
		out["tools"] = tools
		if req.ParallelToolCalls != nil {
			out["parallel_tool_calls"] = req.ParallelToolCalls
		}
	}
	switch choice := req.ToolChoice.(type) {
	case nil:
	case string:
		if len(tools) > 0 {
			out["tool_choice"] = choice
		} else if choice != "auto" && choice != "none" {
			return nil, errChatInput
		}
	case map[string]any:
		name, _ := choice["name"].(string)
		if choice["type"] != "function" || name == "" || len(tools) == 0 {
			return nil, errChatInput
		}
		out["tool_choice"] = map[string]any{"type": "function", "function": map[string]string{"name": name}}
	default:
		return nil, errChatInput
	}
	return json.Marshal(out)
}

func chatMessages(instructions string, input json.RawMessage) ([]chatInputMessage, error) {
	var items []chatInputItem
	if input[0] == '"' {
		items = []chatInputItem{{Role: "user", Content: input}}
	} else if json.Unmarshal(input, &items) != nil || len(items) == 0 {
		return nil, errChatInput
	}
	messages := make([]chatInputMessage, 0, len(items)+1)
	if instructions != "" {
		messages = append(messages, chatInputMessage{Role: "system", Content: instructions})
	}
	for _, item := range items {
		switch item.Type {
		case "reasoning":
			// Opaque reasoning items have no Chat message equivalent.
			continue
		case "function_call":
			if item.Name == "" || item.CallID == "" || item.Arguments == "" {
				return nil, errChatInput
			}
			// Responses emits separate items for the assistant text and
			// each parallel call. Chat expects them in one assistant message.
			if len(messages) == 0 || messages[len(messages)-1].Role != "assistant" {
				messages = append(messages, chatInputMessage{Role: "assistant"})
			}
			last := &messages[len(messages)-1]
			last.ToolCalls = append(last.ToolCalls, map[string]any{
				"id": item.CallID, "type": "function",
				"function": map[string]string{"name": item.Name, "arguments": item.Arguments},
			})
		case "function_call_output":
			content, err := chatContent(item.Output, false)
			if err != nil || item.CallID == "" {
				return nil, errChatInput
			}
			messages = append(messages, chatInputMessage{Role: "tool", ToolCallID: item.CallID, Content: content})
		case "", "message":
			switch item.Role {
			case "developer":
				item.Role = "system"
			case "system", "user", "assistant":
			default:
				return nil, errChatInput
			}
			content, err := chatContent(item.Content, item.Role == "user")
			if err != nil {
				return nil, err
			}
			messages = append(messages, chatInputMessage{Role: item.Role, Content: content})
		default:
			return nil, errChatInput
		}
	}
	return messages, nil
}

func chatContent(raw json.RawMessage, allowImage bool) (any, error) {
	if len(raw) > 0 && raw[0] == '"' {
		return raw, nil
	}
	var parts []struct {
		Type     string
		Text     *string
		ImageURL string `json:"image_url"`
		Detail   string
	}
	if json.Unmarshal(raw, &parts) != nil || len(parts) == 0 {
		return nil, errChatInput
	}
	var text strings.Builder
	var content []map[string]any
	for _, part := range parts {
		switch part.Type {
		case "input_text", "output_text", "text":
			if part.Text == nil {
				return nil, errChatInput
			}
			if text.Len() > 0 {
				text.WriteByte('\n')
			}
			text.WriteString(*part.Text)
		case "input_image":
			if !allowImage || part.ImageURL == "" {
				return nil, errChatInput
			}
			if text.Len() > 0 {
				content = append(content, map[string]any{"type": "text", "text": text.String()})
				text.Reset()
			}
			image := map[string]string{"url": part.ImageURL}
			if part.Detail != "" {
				image["detail"] = part.Detail
			}
			content = append(content, map[string]any{"type": "image_url", "image_url": image})
		default:
			return nil, errChatInput
		}
	}
	if len(content) == 0 {
		return text.String(), nil
	}
	if text.Len() > 0 {
		content = append(content, map[string]any{"type": "text", "text": text.String()})
	}
	return content, nil
}
