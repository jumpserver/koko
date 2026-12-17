package sessiontools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jumpserver/koko/pkg/srvconn"
)

const (
	MCPToolExecuteCommand    = "execute_command"
	MCPToolExecuteShell      = "execute_shell"
	MCPToolExecuteSQL        = "execute_sql"
	MCPToolExecuteRedis      = "execute_redis"
	MCPToolExecuteMongoDB    = "execute_mongodb"
	MCPExecutionModesMetaKey = "com.jumpserver/executionModes"
	MCPToolKindMetaKey       = "com.jumpserver/toolKind"
	MCPCommandPolicyMetaKey  = "com.jumpserver/commandPolicy"
	MCPShellReadOnlyPolicy   = "shell-readonly-v1"
	MCPExecutionAuto         = "auto"
	MCPExecutionPTY          = "pty"
	MCPExecutionBackground   = "background"
	defaultMCPCommandTime    = 2 * time.Minute
	maximumMCPCommandTime    = 10 * time.Minute
	maximumMCPReviewTime     = 10 * time.Minute
	maximumMCPCommandSize    = 64 * 1024
	mcpCommandInputPattern   = "^[^\\x00-\\x1F\\x7F-\\x9F\u2028\u2029]*$"
)

type MCPCommandHooks struct {
	CommandDisplay   func(string) string
	CommandACLCheck  func(string) CommandACLDecision
	CommandACLReview func(
		context.Context,
		CommandACLDecision,
		string,
		func(CommandACLDecision),
	) (CommandACLDecision, error)
	BackgroundRecord    func(string, string, *int, *CommandACLDecision)
	ExecutionGuard      func() error
	BackgroundGuard     func() error
	BackgroundAvailable func() bool
	PTYExecute          func(
		context.Context,
		string,
		*CommandACLDecision,
	) (string, *int, error)
}

type CommandACLDecision struct {
	FromReview   bool     `json:"-"`
	ReviewClosed bool     `json:"-"`
	Action       string   `json:"action"`
	ACLID        string   `json:"acl_id,omitempty"`
	ItemID       string   `json:"item_id,omitempty"`
	Name         string   `json:"name,omitempty"`
	Matched      string   `json:"matched,omitempty"`
	DetailURL    string   `json:"detail_url,omitempty"`
	Reviewers    []string `json:"reviewers,omitempty"`
	Processor    string   `json:"processor,omitempty"`
	Reviewed     bool     `json:"reviewed,omitempty"`
}

type CommandExecutor interface {
	Execute(context.Context, string, func(string)) (string, *int, error)
	Close() error
}

type CommandConstraints struct {
	BackgroundEligible  bool
	MaxExecutionSeconds int
	// Optional normalized PTY command, applied before authorization and auditing.
	PTYCommand string
}

type CommandValidator func(string) (CommandConstraints, error)

type MCPCommandToolOptions struct {
	Executor CommandExecutor
	Validate CommandValidator
	Protocol string
	Hooks    MCPCommandHooks
}

type MCPCommandResult struct {
	Command         string              `json:"command"`
	Execution       string              `json:"execution"`
	Output          string              `json:"output"`
	OutputTruncated bool                `json:"output_truncated,omitempty"`
	ExitCode        *int                `json:"exit_code,omitempty"`
	CommandACL      *CommandACLDecision `json:"command_acl,omitempty"`
}

