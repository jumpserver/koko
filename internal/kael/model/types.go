// Package model defines provider-neutral configuration and usage values.
package model

import (
	"context"
	"time"
	"unicode/utf8"

	"github.com/jumpserver/koko/internal/kael/domain"
)

type Capabilities struct {
	Responses        bool `json:"responses"`
	ChatCompletions  bool `json:"chat_completions"`
	NativeTools      bool `json:"native_tools"`
	StructuredOutput bool `json:"structured_output"`
	Reasoning        bool `json:"reasoning"`
	PreviousResponse bool `json:"previous_response"`
}

type Info struct {
	Provider     string       `json:"provider"`
	Model        string       `json:"model"`
	Capabilities Capabilities `json:"capabilities"`
}

type Tool struct {
	Name        string
	Description string
	Parameters  map[string]any
}

type Message struct {
	Role    string
	Content string
	Parts   []ContentPart
}

type ContentPart struct {
	Type      string
	Text      string
	MediaType string
	Data      string
}

type Usage struct {
	InputTokens     int64 `json:"input_tokens"`
	OutputTokens    int64 `json:"output_tokens"`
	ReasoningTokens int64 `json:"reasoning_tokens,omitempty"`
	CachedTokens    int64 `json:"cached_tokens,omitempty"`
}

type Result struct {
	Content      string
	FinishReason string
	RequestID    string
	Usage        Usage
}

type ErrorKind string

const (
	ErrorAuthentication      ErrorKind = "authentication"
	ErrorRateLimit           ErrorKind = "rate_limit"
	ErrorTimeout             ErrorKind = "timeout"
	ErrorUnavailable         ErrorKind = "unavailable"
	ErrorInvalidRequest      ErrorKind = "invalid_request"
	ErrorContextExceeded     ErrorKind = "context_exceeded"
	ErrorOutputLimitExceeded ErrorKind = "output_limit_exceeded"
	ErrorInvalidOutput       ErrorKind = "invalid_output"
)

const OutputLimitCode = "model_output_limit_exceeded"

type ProviderError struct {
	Kind        ErrorKind
	Retryable   bool
	Status      int
	OutputBytes int
	Message     string
	cause       error
}

func (e *ProviderError) Error() string { return e.Message }
func (e *ProviderError) Unwrap() error { return e.cause }

// LimitOutput keeps the UTF-8 prefix that fits, including when a single
// delta crosses the limit. Callers must still end the turn on overflow.
func LimitOutput(current int, delta string) (string, error) {
	size := current + len(delta)
	if size <= domain.MaxMessageBytes {
		return delta, nil
	}
	end := max(0, domain.MaxMessageBytes-current)
	for end > 0 && !utf8.RuneStart(delta[end]) {
		end--
	}
	return delta[:end], &ProviderError{Kind: ErrorOutputLimitExceeded, OutputBytes: size, Message: "model output exceeds the configured byte limit"}
}

type Config struct {
	Provider          string
	BaseURL           string
	APIKey            string
	APIType           string
	IgnoreVerifyCerts bool
	Model             string
	Proxy             string
	ReasoningEffort   string
	Timeout           time.Duration
}

type ConfigLoader func(context.Context) (Config, error)
