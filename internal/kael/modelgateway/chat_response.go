package modelgateway

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jumpserver/koko/internal/kael/domain"
	"github.com/jumpserver/koko/internal/kael/model"
)

var errChatResponse = errors.New("invalid chat completion response")

type chatOutputDelta struct {
	Content string
	Refusal string
	Calls   []struct {
		Index    *int
		ID       string
		Type     string
		Function struct{ Name, Arguments string }
	} `json:"tool_calls"`
}

type chatCallParts struct {
	id        string
	name      strings.Builder
	arguments strings.Builder
}

type chatOutput struct {
	w        http.ResponseWriter
	stream   bool
	sequence int
	writeErr error
	response map[string]any
	message  map[string]any
	text     strings.Builder
	calls    map[int]*chatCallParts
	finish   string
}

func newChatOutput(w http.ResponseWriter, stream bool) *chatOutput {
	return &chatOutput{w: w, stream: stream, calls: make(map[int]*chatCallParts)}
}

func (out *chatOutput) read(r io.Reader) error {
	if !out.stream {
		data, err := io.ReadAll(io.LimitReader(r, domain.MaxContextBytes+1))
		if err != nil || len(data) > domain.MaxContextBytes {
			return errChatResponse
		}
		if err = out.consume(data); err != nil {
			return err
		}
		return out.complete()
	}

	// Chat sends one JSON chunk per data line and may send usage after finish_reason.
	scanner := bufio.NewScanner(io.LimitReader(r, 16<<20))
	scanner.Buffer(nil, domain.MaxContextBytes)
	for scanner.Scan() {
		line, ok := bytes.CutPrefix(scanner.Bytes(), []byte("data:"))
		if !ok {
			continue
		}
		line = bytes.TrimSpace(line)
		if bytes.Equal(line, []byte("[DONE]")) {
			return out.complete()
		}
		if err := out.consume(line); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func (o *chatOutput) fail(code, message string) {
	o.response["status"] = "failed"
	o.response["error"] = map[string]string{"code": code, "message": message}
	o.event("response.failed", map[string]any{"response": o.response})
}

func (o *chatOutput) event(kind string, fields map[string]any) {
	if !o.stream || o.writeErr != nil {
		return
	}
	fields["type"], fields["sequence_number"] = kind, o.sequence
	o.sequence++
	data, err := json.Marshal(fields)
	if err == nil {
		_, err = fmt.Fprintf(o.w, "event: %s\ndata: %s\n\n", kind, data)
	}
	o.writeErr = err
}

func (o *chatOutput) consume(data []byte) error {
	var chunk struct {
		ID, Model string
		Created   int64
		Error     *json.RawMessage
		Choices   []struct {
			Index          int
			Message, Delta chatOutputDelta
			FinishReason   string `json:"finish_reason"`
		}
		Usage *struct {
			Input  int64 `json:"prompt_tokens"`
			Output int64 `json:"completion_tokens"`
			Total  int64 `json:"total_tokens"`
			Prompt struct {
				Cached int64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
			Completion struct {
				Reasoning int64 `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
		}
	}
	if json.Unmarshal(data, &chunk) != nil || chunk.Error != nil || len(chunk.Choices) > 1 || (chunk.Choices == nil && chunk.Usage == nil) {
		return errChatResponse
	}
	if o.response == nil {
		if chunk.ID == "" {
			chunk.ID = "resp_" + rand.Text()
		}
		if chunk.Created == 0 {
			chunk.Created = time.Now().Unix()
		}
		o.response = map[string]any{
			"object": "response", "id": chunk.ID, "model": chunk.Model,
			"created_at": chunk.Created, "status": "in_progress", "output": []any{},
		}
		if o.stream {
			o.w.Header().Set("Content-Type", "text/event-stream")
			o.event("response.created", map[string]any{"response": o.response})
		}
	}
	if u := chunk.Usage; u != nil {
		if u.Total == 0 {
			u.Total = u.Input + u.Output
		}
		o.response["usage"] = map[string]any{
			"input_tokens": u.Input, "output_tokens": u.Output, "total_tokens": u.Total,
			"input_tokens_details":  map[string]int64{"cached_tokens": u.Prompt.Cached},
			"output_tokens_details": map[string]int64{"reasoning_tokens": u.Completion.Reasoning},
		}
	}
	if len(chunk.Choices) == 0 {
		return o.writeErr
	}
	choice := chunk.Choices[0]
	if choice.Index != 0 || o.finish != "" {
		return errChatResponse
	}
	o.finish = choice.FinishReason
	if o.stream {
		return o.appendDelta(choice.Delta)
	}
	return o.appendDelta(choice.Message)
}

func chatTextPart(text string) map[string]any {
	return map[string]any{"type": "output_text", "text": text, "annotations": []any{}}
}

func (o *chatOutput) appendDelta(delta chatOutputDelta) error {
	if text := delta.Content + delta.Refusal; text != "" {
		text, limitErr := model.LimitOutput(o.text.Len(), text)
		if text == "" {
			return limitErr
		}
		if o.message == nil {
			o.message = map[string]any{"type": "message", "role": "assistant", "id": "msg_" + rand.Text(), "status": "in_progress", "content": []any{}}
			o.event("response.output_item.added", map[string]any{"output_index": 0, "item": o.message})
			o.event("response.content_part.added", map[string]any{"output_index": 0, "item_id": o.message["id"], "content_index": 0, "part": chatTextPart("")})
		}
		o.text.WriteString(text)
		o.event("response.output_text.delta", map[string]any{"output_index": 0, "item_id": o.message["id"], "content_index": 0, "delta": text})
		if limitErr != nil {
			return limitErr
		}
	}
	for position, part := range delta.Calls {
		i := position
		if part.Index != nil {
			i = *part.Index
		}
		if i < 0 || i >= domain.MaxToolCalls || part.Type != "" && part.Type != "function" {
			return errChatResponse
		}
		call := o.calls[i]
		if call == nil {
			call = &chatCallParts{}
			o.calls[i] = call
		}
		if part.ID != "" {
			if call.id != "" && call.id != part.ID {
				return errChatResponse
			}
			call.id = part.ID
		}
		call.name.WriteString(part.Function.Name)
		call.arguments.WriteString(part.Function.Arguments)
		if call.name.Len() > domain.MaxIdentifierBytes || len(call.id) > domain.MaxIdentifierBytes || call.arguments.Len() > domain.MaxToolArgumentsBytes {
			return errChatResponse
		}
	}
	return o.writeErr
}

func (o *chatOutput) complete() error {
	status := "completed"
	switch o.finish {
	case "length", "content_filter":
		status = "incomplete"
		reason := o.finish
		if reason == "length" {
			reason = "max_output_tokens"
		}
		o.response["incomplete_details"] = map[string]string{"reason": reason}
		o.calls = nil
	case "stop", "tool_calls":
		if len(o.calls) == 0 && (o.finish == "tool_calls" || o.message == nil) {
			return errChatResponse
		}
	default:
		return errChatResponse
	}
	// Codex may execute calls as soon as it sees output_item.done. Validate the
	// entire batch before dispatching any call, including interleaved fragments.
	seen := make(map[string]bool)
	for i := range len(o.calls) {
		call := o.calls[i]
		if call == nil || call.id == "" || seen[call.id] || call.name.Len() == 0 {
			return errChatResponse
		}
		args := strings.TrimSpace(call.arguments.String())
		if !strings.HasPrefix(args, "{") || !json.Valid([]byte(args)) {
			return errChatResponse
		}
		seen[call.id] = true
	}
	output := make([]map[string]any, 0, len(o.calls)+1)
	if o.message != nil {
		part := chatTextPart(o.text.String())
		o.message["status"] = status
		o.message["content"] = []any{part}
		output = append(output, o.message)
		o.event("response.output_text.done", map[string]any{"output_index": 0, "item_id": o.message["id"], "content_index": 0, "text": o.text.String()})
		o.event("response.content_part.done", map[string]any{"output_index": 0, "item_id": o.message["id"], "content_index": 0, "part": part})
		o.event("response.output_item.done", map[string]any{"output_index": 0, "item": o.message})
	}
	for i := range len(o.calls) {
		call := o.calls[i]
		index, id := len(output), "fc_"+rand.Text()
		item := map[string]any{"type": "function_call", "id": id, "call_id": call.id, "name": call.name.String(), "status": "in_progress", "arguments": ""}
		o.event("response.output_item.added", map[string]any{"output_index": index, "item": item})
		args := call.arguments.String()
		o.event("response.function_call_arguments.delta", map[string]any{"output_index": index, "item_id": id, "delta": args})
		o.event("response.function_call_arguments.done", map[string]any{"output_index": index, "item_id": id, "arguments": args, "name": call.name.String()})
		item["arguments"], item["status"] = args, "completed"
		o.event("response.output_item.done", map[string]any{"output_index": index, "item": item})
		output = append(output, item)
	}
	o.response["status"], o.response["output"] = status, output
	if !o.stream {
		o.w.Header().Set("Content-Type", "application/json")
		return json.NewEncoder(o.w).Encode(o.response)
	}
	o.event("response."+status, map[string]any{"response": o.response})
	return o.writeErr
}