type mcpCommandArguments struct {
	Command        string `json:"command"`
	Execution      string `json:"execution,omitempty"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
}

type mcpCommandTool struct {
	executor CommandExecutor
	validate CommandValidator
	protocol string
	hooks    MCPCommandHooks
	close    sync.Once
}

func NewCommandTool(options MCPCommandToolOptions) (MCPToolHandler, error) {
	if options.Executor == nil && options.Hooks.PTYExecute == nil {
		return nil, errors.New("connection command executor is required")
	}
	if options.Validate == nil {
		return nil, errors.New("connection command validator is required")
	}
	return &mcpCommandTool{
		executor: options.Executor, validate: options.Validate,
		protocol: strings.ToLower(strings.TrimSpace(options.Protocol)), hooks: options.Hooks,
	}, nil
}

func (t *mcpCommandTool) Definition() MCPToolDefinition {
	executionModes := t.executionModes()
	title, description, commandDescription := commandToolPresentation(t.protocol)
	name := commandToolName(t.protocol)
	executionDescription := "Select how to execute the command; auto chooses the safest available mode"
	if isSQLProtocol(t.protocol) {
		executionDescription = "SQL runs in the active audited terminal"
	} else if t.protocol == srvconn.ProtocolWinRM {
		executionDescription = "Auto prefers PTY to show the command and output in the current terminal; background runs without terminal output. Both use the active PowerShell runspace."
	}
	meta := map[string]any{
		MCPExecutionModesMetaKey: executionModes,
		MCPToolKindMetaKey:       "command",
	}
	if (name == MCPToolExecuteShell || name == MCPToolExecuteCommand) && t.protocol != srvconn.ProtocolWinRM {
		meta[MCPCommandPolicyMetaKey] = MCPShellReadOnlyPolicy
	}
	return MCPToolDefinition{
		Name: name, Title: title, Description: description,
		OutputSchema: commandOutputSchema(),
		Annotations: map[string]any{
			"readOnlyHint": false, "openWorldHint": true,
		},
		Meta: meta,
		InputSchema: map[string]any{
			"type": "object", "additionalProperties": false,
			"properties": map[string]any{
				"command": map[string]any{
					"type": "string", "minLength": 1,
					"maxLength":   maximumMCPCommandSize,
					"pattern":     mcpCommandInputPattern,
					"description": commandDescription + " Use one line without control characters.",
				},
				"timeout_seconds": map[string]any{
					"type": "integer", "minimum": 1,
					"maximum":     int(maximumMCPCommandTime / time.Second),
					"description": "Execution timeout in seconds; omit to use the bounded session default",
				},
				"execution": map[string]any{
					"type": "string", "enum": executionModes,
					"description": executionDescription,
				},
			},
			"required": []string{"command"},
		},
	}
}

func (t *mcpCommandTool) executionModes() []string {
	executionModes := []string{MCPExecutionAuto}
	if t.hooks.PTYExecute != nil {
		executionModes = append(executionModes, MCPExecutionPTY)
	}
	if t.hooks.BackgroundAvailable != nil && t.hooks.BackgroundAvailable() {
		executionModes = append(executionModes, MCPExecutionBackground)
	}
	return executionModes
}

func (t *mcpCommandTool) Call(
	ctx context.Context,
	arguments json.RawMessage,
) (result any, err error) {
	var args mcpCommandArguments
	decoder := json.NewDecoder(bytes.NewReader(arguments))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&args); err != nil {
		return nil, fmt.Errorf("decode command arguments: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("command arguments have trailing data")
	}
	if len(args.Command) > maximumMCPCommandSize {
		return nil, fmt.Errorf("command exceeds %d bytes", maximumMCPCommandSize)
	}
	if containsCommandLineBreakOrControl(args.Command) {
		return nil, errors.New("command must not contain line breaks or control characters")
	}
	command := strings.TrimSpace(args.Command)
	if command == "" {
		return nil, errors.New("command is required")
	}
	display := command
	if t.hooks.CommandDisplay != nil {
		display = t.hooks.CommandDisplay(command)
	}
	var decision *CommandACLDecision
	audited := false
	defer func() {
		if !audited && err != nil && t.hooks.BackgroundRecord != nil {
			t.hooks.BackgroundRecord(command, err.Error(), nil, decision)
		}
	}()
	constraints, err := t.validate(command)
	if err != nil {
		if display != command {
			return nil, errors.New("invalid database command")
		}
		return nil, err
	}
	execution, err := t.selectExecution(args.Execution, constraints)
	if err != nil {
		return nil, err
	}
	if execution == MCPExecutionPTY && constraints.PTYCommand != "" {
		if display == command {
			display = constraints.PTYCommand
		}
		command = constraints.PTYCommand
		if len(command) > maximumMCPCommandSize {
			return nil, fmt.Errorf("command exceeds %d bytes after PTY normalization", maximumMCPCommandSize)
		}
	}
	if t.hooks.ExecutionGuard != nil {
		if err = t.hooks.ExecutionGuard(); err != nil {
			return nil, err
		}
	}
	decision, err = t.authorize(ctx, command, display)
	if err != nil {
		return nil, err
	}
	timeout := defaultMCPCommandTime
	if args.TimeoutSeconds > 0 {
		timeout = time.Duration(args.TimeoutSeconds) * time.Second
	}
	if timeout > maximumMCPCommandTime {
		return nil, fmt.Errorf(
			"timeout_seconds exceeds %d",
			int(maximumMCPCommandTime/time.Second),
		)
	}
	if constraints.MaxExecutionSeconds > 0 {
		ruleTimeout := time.Duration(constraints.MaxExecutionSeconds) * time.Second
		if ruleTimeout < timeout {
			timeout = ruleTimeout
		}
	}
	if t.hooks.ExecutionGuard != nil {
		if err = t.hooks.ExecutionGuard(); err != nil {
			return nil, err
		}
	}
	if err = t.recheckAuthorization(command, decision); err != nil {
		return nil, err
	}
	guard := t.hooks.ExecutionGuard
	if execution == MCPExecutionBackground {
		guard = t.hooks.BackgroundGuard
		if guard != nil {
			if err = guard(); err != nil {
				return nil, err
			}
		}
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err = execCtx.Err(); err != nil {
		return nil, err
	}
	progress := map[string]any{
		"status": "running", "command": display, "execution": execution,
		"command_acl": decision,
	}
	ReportProgress(execCtx, progress)
	guardFailure := make(chan error, 1)
	guardDone := make(chan struct{})
	go t.watchGuard(execCtx, cancel, guard, guardFailure, guardDone, progress)
	var output string
	var exitCode *int
	var executeErr error
	if execution == MCPExecutionPTY {
		// Ordinary PTY execution owns its audit, including failures before submission.
		audited = t.protocol != srvconn.ProtocolWinRM
		output, exitCode, executeErr = t.hooks.PTYExecute(execCtx, command, decision)
	} else {
		if t.executor == nil {
			close(guardDone)
			return nil, errors.New("background command executor is unavailable")
		}
		output, exitCode, executeErr = t.executor.Execute(execCtx, command, nil)
	}
	close(guardDone)
	select {
	case guardErr := <-guardFailure:
		executeErr = guardErr
	default:
	}
	if executeErr == nil && guard != nil {
		if guardErr := guard(); guardErr != nil {
			executeErr = guardErr
		}
	}
	if (execution == MCPExecutionBackground || t.protocol == srvconn.ProtocolWinRM) && t.hooks.BackgroundRecord != nil {
		recordedOutput := output
		if executeErr != nil {
			recordedOutput = strings.TrimSpace(recordedOutput + "\n" + executeErr.Error())
		}
		t.hooks.BackgroundRecord(command, recordedOutput, exitCode, decision)
		audited = true
	}
	if display != command {
		output = "[credential-bearing database command]"
		if executeErr != nil {
			return nil, errors.New("database command failed")
		}
	}
	if executeErr != nil {
		return nil, executeErr
	}
	return MCPCommandResult{
		Command: display, Execution: execution, Output: output,
		OutputTruncated: commandOutputTruncated(output),
		ExitCode:        exitCode, CommandACL: decision,
	}, nil
}

func containsCommandLineBreakOrControl(command string) bool {
	for _, value := range command {
		if unicode.IsControl(value) || value == '\u2028' || value == '\u2029' {
			return true
		}
	}
	return false
}

func (t *mcpCommandTool) selectExecution(
	requested string,
	constraints CommandConstraints,
) (string, error) {
	requested = strings.ToLower(strings.TrimSpace(requested))
	if requested == "" {
		requested = MCPExecutionAuto
	}
	backgroundAvailable := t.hooks.BackgroundAvailable != nil &&
		t.hooks.BackgroundAvailable()
	switch requested {
	case MCPExecutionAuto:
		if t.protocol == srvconn.ProtocolWinRM && t.hooks.PTYExecute != nil {
			return MCPExecutionPTY, nil
		}
		if constraints.BackgroundEligible && backgroundAvailable {
			return MCPExecutionBackground, nil
		}
		if t.hooks.PTYExecute != nil {
			return MCPExecutionPTY, nil
		}
		return "", errors.New("no eligible command execution path is available")
	case MCPExecutionBackground:
		if !constraints.BackgroundEligible {
			return "", errors.New("command is not eligible for background execution")
		}
		if !backgroundAvailable {
			return "", errors.New("background execution is unavailable")
		}
		return MCPExecutionBackground, nil
	case MCPExecutionPTY:
		if t.hooks.PTYExecute == nil {
			return "", errors.New("PTY execution is unavailable")
		}
		return MCPExecutionPTY, nil
	default:
		return "", errors.New("execution must be auto, pty, or background")
	}
}

func commandOutputTruncated(output string) bool {
	return strings.Contains(output, "output truncated")
}

func (t *mcpCommandTool) authorize(
	ctx context.Context,
	command, display string,
) (*CommandACLDecision, error) {
	if t.hooks.CommandACLCheck == nil {
		return nil, nil
	}
	decision := t.hooks.CommandACLCheck(command)
	if command != display {
		decision.Matched = ""
	}
	switch decision.Action {
	case "reject":
		return &decision, fmt.Errorf("command rejected by ACL %q", decision.Name)
	case "notify_and_warn":
		if t.protocol == srvconn.ProtocolWinRM || isSQLProtocol(t.protocol) || t.protocol == srvconn.ProtocolRedis || t.protocol == srvconn.ProtocolMongoDB {
			// AI has no user-bound ACL warning confirmation channel.
			// Refuse until that handshake exists; the terminal supports y/N.
			return &decision, errors.New("command requires risk confirmation in the terminal; command was not executed")
		}
		return &decision, nil
	case "review":
		if t.hooks.CommandACLReview == nil {
			return &decision, errors.New("command ACL review is unavailable")
		}
		reviewCtx, cancel := context.WithTimeout(ctx, maximumMCPReviewTime)
		defer cancel()
		reviewed, err := t.hooks.CommandACLReview(reviewCtx, decision, command, func(current CommandACLDecision) {
			ReportProgress(reviewCtx, map[string]any{
				"status": "awaiting_approval", "command": display, "command_acl": current,
			})
		})
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return &decision, fmt.Errorf("command review wait expired; command was not executed: %w", err)
			}
			return &decision, err
		}
		if err = reviewCtx.Err(); err != nil {
			return &decision, err
		}
		if reviewed.Action != "accept" {
			return &reviewed, errors.New("command review was rejected or closed; command was not executed")
		}
		return &reviewed, nil
	case "", "Unknown":
		return nil, nil
	default:
		return &decision, nil
	}
}

func (t *mcpCommandTool) recheckAuthorization(
	command string,
	approved *CommandACLDecision,
) error {
	if t.hooks.CommandACLCheck == nil {
		return nil
	}
	current := t.hooks.CommandACLCheck(command)
	if current.Action == "reject" {
		return fmt.Errorf("command rejected by ACL %q", current.Name)
	}
	if approved == nil {
		if current.Action == "" || current.Action == "Unknown" {
			return nil
		}
		return errors.New("command ACL changed before execution")
	}
	if current.ACLID != approved.ACLID || current.ItemID != approved.ItemID {
		return errors.New("command ACL changed before execution")
	}
	if approved.Reviewed {
		if current.Action != "review" {
			return errors.New("reviewed command ACL changed before execution")
		}
		return nil
	}
	if current.Action != approved.Action {
		return errors.New("command ACL changed before execution")
	}
	return nil
}

func (t *mcpCommandTool) watchGuard(
	ctx context.Context,
	cancel context.CancelFunc,
	guard func() error,
	failure chan<- error,
	done <-chan struct{},
	progress map[string]any,
) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-ticker.C:
			ReportProgress(ctx, progress)
			if guard == nil {
				continue
			}
			if err := guard(); err != nil {
				select {
				case failure <- err:
				default:
				}
				cancel()
				return
			}
		}
	}
}

func (t *mcpCommandTool) Close() error {
	var err error
	t.close.Do(func() {
		if t.executor != nil {
			err = t.executor.Close()
		}
	})
	return err
}
