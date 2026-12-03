package proxy

import (
	"testing"

	"github.com/LeeEirc/terminalparser"
	"github.com/jumpserver-dev/sdk-go/model"
	"github.com/jumpserver/koko/pkg/zmodem"
)

func TestParserWarningConfirmation(t *testing.T) {
	for _, tt := range []struct {
		name   string
		typed  string
		data   string
		answer string
	}{
		{"cr", "read answer", "\r", "y"},
		{"lf", "read answer", "\n", "y"},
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
			if err := p.initial(80, 24); err != nil {
				t.Fatal(err)
			}
			defer p.TerminalParser.Close()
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
			if wantRemote == "" && p.command != "" {
				t.Fatal("rejected command was not cleared")
			}
		})
	}
}

func TestSSHShellACLAtEnter(t *testing.T) {
	p := &Parser{
		protocolType:   model.ProtocolSSH,
		platform:       &model.Platform{Name: "Linux", Category: model.LabelValue{Value: "host"}, Type: model.LabelValue{Value: "linux"}},
		cmdFilterACLs:  model.CommandACLs{{Action: model.ActionReject, CommandGroups: []model.CommandFilterItem{{Type: "command", Content: "passwd", RePattern: `\bpasswd\b`}}}},
		userOutputChan: make(chan []byte, 1),
		srvOutputChan:  make(chan []byte, 1),
		zmodemParser:   zmodem.New(),
	}
	if err := p.initial(80, 24); err != nil {
		t.Fatal(err)
	}
	defer p.TerminalParser.Close()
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
}

func TestPasswordInputIsIgnored(t *testing.T) {
	for _, tt := range []struct{ name, prompt, password string }{
		{"sudo", "[sudo] password for user: ", "secret"},
		{"sudo_leading_colon", "[sudo] password for user: ", ":secret"},
		{"password_leading_colon", "Password: ", ":secret"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vt, err := terminalparser.New(terminalparser.WithSize(80, 24), terminalparser.WithMaxScrollback(0))
			if err != nil {
				t.Fatal(err)
			}
			tp := &TerminalParser{IsEnter: DefaultEnterKeyPressHandler, Terminal: vt, width: 80, height: 24}
			defer tp.Close()
			tp.Feed([]byte("$ "))
			for _, c := range []byte("sudo -i") {
				tp.WriteInput([]byte{c})
				tp.Feed([]byte{c})
			}
			tp.WriteInput([]byte("\r"))
			tp.Feed([]byte("\r\n" + tt.prompt))
			// A password is not echoed back by the server.
			for _, c := range []byte(tt.password) {
				tp.WriteInput([]byte{c})
			}
			if cmd, _ := tp.WriteInput([]byte("\r")); cmd != "" {
				t.Fatalf("password input was recorded as a command (%d bytes)", len(cmd))
			}
		})
	}
}
