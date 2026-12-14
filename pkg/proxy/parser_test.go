package proxy

import (
	"strings"
	"testing"

	"github.com/LeeEirc/terminalparser"
	"github.com/jumpserver-dev/sdk-go/model"
	"github.com/jumpserver/koko/pkg/exchange"
	"github.com/jumpserver/koko/pkg/srvconn"
	"github.com/jumpserver/koko/pkg/zmodem"
)

func initTestParser(t *testing.T, p *Parser) {
	t.Helper()
	if err := p.initial(80, 24); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.TerminalParser.Close() })
}

func TestParserWarningConfirmation(t *testing.T) {
	for _, tt := range []struct {
		name   string
		typed  string
		data   string
		answer string
	}{
		{"cr", "read answer", "\r", "y"},
		{"lf", "read answer", "\n", "y"},
		{"lf_tail", "read ", "answer\n", "y"},
		{"crlf", "read answer", "\r\n", "y"},
		{"command_tail", "read ", "answer\r", "y"},
		{"uppercase", "read answer", "\r", "Y"},
		{"reject", "read answer", "\r", "n"},
		{"uppercase_reject", "read answer", "\r", "N"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := &Parser{
				userOutputChan: make(chan []byte, 1),
				srvOutputChan:  make(chan []byte, 2),
				zmodemParser:   zmodem.New(),
				platform:       &model.Platform{Name: "Linux"},
				cmdFilterACLs: model.CommandACLs{{
					Action:        model.ActionNotifyAndWarn,
					CommandGroups: []model.CommandFilterItem{{RePattern: "^read answer$"}},
				}},
			}
			initTestParser(t, p)
			p.TerminalParser.Feed([]byte("$ "))
			p.ParseUserInput([]byte(tt.typed))
			p.TerminalParser.Feed([]byte(tt.typed))
			if got := p.ParseUserInput([]byte(tt.data)); len(got) != 0 || !p.confirmStatus.InQuery() {
				t.Fatalf("command was not held for confirmation: %q", got)
			}
			if len(p.userOutputChan) != 0 {
				t.Fatal("command was forwarded before confirmation")
			}
			wantReturn, wantRemote := "", tt.data
			if tt.answer == "n" || tt.answer == "N" {
				wantReturn, wantRemote = "\x05\x15\r", ""
			}
			// A single key must complete confirmation without another Enter.
			if got := p.ParseUserInput([]byte(tt.answer)); string(got) != wantReturn {
				t.Fatalf("returned input = %q, want %q", got, wantReturn)
			}
			select {
			case got := <-p.userOutputChan:
				if string(got) != wantRemote {
					t.Fatalf("remote input = %q, want %q", got, wantRemote)
				}
			default:
				if wantRemote != "" {
					t.Fatalf("no remote input, want %q", wantRemote)
				}
			}
			if p.confirmStatus.InQuery() {
				t.Fatal("confirmation is still pending")
			}
			if wantRemote == "" && (p.command != "" || p.currentCmdFilterRule.Acl != nil || p.currentCmdRiskLevel != model.NormalLevel) {
				t.Fatal("rejected command was not cleared")
			}
		})
	}
}

func TestSSHShellACLAtEnter(t *testing.T) {
	p := &Parser{
		protocolType: model.ProtocolSSH,
		platform:     &model.Platform{Name: "Linux", Category: model.LabelValue{Value: "host"}, Type: model.LabelValue{Value: "linux"}},
		cmdFilterACLs: model.CommandACLs{{ID: "deny", Action: model.ActionReject, CommandGroups: []model.CommandFilterItem{
			{ID: "change-password", Type: "command", Content: "passwd", RePattern: `\bpasswd\b`},
		}}},
		userOutputChan: make(chan []byte, 1),
		srvOutputChan:  make(chan []byte, 1),
		zmodemParser:   zmodem.New(),
	}
	initTestParser(t, p)
	for _, command := range []string{"cat /etc/passwd", "sudo passwd"} {
		p.TerminalParser.Feed([]byte("\r\n$ "))
		p.ParseUserInput([]byte(command))
		p.TerminalParser.Feed([]byte(command))
		got := p.ParseUserInput([]byte("\r"))
		if command == "cat /etc/passwd" && string(got) != "\r" {
			t.Fatalf("read command was held: %q", got)
		}
		if command == "sudo passwd" && (len(got) != 0 || len(p.userOutputChan) != 1) {
			t.Fatalf("passwd command was not interrupted: %q", got)
		}
	}
	if len(p.cmdRecordChan) != 2 {
		t.Fatalf("expected read and reject audit records, got %d", len(p.cmdRecordChan))
	}
	<-p.cmdRecordChan
	if audit := <-p.cmdRecordChan; audit.Command != "sudo passwd" || audit.RiskLevel != model.RejectLevel ||
		audit.CmdFilterACLId != "deny" || audit.CmdGroupId != "change-password" {
		t.Fatalf("unexpected rejection record: %+v", audit)
	}
}

