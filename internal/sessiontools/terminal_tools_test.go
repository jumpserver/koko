package sessiontools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jumpserver/koko/pkg/srvconn"
)

func TestSQLToolRedactsProgressAndResult(t *testing.T) {
	const command = "ALTER USER app PASSWORD 'new-value'"
	const display = "ALTER USER app PASSWORD '[redacted]'"
	tool, err := NewCommandTool(MCPCommandToolOptions{Protocol: srvconn.ProtocolPostgresql, Validate: ProtocolCommandValidator(srvconn.ProtocolPostgresql),
		Hooks: MCPCommandHooks{
			CommandDisplay: func(string) string { return display },
			CommandACLCheck: func(sql string) CommandACLDecision {
				if sql != command+";" {
					t.Fatal("ACL did not receive effective SQL")
				}
				return CommandACLDecision{Action: "warning", Matched: "new-value"}
			},
			PTYExecute: func(_ context.Context, sql string, _ *CommandACLDecision) (string, *int, error) {
				if sql != command+";" {
					t.Fatal("driver input changed")
				}
				return "new-value", nil, nil
			},
		}})
	if err != nil {
		t.Fatal(err)
	}
	check := func(value any) {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil || strings.Contains(string(data), "new-value") {
			t.Error("credential leaked through tool response")
		}
	}
	ctx := context.WithValue(t.Context(), mcpProgressKey{}, check)
	args, err := json.Marshal(map[string]string{"command": command})
	if err != nil {
		t.Fatal(err)
	}
	result, err := tool.Call(ctx, args)
	if err != nil {
		t.Fatal(err)
	}
	check(result)
}
