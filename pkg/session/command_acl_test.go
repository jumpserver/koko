package session

import (
	"testing"

	"github.com/jumpserver-dev/sdk-go/model"
)

func TestShellCommandACL(t *testing.T) {
	rules := model.CommandACLs{
		{ID: "allow-cat", Action: model.ActionAccept, CommandGroups: []model.CommandFilterItem{
			{Type: "command", Content: "cat", RePattern: `\bcat\b`},
		}},
		{ID: "deny", Action: model.ActionReject, CommandGroups: []model.CommandFilterItem{
			{Type: "command", Content: "passwd\nservice stop\nrm /tmp/*", IgnoreCase: true, RePattern: `\bpasswd\b|service\s+stop|rm\s+/tmp/\*`},
		}},
		{ID: "raw", Action: model.ActionReview, CommandGroups: []model.CommandFilterItem{
			{Type: "regex", RePattern: `^echo +audit$`},
		}},
	}
	for _, tc := range []struct{ input, acl string }{
		{"passwd alice", "deny"},
		{"cat /etc/passwd", "allow-cat"},
		{"echo passwd", ""},
		{"find /etc -name passwd", ""},
		{"cat input\rpasswd", "allow-cat"}, // A bare CR is data in SSH exec.
		{"echo data > /tmp/passwd", ""},
		{"echo hello # passwd", ""},
		{"printf '%s' 'service stop'", ""},
		{"sudo cat /etc/passwd", "allow-cat"},
		{"LC_ALL=C sudo -u root -- /usr/bin/passwd", "deny"},
		{"env LC_ALL=C command 'pass'wd", "deny"},
		{"cat /etc/passwd | PASSWD", "deny"},
		{"cat input && passwd", "deny"},
		{"echo \"$(passwd)\"", "deny"},
		{"service 'stop' app", "deny"},
		{"service stopping app", ""},
		{"rm /tmp/*", "deny"},
		{"echo  audit", "raw"},
		{"echo 'passwd", "deny"}, // Incomplete terminal input uses the legacy check.
		{"bash -c 'passwd alice'", "deny"},
		{"bash -c 'cat /etc/passwd'", "allow-cat"},
		{"cat input\npasswd", "deny"},
	} {
		match := MatchCommandACL(rules, tc.input, true)
		var id string
		if match.ACL != nil {
			id = match.ACL.ID
		}
		if id != tc.acl {
			t.Errorf("%q: got %q, want %q", tc.input, id, tc.acl)
		}
	}
	if match := MatchCommandACL(rules[1:], "cat /etc/passwd", true); match.ACL != nil {
		t.Errorf("filename matched shell command rule: %+v", match)
	}
	if match := MatchTerminalCommandACL(rules, "cat input\rpasswd", true); match.ACL == nil || match.ACL.ID != "deny" {
		t.Errorf("terminal paste = %+v", match)
	}
	if match := MatchCommandACL(rules[1:], "cat /etc/passwd", false); match.ACL == nil || match.Text != "passwd" {
		t.Errorf("legacy text match = %+v", match)
	}
}

func TestShellACLActionPriority(t *testing.T) {
	rule := func(priority int, action model.CommandAction, command string) model.CommandACL {
		return model.CommandACL{Priority: priority, Action: action,
			CommandGroups: []model.CommandFilterItem{{Type: "command", Content: command}}}
	}
	source := model.CommandACLs{
		rule(3, model.ActionReject, "passwd"),
		rule(1, model.ActionWarning, "id"),
		rule(0, model.ActionAccept, "cat"),
		rule(1, model.ActionNotifyAndWarn, "passwd"),
		rule(2, model.ActionReview, "id"),
	}
	terminal, exec := OrderedCommandACLs(source), SSHExecCommandACLs(source)
	for _, tc := range []struct {
		rules model.CommandACLs
		input string
		want  model.CommandAction
	}{
		{terminal, "cat input && id && passwd", model.ActionNotifyAndWarn},
		{exec, "cat input", model.ActionAccept},
		{exec, "cat input && id", model.ActionReview},
		{exec, "cat input && id && passwd", model.ActionReject},
	} {
		match := MatchCommandACL(tc.rules, tc.input, true)
		if match.ACL == nil || match.ACL.Action != tc.want {
			t.Errorf("%q: matched %+v, want %s", tc.input, match.ACL, tc.want)
		}
	}
	if source[0].Action != model.ActionReject || source[4].Action != model.ActionReview {
		t.Error("session ACL ordering or filtering mutated the token")
	}
}

func TestUsesShellACL(t *testing.T) {
	for _, tc := range []struct {
		protocol, category, platform string
		want                         bool
	}{
		{"ssh", "host", "linux", true}, {"ssh", "host", "unix", true}, {"ssh", "host", "macos", true},
		{"telnet", "host", "linux", false}, {"ssh", "device", "linux", false},
		{"ssh", "host", "windows", false}, {"ssh", "", "", false},
	} {
		p := model.Platform{Category: model.LabelValue{Value: tc.category}, Type: model.LabelValue{Value: tc.platform}}
		if got := UsesShellACL(tc.protocol, &p); got != tc.want {
			t.Errorf("%s/%s/%s = %v, want %v", tc.protocol, tc.category, tc.platform, got, tc.want)
		}
	}
}
