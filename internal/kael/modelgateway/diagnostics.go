package modelgateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"go.uber.org/zap"
)

func (w *responseWriter) failureStage() string {
	switch {
	case w.requestBytes == 0:
		return "request_validation"
	case w.upstreamStatus == 0:
		return "transport"
	case w.upstreamStatus != http.StatusOK:
		return "upstream_http"
	case w.stream && w.terminal == "":
		return "stream_interrupted"
	case w.stream:
		return "stream"
	default:
		return "response"
	}
}

// Treat even response headers as untrusted. Accept only recognizable request
// ID formats, never an arbitrary echoed value or either session credential.
var requestIDFormat = regexp.MustCompile(`^(?:(?:req[_-])?[0-9a-fA-F]{16,64}|[0-9a-fA-F]{8}-(?:[0-9a-fA-F]{4}-){3}[0-9a-fA-F]{12}|20[0-9]{12,22}[a-zA-Z0-9]{6,32})$`)

func upstreamRequestID(header http.Header, s *Session) string {
	for _, name := range []string{"X-Request-Id", "Request-Id", "X-Trace-Id", "X-New-Api-Request-Id", "X-Oneapi-Request-Id"} {
		id := header.Get(name)
		if requestIDFormat.MatchString(id) && id != s.key && id != s.token {
			return id
		}
	}
	return ""
}

type upstreamFailure struct {
	Code, Type, Param, Message string
}

// Some providers echo prompts, tool arguments or credentials in any of these
// fields. Keep only recognized field paths, categories and literal hints.
var parameterPath = regexp.MustCompile(`^(?:input|messages|model|tools|tool_choice|reasoning|previous_response_id|parallel_tool_calls|max_output_tokens|temperature|top_p|stream|response_format)(?:\[[0-9]{1,5}\]|\.(?:[0-9]{1,5}|role|content|type|text|image_url|output|call_id|name|function|arguments|parameters|tool_calls|tool_call_id|effort)){0,8}$`)

func (e upstreamFailure) fields() []zap.Field {
	var fields []zap.Field
	if parameterPath.MatchString(e.Param) {
		fields = append(fields, zap.String("error_param", e.Param))
	} else if root, _, ok := strings.Cut(e.Param, "["); ok && parameterPath.MatchString(root) {
		fields = append(fields, zap.String("error_param", root))
	}
	message := strings.ToLower(e.Message)
	for _, hint := range []string{"reasoning_content", "function_call_output", "tool_call_id", "parallel_tool_calls", "tool_calls", "previous_response_id", "encrypted_content", "input_image", "image_url", "max_output_tokens", "data:image", "base64", "image input", "tool result", "图片", "工具调用"} {
		if strings.Contains(message, hint) {
			fields = append(fields, zap.String("error_hint", hint))
			break
		}
	}
	for _, reason := range []string{"invalid type", "invalid format", "missing required", "unknown parameter", "unsupported", "not supported", "too large", "too long", "context length", "cannot unmarshal", "failed to parse", "不支持", "格式错误", "参数错误"} {
		if strings.Contains(message, reason) {
			fields = append(fields, zap.String("error_reason_hint", reason))
			break
		}
	}
	return fields
}

func rejectionFields(data []byte, truncated bool, failure upstreamFailure) []zap.Field {
	data = bytes.TrimSpace(data)
	var envelope struct{ Error, Detail json.RawMessage }
	format := "text"
	switch {
	case len(data) == 0:
		format = "empty"
	case data[0] == '<':
		format = "markup"
	case json.Unmarshal(data, &envelope) == nil:
		switch {
		case envelope.Error != nil:
			format = "json_error"
		case envelope.Detail != nil:
			format = "json_detail"
		default:
			format = "json"
		}
	}
	if failure.Message == "" {
		failure.Message = string(data)
	}
	fields := append(failure.fields(), zap.String("error_format", format))
	if truncated {
		fields = append(fields, zap.Bool("error_body_truncated", true))
	}
	return fields
}

func streamErrorFields(data []byte) []zap.Field {
	var event struct {
		upstreamFailure
		Error    upstreamFailure
		Response struct{ Error upstreamFailure }
	}
	if json.Unmarshal(data, &event) != nil {
		return nil
	}
	e := event.Response.Error
	if e == (upstreamFailure{}) {
		e = event.Error
	}
	if e == (upstreamFailure{}) {
		e = event.upstreamFailure
	}
	return append(e.fields(), zap.String("stream_error_code", upstreamErrorCode(e.Code, e.Type)))
}
