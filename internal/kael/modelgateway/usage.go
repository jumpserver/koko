package modelgateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"time"

	"go.uber.org/zap"
)

// Observe the normalized wire format without holding up streaming or saving
// prompts, model output, tool arguments, keys, or upstream error bodies.
type responseWriter struct {
	http.ResponseWriter
	status    int
	attempt   int
	stream    bool
	converted bool
	failed    bool
	terminal  string
	errorCode string
	pending   []byte
	oversized bool
	usage     *tokenUsage

	requestBytes   int
	desktop        desktopHistory
	upstreamStatus int
	upstreamID     string
	diagnostics    []zap.Field
}

type tokenUsage struct {
	Input        int64 `json:"input_tokens"`
	Output       int64 `json:"output_tokens"`
	InputDetails struct {
		Cached int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputDetails struct {
		Reasoning int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

func (w *responseWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *responseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(p)
	if err != nil || w.status != http.StatusOK {
		return n, err
	}
	if !w.stream {
		w.appendData(p[:n])
	} else if err = http.NewResponseController(w.ResponseWriter).Flush(); err == nil {
		w.observeStream(p[:n])
	}
	return n, err
}

// Usage is optional. Skip unusually large lines instead of retaining an
// unbounded copy or changing what the client receives.
func (w *responseWriter) appendData(p []byte) {
	if len(w.pending)+len(p) > 1<<20 {
		w.oversized = true
	}
	if !w.oversized {
		w.pending = append(w.pending, p...)
	}
}

func (w *responseWriter) observeStream(p []byte) {
	for len(p) > 0 {
		line, rest, newline := bytes.Cut(p, []byte{'\n'})
		w.appendData(line)
		if !newline {
			return
		}
		w.observeEvent()
		w.oversized = false
		w.pending = w.pending[:0]
		p = rest
	}
}

func (w *responseWriter) observeEvent() {
	data, ok := bytes.CutPrefix(w.pending, []byte("data:"))
	if !ok || w.oversized {
		return
	}
	// Most events are text deltas. Only terminal events carry usage.
	if !bytes.Contains(data, []byte("response.completed")) && !bytes.Contains(data, []byte("response.incomplete")) &&
		!bytes.Contains(data, []byte("response.failed")) && !bytes.Contains(data, []byte(`"error"`)) {
		return
	}
	var event struct {
		Type     string
		Response struct{ Usage *tokenUsage }
	}
	if json.Unmarshal(data, &event) != nil {
		return
	}
	switch event.Type {
	case "response.completed", "response.incomplete", "response.failed":
		w.terminal = event.Type
		w.failed = w.failed || event.Type != "response.completed"
		w.usage = event.Response.Usage
	case "error":
		w.terminal = event.Type
		w.failed = true
	}
	if event.Type == "response.failed" || event.Type == "error" {
		// Output has already started. Diagnostics must never trigger a retry.
		w.diagnostics = streamErrorFields(data)
	}
}

func (w *responseWriter) log(logger *zap.Logger, id, protocol, model string, elapsed time.Duration) {
	if w.stream && len(w.pending) > 0 {
		w.observeEvent()
	} else if !w.stream && w.status == http.StatusOK && !w.oversized {
		var result struct {
			Status string
			Usage  *tokenUsage
		}
		w.failed = w.failed || json.Unmarshal(w.pending, &result) != nil || result.Status != "completed"
		w.usage = result.Usage
	}
	success := w.status == http.StatusOK && !w.failed && (!w.stream || w.terminal == "response.completed")
	fields := []zap.Field{
		zap.String("request_id", id), zap.String("api_type", protocol), zap.String("model", model),
		zap.Int("status", w.status), zap.Int64("duration_ms", elapsed.Milliseconds()),
		zap.Bool("stream", w.stream), zap.Bool("chat_converted", w.converted),
		zap.Bool("success", success),
	}
	if w.terminal != "" {
		fields = append(fields, zap.String("stream_event", w.terminal))
	}
	if w.attempt > 0 {
		fields = append(fields, zap.Int("retry_attempt", w.attempt))
	}
	if w.errorCode != "" {
		fields = append(fields, zap.String("error_code", w.errorCode))
	}
	if w.requestBytes > 0 {
		fields = append(fields, zap.Int("request_bytes", w.requestBytes))
		if w.desktop.screens > 0 || w.status == http.StatusBadRequest {
			fields = append(fields, zap.Int("desktop_screens_before", w.desktop.screens))
		}
		if w.desktop.screens > 0 && protocol == Responses && w.upstreamStatus != 0 {
			// A fully matched desktop history retains exactly the latest frame.
			fields = append(fields, zap.Int("desktop_screens_sent", 1), zap.Int("input_items", w.desktop.items),
				zap.Int("tool_outputs", w.desktop.outputs))
			if w.desktop.lastTool != "" {
				fields = append(fields, zap.String("last_tool", w.desktop.lastTool))
			}
		}
	}
	if w.upstreamStatus != 0 {
		fields = append(fields, zap.Int("upstream_status", w.upstreamStatus))
	}
	if w.upstreamID != "" {
		fields = append(fields, zap.String("upstream_request_id", w.upstreamID))
	}
	if !success {
		fields = append(fields, zap.String("failure_stage", w.failureStage()))
		fields = append(fields, w.diagnostics...)
	}
	if u := w.usage; u != nil {
		fields = append(fields, zap.Int64("input_tokens", u.Input), zap.Int64("output_tokens", u.Output),
			zap.Int64("cached_tokens", u.InputDetails.Cached), zap.Int64("reasoning_tokens", u.OutputDetails.Reasoning))
	}
	logger.Info("model gateway request", fields...)
}