func TestParserReviewHoldsEntirePaste(t *testing.T) {
	p := &Parser{
		protocolType: model.ProtocolSSH,
		platform:     &model.Platform{Category: model.LabelValue{Value: "host"}, Type: model.LabelValue{Value: "linux"}},
		cmdFilterACLs: model.CommandACLs{{Action: model.ActionReview, CommandGroups: []model.CommandFilterItem{
			{Type: "command", Content: "id"},
		}}},
		userOutputChan: make(chan []byte, 1),
		srvOutputChan:  make(chan []byte, 2),
		zmodemParser:   zmodem.New(),
	}
	initTestParser(t, p)
	p.ParseServerOutput([]byte("$ "))
	const paste = "echo ok\rid\recho pending"
	if got := p.ParseUserInput([]byte(paste)); len(got) != 0 || !p.confirmStatus.InQuery() ||
		p.confirmStatus.Cmd != paste || p.confirmStatus.data != paste {
		t.Fatal("review did not hold the entire submission")
	}
	p.ParseUserInput([]byte("n"))
	if len(p.userOutputChan) != 0 || p.TerminalParser.InputBuf.Len() != 0 || len(p.TerminalParser.commands) != 0 {
		t.Fatal("canceled paste was forwarded or retained")
	}
}

func newTestTerminalParser(t *testing.T) *TerminalParser {
	t.Helper()
	vt, err := terminalparser.New(terminalparser.WithSize(80, 24), terminalparser.WithMaxScrollback(0))
	if err != nil {
		t.Fatal(err)
	}
	tp := &TerminalParser{IsEnter: DefaultEnterKeyPressHandler, Terminal: vt, width: 80, height: 24}
	t.Cleanup(func() { _ = tp.Close() })
	return tp
}

// typeEchoed types a command key by key and lets the server echo it back.
func typeEchoed(tp *TerminalParser, cmd string) {
	for _, c := range []byte(cmd) {
		tp.WriteInput([]byte{c})
		tp.Feed([]byte{c})
	}
	tp.WriteInput([]byte("\r"))
}

func TestTerminalPasswordInput(t *testing.T) {
	for _, tc := range []struct {
		input []string
		want  string
	}{
		{[]string{":", "secret", "\r"}, ""},
		{[]string{"sec", "ret\r"}, ""},
		{[]string{"secret\r"}, ""},
		{[]string{"secret\rwhoami\r"}, "whoami"},
		{[]string{"secret\r\nls\rpwd\r"}, "ls\rpwd"},
	} {
		tp := newTestTerminalParser(t)
		tp.Feed([]byte("$ "))
		typeEchoed(tp, "sudo id")
		tp.Feed([]byte("\r\n[sudo] password for user: "))
		var cmd string
		for _, chunk := range tc.input {
			cmd, _ = tp.WriteInput([]byte(chunk))
		}
		if cmd != tc.want || strings.Contains(strings.Join(tp.commands, ""), "secret") {
			t.Fatalf("unexpected command after password prompt (%d bytes)", len(cmd))
		}
	}
}

func TestSubmissionDelimiters(t *testing.T) {
	p := &Parser{protocolType: model.ProtocolSSH, platform: &model.Platform{
		Category: model.LabelValue{Value: "host"}, Type: model.LabelValue{Value: "unix"},
	}, zmodemParser: zmodem.New()}
	initTestParser(t, p)
	if !p.isEnterKeyPress([]byte("\n")) {
		t.Fatal("standalone LF did not submit the shell command")
	}
	p.ParseServerOutput([]byte("$ "))
	p.ParseUserInput([]byte("pwd\r"))
	p.ParseUserInput([]byte("\n"))
	if p.command != "pwd" || len(p.cmdRecordChan) > 0 {
		t.Fatal("split CRLF submitted the command twice")
	}
	p.protocolType = srvconn.ProtocolMySQL
	if !p.isEnterKeyPress([]byte("SELECT 1;\nSELECT 2;")) || p.isEnterKeyPress([]byte("SELECT\n1")) {
		t.Fatal("unexpected usql paste boundary")
	}
}

func TestParserFlushesPasteBeforeClose(t *testing.T) {
	p := &Parser{zmodemParser: zmodem.New(), platform: &model.Platform{Name: "Linux"}}
	initTestParser(t, p)
	user := make(chan *exchange.RoomMessage)
	server := make(chan []byte)
	toServer, toUser := p.ParseStream(user, server)
	defer p.Close()
	server <- []byte("$ ")
	<-toUser
	user <- &exchange.RoomMessage{Event: exchange.DataEvent, Body: []byte("echo one\necho two\n")}
	<-toServer
	server <- []byte("echo one\r\none\r\n$ echo two\r\ntwo\r\n$ ")
	<-toUser
	close(server)
	results := make(map[string]string)
	for record := range p.CommandRecordChan() {
		results[record.Command] = strings.TrimSpace(record.Output)
	}
	if results["echo one"] != "one" || results["echo two"] != "two" {
		t.Fatalf("missing paste output: %v", results)
	}
	if _, err := p.TerminalParser.Terminal.CursorRow(); err != terminalparser.ErrClosed {
		t.Fatalf("terminal still open after parser shutdown: %v", err)
	}
}
