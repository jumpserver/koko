package service

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jumpserver/koko/internal/kael/model"
	agentruntime "github.com/jumpserver/koko/internal/kael/runtime"
)

// CheckDesktopModel runs an explicit diagnostic against the configured provider.
// Each check starts a temporary model session; do not queue extra processes.
func (s *Service) CheckDesktopModel(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return desktopCheckResult("", err), nil
	}
	checker, ok := s.engine.(interface {
		CheckDesktopModel(context.Context) (string, error)
	})
	if !ok {
		return agentruntime.DesktopModelCheckUnavailable, nil
	}
	if !s.desktopModelCheck.TryLock() {
		return "", &Error{Kind: RateLimited, Code: "desktop_model_check_busy", Detail: "A desktop model check is already in progress. Try again shortly.", Retryable: true}
	}
	checkCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	done := make(chan string, 1)
	go func() {
		// Core's configuration client has its own HTTP timeout. Keep the slot
		// until cleanup finishes even if this caller has already timed out.
		result := agentruntime.DesktopModelCheckUnavailable
		defer func() {
			if recover() != nil {
				s.logger.Error("desktop model check stopped unexpectedly")
			}
			s.desktopModelCheck.Unlock()
			done <- result
		}()
		result = desktopCheckResult(checker.CheckDesktopModel(checkCtx))
	}()
	select {
	case <-checkCtx.Done():
		return desktopCheckResult("", checkCtx.Err()), nil
	case result := <-done:
		return desktopCheckResult(result, checkCtx.Err()), nil
	}
}

func desktopCheckResult(code string, err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "model_timeout"
	}
	if err == nil && code != "" {
		return code
	}
	var upstream *model.ProviderError
	if errors.As(err, &upstream) {
		switch upstream.Kind {
		case model.ErrorAuthentication:
			return "model_authentication"
		case model.ErrorRateLimit:
			return "model_rate_limit"
		case model.ErrorTimeout:
			return "model_timeout"
		}
		// A bare 404 can indicate either an unknown model or a gateway without
		// a Responses route. The diagnostic cannot determine which one.
		if upstream.Status == http.StatusNotFound || upstream.Status == http.StatusMethodNotAllowed {
			return "desktop_model_endpoint_unverified"
		}
	}
	return agentruntime.DesktopModelCheckUnavailable
}
