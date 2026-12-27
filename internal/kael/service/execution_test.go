package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jumpserver/koko/internal/kael/domain"
	"github.com/jumpserver/koko/internal/kael/event"
	"github.com/jumpserver/koko/internal/kael/model"
	"github.com/jumpserver/koko/internal/kael/policy"
	"github.com/jumpserver/koko/internal/kael/ports"
	agentruntime "github.com/jumpserver/koko/internal/kael/runtime"
	"github.com/jumpserver/koko/internal/kael/store"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestRunFailureLogging(t *testing.T) {
	for _, tc := range []struct {
		err   error
		level zapcore.Level
	}{
		{&model.ProviderError{Kind: model.ErrorInvalidRequest, Status: 400}, zap.WarnLevel},
		{&model.ProviderError{Kind: model.ErrorRateLimit, Status: 429}, zap.WarnLevel},
		{&model.ProviderError{Kind: model.ErrorTimeout}, zap.WarnLevel},
		{ports.ErrCapacity, zap.ErrorLevel},
	} {
		s, _, run, _, _ := approvalFixture(t)
		core, logs := observer.New(zap.InfoLevel)
		s.logger = zap.New(core, zap.AddStacktrace(zap.ErrorLevel))
		s.finishFailed(run, nil, tc.err)
		entries := logs.All()
		wantStack := tc.level == zap.ErrorLevel
		if len(entries) != 1 || entries[0].Level != tc.level || (entries[0].Stack != "") != wantStack {
			t.Fatalf("expected one %s log, got %+v", tc.level, entries)
		}
	}
}

func TestOutputLimitRetainsPartialMessage(t *testing.T) {
	s, principal, run, _, _ := approvalFixture(t)
	core, logs := observer.New(zap.WarnLevel)
	s.logger = zap.New(core, zap.AddStacktrace(zap.ErrorLevel))
	ctx := t.Context()
	output := &domain.Message{ID: "reply", ConversationID: run.ConversationID, SubjectID: principal.SubjectID, OrganizationID: principal.OrganizationID, Role: "assistant"}
	if err := s.store.Transaction(ctx, func(tx ports.Tx) error { return tx.CreateMessage(output) }); err != nil {
		t.Fatal(err)
	}
	// HTML escaping makes this 64 KiB answer larger than one JSON event.
	text := strings.Repeat("<", domain.MaxMessageBytes)
	if err := s.persistMessageDelta(ctx, run, output, text, false); err != nil {
		t.Fatal(err)
	}
	err := s.persistMessageDelta(ctx, run, output, "x", false)
	if err == nil {
		t.Fatal("accepted oversized answer")
	}
	s.finishFailed(run, output, err)
	stored, err := s.Run(ctx, principal, run.ID)
	if err != nil || !stored.Partial || stored.ErrorCode != model.OutputLimitCode || stored.State != "failed" {
		t.Fatalf("unexpected terminal state: %+v, %v", stored, err)
	}
	messages, err := s.ListMessages(ctx, principal, run.ConversationID, 0, 1)
	if err != nil || len(messages.Results) != 1 || messages.Results[0].Content != text {
		t.Fatalf("partial message lost: %v", err)
	}
	entries := logs.All()
	if len(entries) != 1 || entries[0].Level != zap.WarnLevel || entries[0].Stack != "" ||
		entries[0].ContextMap()["output_bytes"] != int64(domain.MaxMessageBytes+1) || entries[0].ContextMap()["limit_bytes"] != int64(domain.MaxMessageBytes) {
		t.Fatalf("unexpected output limit diagnostics: %+v", entries)
	}
}

