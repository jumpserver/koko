package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jumpserver/koko/internal/kael/domain"
	"github.com/jumpserver/koko/internal/kael/policy"
	"github.com/jumpserver/koko/internal/kael/ports"
)

type suggestionMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}
type SuggestionRequest struct {
	SessionID   string              `json:"session_id,omitempty"`
	Question    string              `json:"question"`
	Environment string              `json:"environment"`
	History     []suggestionMessage `json:"history"`
}
type CommandSuggestion struct {
	Command     string `json:"command"`
	Description string `json:"description"`
	Risk        string `json:"risk"`
}

func (s *Service) CommandSuggestions(ctx context.Context, principal domain.Principal, input SuggestionRequest) ([]CommandSuggestion, error) {
	input.Question = strings.TrimSpace(input.Question)
	input.Environment = strings.ToLower(strings.TrimSpace(input.Environment))
	invalid := serviceError(Invalid, "invalid_suggestion_request", "invalid question, environment or history", nil)
	if input.Question == "" || len(input.Question) > 2048 || len(input.History) > 6 {
		return nil, invalid
	}
	if input.SessionID != "" {
		if _, err := uuid.Parse(input.SessionID); err != nil {
			return nil, invalid
		}
	}
	switch input.Environment {
	case "linux", "windows", "mysql", "postgresql", "redis", "mongodb", "oracle", "dameng", "sqlserver":
	default:
		return nil, invalid
	}
	for _, message := range input.History {
		if (message.Role != "user" && message.Role != "assistant") || len(message.Content) > 2048 {
			return nil, invalid
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if err := s.store.Transaction(ctx, func(tx ports.Tx) error {
		return s.audit(tx, principal, "command_suggestions", "", "", "", map[string]string{"question": sanitizeAuditText(input.Question), "environment": input.Environment})
	}); err != nil {
		return nil, translateStore(err)
	}
	suggestions, err := s.requestSuggestions(ctx, input)
	if err != nil || len(suggestions) == 0 || input.SessionID == "" {
		return suggestions, err
	}
	commands := make([]string, len(suggestions))
	for i, suggestion := range suggestions {
		commands[i] = suggestion.Command
	}
	if s.commandRisks == nil {
		return nil, suggestionsUnavailable()
	}
	risks, err := s.commandRisks(ctx, principal, input.SessionID, commands)
	if err != nil || len(risks) != len(commands) {
		return nil, suggestionsUnavailable()
	}
	for i, risk := range risks {
		switch risk {
		case "low":
		case "medium":
			if suggestions[i].Risk == "low" {
				suggestions[i].Risk = risk
			}
		case "high":
			suggestions[i].Risk = risk
		default:
			return nil, suggestionsUnavailable()
		}
	}
	return suggestions, nil
}

func (s *Service) requestSuggestions(ctx context.Context, input SuggestionRequest) ([]CommandSuggestion, error) {
	if s.modelConfig == nil {
		return nil, suggestionsUnavailable()
	}
	cfg, err := s.modelConfig(ctx)
	if err != nil {
		return nil, suggestionsUnavailable()
	}
	modelName := s.suggestionModel
	if modelName == "" {
		modelName = cfg.Model
	}
	userInput, _ := json.Marshal(map[string]string{"environment": input.Environment, "question": input.Question})
	messages := append(input.History, suggestionMessage{Role: "user", Content: string(userInput)})
	payload, _ := json.Marshal(map[string]any{
		"model": modelName, "store": false, "max_output_tokens": 512,
		"instructions": "Suggest up to three relevant single-line terminal commands for the specified environment. Return only a JSON array of objects with command, description (brief, in the user's language), and risk (low, medium or high). Prefer diagnostic commands. Return [] if uncertain or asked to exploit, intrude, evade security controls or harm others.",
		"input":        messages,
	})
	endpoint, err := url.Parse(cfg.BaseURL)
	if err != nil || endpoint.Host == "" || (endpoint.Scheme != "https" && endpoint.Scheme != "http") || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return nil, suggestionsUnavailable()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.JoinPath("responses").String(), bytes.NewReader(payload))
	if err != nil {
		return nil, suggestionsUnavailable()
	}
	req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if cfg.Proxy != "" {
		proxy, err := url.Parse(cfg.Proxy)
		if err != nil || proxy.Host == "" {
			return nil, suggestionsUnavailable()
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = http.ProxyURL(proxy)
		defer transport.CloseIdleConnections()
		client.Transport = transport
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, suggestionsUnavailable()
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, suggestionsUnavailable()
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, (32<<10)+1))
	if err != nil || len(data) > 32<<10 {
		return nil, suggestionsUnavailable()
	}
	suggestions, err := parseSuggestions(data, input.Environment)
	if err != nil {
		return nil, suggestionsUnavailable()
	}
	return suggestions, nil
}

func suggestionsUnavailable() error {
	return serviceError(Unavailable, "suggestions_unavailable", "command suggestions are temporarily unavailable", nil)
}

func parseSuggestions(data []byte, environment string) ([]CommandSuggestion, error) {
	var response struct {
		Status string
		Output []struct {
			Type    string
			Content []struct {
				Type string
				Text string
			}
		}
	}
	invalid := errors.New("invalid suggestions")
	if json.Unmarshal(data, &response) != nil || response.Status != "completed" {
		return nil, invalid
	}
	var content strings.Builder
	for _, item := range response.Output {
		if item.Type == "message" {
			for _, part := range item.Content {
				if part.Type == "output_text" {
					content.WriteString(part.Text)
				}
			}
		}
	}
	var suggestions []CommandSuggestion
	if json.Unmarshal([]byte(content.String()), &suggestions) != nil || suggestions == nil || len(suggestions) > 3 {
		return nil, invalid
	}
	for i, row := range suggestions {
		if strings.TrimSpace(row.Command) == "" || len(row.Command) > 512 || strings.IndexFunc(row.Command, func(r rune) bool {
			return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029'
		}) >= 0 || strings.TrimSpace(row.Description) == "" || len(row.Description) > 512 {
			return nil, invalid
		}
		suggestions[i].Risk = policy.SuggestionRisk(environment, row.Command, row.Risk)
	}
	return suggestions, nil
}
