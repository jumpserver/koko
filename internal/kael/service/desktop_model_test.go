package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jumpserver/koko/internal/kael/model"
	agentruntime "github.com/jumpserver/koko/internal/kael/runtime"
)

type desktopProbeEngine struct {
	agentruntime.Engine
	check func(context.Context) (string, error)
}

func (e desktopProbeEngine) CheckDesktopModel(ctx context.Context) (string, error) {
	return e.check(ctx)
}

func TestDesktopModelCheck(t *testing.T) {
	for _, tc := range []struct {
		code string
		err  error
		want string
	}{
		{"desktop_model_ready", nil, "desktop_model_ready"},
		{"desktop_model_image_unverified", nil, "desktop_model_image_unverified"},
		{"", &model.ProviderError{Kind: model.ErrorAuthentication}, "model_authentication"},
		{"", &model.ProviderError{Kind: model.ErrorRateLimit}, "model_rate_limit"},
		{"", &model.ProviderError{Kind: model.ErrorUnavailable, Status: 404}, "desktop_model_endpoint_unverified"},
		{"", context.DeadlineExceeded, "model_timeout"},
		{"", errors.New("private upstream details"), "desktop_model_check_unavailable"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			s := &Service{engine: desktopProbeEngine{check: func(ctx context.Context) (string, error) {
				if _, ok := ctx.Deadline(); !ok {
					return "", errors.New("unbounded diagnostic")
				}
				return tc.code, tc.err
			}}}
			got, err := s.CheckDesktopModel(context.Background())
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}

func TestConcurrentDesktopModelCheck(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &Service{engine: desktopProbeEngine{check: func(ctx context.Context) (string, error) {
		close(started)
		<-release
		return "", ctx.Err()
	}}}
	done := make(chan string, 1)
	go func() {
		code, _ := s.CheckDesktopModel(ctx)
		done <- code
	}()
	<-started
	_, err := s.CheckDesktopModel(ctx)
	var busy *Error
	if !errors.As(err, &busy) || busy.Kind != RateLimited || !busy.Retryable {
		t.Fatalf("expected retryable concurrency limit, got %v", err)
	}
	cancel()
	select {
	case code := <-done:
		if code != "desktop_model_check_unavailable" {
			t.Fatalf("cancelled diagnostic returned %q", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled request waited for the upstream call")
	}
	if _, err = s.CheckDesktopModel(context.Background()); !errors.As(err, &busy) {
		t.Fatal("released probe capacity while the upstream call was still running")
	}
}