func TestModelRetryProgress(t *testing.T) {
	ctx := t.Context()
	s := &Service{store: store.NewMemory(), bus: event.NewBus(), eventRetention: time.Minute}
	run := &domain.Run{ID: "run", PanelSessionID: "panel", ConversationID: "conversation", OutputMessageID: "reply", State: "running"}
	if err := s.store.Transaction(ctx, func(tx ports.Tx) error {
		if err := tx.CreatePanel(&domain.PanelSession{ID: run.PanelSessionID}); err != nil {
			return err
		}
		return tx.CreateRun(run)
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.modelStarted(ctx, run, 1, model.Info{}); err != nil {
		t.Fatal(err)
	}
	if err := s.modelRetrying(ctx, run, 1, 5, 504); err != nil {
		t.Fatal(err)
	}
	if err := s.modelCompleted(ctx, run, 1, model.Result{}, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.modelRetrying(ctx, run, 2, 5, 503); err != context.Canceled {
		t.Fatal("completed model call accepted a late retry")
	}
	items, _, err := s.Deliveries(ctx, domain.Principal{}, run.PanelSessionID, 1, 10)
	if err != nil || len(items) != 2 || items[0].Type != "model.retrying" || items[1].Type != "model.completed" {
		t.Fatalf("unexpected deliveries: %+v, %v", items, err)
	}
	retry := items[0]
	var data map[string]any
	if retry.RunID != run.ID || retry.MessageID != run.OutputMessageID || json.Unmarshal(retry.Payload, &data) != nil ||
		data["attempt"] != 1.0 || data["max_retries"] != 5.0 || data["http_status"] != 504.0 || data["error_code"] != "model_timeout" {
		t.Fatalf("unexpected retry: %+v %s", retry, retry.Payload)
	}
}

func TestPublicDesktopModelFailure(t *testing.T) {
	for _, reason := range []agentruntime.DesktopModelFailure{agentruntime.DesktopModelToolsUnverified, agentruntime.DesktopModelImageRejected, agentruntime.DesktopModelResponsesUnavailable} {
		code, detail, stage, next := publicFailure(fmt.Errorf("PRIVATE diagnostic: %w", reason))
		if code != string(reason) || detail == "" || strings.Contains(detail, "PRIVATE") || stage != "model" || next != "check_model_config" {
			t.Errorf("unexpected public failure: %s %s %s %s", code, detail, stage, next)
		}
	}
	if code, _, _, _ := publicFailure(agentruntime.DesktopModelFailure("PRIVATE")); code != "run_failed" {
		t.Errorf("unknown failure code exposed: %s", code)
	}
}

func TestDesktopRunApprovalMode(t *testing.T) {
	if features, _ := (&Service{}).Bootstrap()["features"].(map[string]bool); !features["desktop_approval_modes"] {
		t.Fatal("desktop approval modes not advertised to Luna")
	}
	ctx := context.Background()
	principal := domain.Principal{SubjectID: "user", OrganizationID: "org"}
	const (
		readScreen = iota
		act
		closeSessions
	)
	schema := json.RawMessage(`{"type":"object"}`)
	tools := []RegistrationDefinition{
		{Name: "desktop_read_screen", InputSchema: schema, Annotations: map[string]any{"readOnlyHint": true}, Meta: map[string]any{policy.CommandPolicyMetaKey: policy.ShellReadOnlyPolicy}},
		{Name: "desktop_act", InputSchema: schema, Annotations: map[string]any{"destructiveHint": true}},
		{Name: "close_sessions", InputSchema: schema},
	}
	for _, tc := range []struct {
		profile, panel, mode string
		tool                 int
		confirm, invalid     bool
	}{
		{"workspace", "auto", "", act, true, false},
		{"workspace", "auto", "auto", readScreen, false, false},
		{"workspace", "auto", "always", readScreen, true, false},
		{"workspace", "auto", "never", act, false, false},
		{"workspace", "auto", "never", closeSessions, true, false},
		{"workspace", "always", "never", act, true, false},
		{"workspace", "auto", "unknown", act, false, true},
		{"terminal", "auto", "never", act, false, true},
	} {
		t.Run(tc.profile+"/"+tc.panel+"/"+tc.mode+"/"+tools[tc.tool].Name, func(t *testing.T) {
			s := &Service{store: store.NewMemory(), bus: event.NewBus(), engine: &agentruntime.Harness{}, panelLease: time.Minute, registrationLease: time.Minute}
			conversation, err := s.CreateConversation(ctx, principal, CreateConversationRequest{Profile: tc.profile})
			if err != nil {
				t.Fatal(err)
			}
			message, _, err := s.CreateMessage(ctx, principal, conversation.ID, CreateMessageRequest{Content: "test"})
			if err != nil {
				t.Fatal(err)
			}
			panel, err := s.CreatePanel(ctx, principal, CreatePanelRequest{ConversationID: conversation.ID, ClientInstanceID: "client", ApprovalMode: tc.panel})
			if err != nil {
				t.Fatal(err)
			}
			registry, err := s.ReplaceRegistrations(ctx, principal, panel.ID, ReplaceRegistrationsRequest{Registrations: tools})
			if err != nil {
				t.Fatal(err)
			}
			run, err := s.CreateRun(ctx, principal, CreateRunRequest{ConversationID: conversation.ID, InputMessageID: message.ID, PanelSessionID: panel.ID, CapabilityMode: "panel", DesktopApprovalMode: tc.mode})
			if tc.invalid {
				if e, ok := err.(*Error); !ok || e.Code != "invalid_desktop_approval_mode" {
					t.Fatalf("expected invalid desktop approval mode, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			_, approval, err := s.prepareToolCall(ctx, run, registry.Registrations[tc.tool], json.RawMessage(`{}`), 0)
			if err != nil || (approval != nil) != tc.confirm {
				t.Fatalf("approval required=%v, err=%v", approval != nil, err)
			}
			if approval != nil && tc.tool == readScreen {
				if _, _, err = s.DecideApproval(ctx, principal, approval.ID, ApprovalDecisionRequest{Decision: "approve", Remember: true}); err == nil {
					t.Fatal("desktop tool inherited command approval memory")
				}
			}
		})
	}
}

func approvalFixture(t *testing.T) (*Service, domain.Principal, *domain.Run, *domain.ToolCall, *domain.Approval) {
	t.Helper()
	return approvalFixtureForTool(t, "inspect_resource")
}

func approvalFixtureForTool(t *testing.T, name string) (*Service, domain.Principal, *domain.Run, *domain.ToolCall, *domain.Approval) {
	t.Helper()
	ctx := context.Background()
	s := &Service{store: store.NewMemory(), bus: event.NewBus(), logger: zap.NewNop(), panelLease: time.Minute, registrationLease: time.Minute}
	principal := domain.Principal{SubjectID: "user", OrganizationID: "org"}
	if err := s.store.Transaction(ctx, func(tx ports.Tx) error {
		return tx.CreateConversation(&domain.Conversation{ID: "conversation", SubjectID: principal.SubjectID, OrganizationID: principal.OrganizationID, Kind: "capability", Profile: "workspace", Status: "active"})
	}); err != nil {
		t.Fatal(err)
	}
	panel, err := s.CreatePanel(ctx, principal, CreatePanelRequest{ConversationID: "conversation", ClientInstanceID: "client", ApprovalMode: "always"})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := s.ReplaceRegistrations(ctx, principal, panel.ID, ReplaceRegistrationsRequest{Registrations: []RegistrationDefinition{{Name: name, InputSchema: json.RawMessage(`{"type":"object"}`), Annotations: map[string]any{"readOnlyHint": true}}}})
	if err != nil {
		t.Fatal(err)
	}
	run := &domain.Run{ID: "run", Profile: "workspace", ConversationID: panel.ConversationID, PanelSessionID: panel.ID, SubjectID: principal.SubjectID, OrganizationID: principal.OrganizationID, RegistryRevision: registry.RegistryRevision, State: "running"}
	if err = s.store.Transaction(ctx, func(tx ports.Tx) error { return tx.CreateRun(run) }); err != nil {
		t.Fatal(err)
	}
	call, approval, err := s.prepareToolCall(ctx, run, registry.Registrations[0], json.RawMessage(`{}`), 0)
	if err != nil || approval == nil {
		t.Fatalf("prepare approval: %v", err)
	}
	return s, principal, run, call, approval
}

func TestApprovalLifetimeIndependentOfHeartbeat(t *testing.T) {
	s, principal, run, call, approval := approvalFixture(t)
	if approval.ExpiresAt.Sub(approval.CreatedAt) != 10*time.Minute {
		t.Fatal("approval lifetime follows the panel lease")
	}
	if _, err := s.HeartbeatPanel(context.Background(), principal, run.PanelSessionID); err != nil {
		t.Fatal(err)
	}
	stored, err := s.Approval(context.Background(), principal, approval.ID)
	if err != nil || !stored.ExpiresAt.Equal(approval.ExpiresAt) {
		t.Fatalf("heartbeat changed approval lifetime: %v", err)
	}
	if _, _, err = s.DecideApproval(context.Background(), principal, approval.ID, ApprovalDecisionRequest{Decision: "approve"}); err != nil {
		t.Fatal(err)
	}
	if err = s.dispatchToolCall(context.Background(), run, call); err != nil {
		t.Fatal(err)
	}
}

func TestApprovalExpiryPublishesOnceAndStopsWithoutFailure(t *testing.T) {
	for _, path := range []string{"wait", "decision", "dispatch", "maintenance"} {
		t.Run(path, func(t *testing.T) {
			ctx := context.Background()
			s, principal, run, call, approval := approvalFixture(t)
			logs, observed := observer.New(zap.InfoLevel)
			s.logger = zap.New(logs)
			if err := s.store.Transaction(ctx, func(tx ports.Tx) error {
				approval.ExpiresAt = time.Now().Add(-time.Second)
				if path == "dispatch" {
					now := time.Now()
					approval.State, approval.ResolvedAt = "approved", &now
				}
				return tx.SaveApproval(approval)
			}); err != nil {
				t.Fatal(err)
			}
			var err error
			switch path {
			case "decision":
				_, _, err = s.DecideApproval(ctx, principal, approval.ID, ApprovalDecisionRequest{Decision: "approve"})
			case "dispatch":
				err = s.dispatchToolCall(ctx, run, call)
			case "maintenance":
				if err = s.store.Transaction(ctx, func(tx ports.Tx) error { return tx.Maintain(time.Now(), time.Now().Add(-time.Hour)) }); err != nil {
					t.Fatal(err)
				}
				fallthrough
			default:
				err = s.waitApproval(ctx, run, call, approval)
			}
			if !isApprovalExpired(err) {
				t.Fatalf("expected approval expiry, got %v", err)
			}
			s.finishCancelled(run, nil, err)
			if _, _, err = s.DecideApproval(ctx, principal, approval.ID, ApprovalDecisionRequest{Decision: "approve"}); !isApprovalExpired(err) {
				t.Fatalf("late decision: %v", err)
			}
			stored, err := s.Run(ctx, principal, run.ID)
			if err != nil || stored.State != "cancelled" || stored.ErrorCode != "approval_expired" {
				t.Fatalf("unexpected run: %+v %v", stored, err)
			}
			if observed.FilterLevelExact(zap.ErrorLevel).Len() != 0 {
				t.Fatal("expiry logged as an error")
			}
			if err = s.store.View(ctx, func(tx ports.Tx) error {
				deliveries, _, err := tx.ListDeliveries(run.PanelSessionID, 0, 100, time.Time{})
				resolved := 0
				for _, item := range deliveries {
					if item.Type == "tool.call" || item.Type == "run.failed" {
						t.Fatalf("unexpected event %s", item.Type)
					}
					if item.Type == "approval.resolved" {
						resolved++
					}
				}
				if resolved != 1 {
					t.Fatalf("got %d approval resolutions", resolved)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRunTimeoutResolvesPendingApproval(t *testing.T) {
	s, principal, run, _, approval := approvalFixture(t)
	s.finishCancelled(run, nil, context.DeadlineExceeded)
	stored, err := s.Approval(context.Background(), principal, approval.ID)
	if err != nil || stored.State != "cancelled" {
		t.Fatalf("approval left pending: %+v %v", stored, err)
	}
}
