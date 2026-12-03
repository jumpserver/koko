package proxy

import (
	"strings"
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

func newTestTerminalParser(t *testing.T) *TerminalParser {
	t.Helper()
	vt, err := terminalparser.New(terminalparser.WithSize(80, 24), terminalparser.WithMaxScrollback(0))
	if err != nil {
		t.Fatal(err)
	}
	tp := &TerminalParser{IsEnter: DefaultEnterKeyPressHandler, Terminal: vt, width: 80, height: 24}
	t.Cleanup(func() { tp.Close() })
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

func TestPasswordInputIsIgnored(t *testing.T) {
	// The terminal can deliver the same keystrokes in different chunks.
	chunkings := map[string]func(pw string) []string{
		"per_key":          func(pw string) []string { return append(strings.Split(pw, ""), "\r") },
		"keys_then_enter":  func(pw string) []string { return []string{pw, "\r"} },
		"single_chunk":     func(pw string) []string { return []string{pw + "\r"} },
		"split_with_enter": func(pw string) []string { return []string{pw[:2], pw[2:] + "\r"} },
	}
	for _, tt := range []struct{ name, prompt, password string }{
		{"sudo", "[sudo] password for user: ", "secret"},
		{"sudo_leading_colon", "[sudo] password for user: ", ":secret"},
		{"password_leading_colon", "Password: ", ":secret"},
	} {
		for name, chunk := range chunkings {
			t.Run(tt.name+"/"+name, func(t *testing.T) {
				tp := newTestTerminalParser(t)
				tp.Feed([]byte("$ "))
				typeEchoed(tp, "sudo -i")
				tp.Feed([]byte("\r\n" + tt.prompt))
				// A password is not echoed back by the server.
				for _, c := range chunk(tt.password) {
					if cmd, _ := tp.WriteInput([]byte(c)); cmd != "" {
						t.Fatalf("password input was recorded as a command (%d bytes)", len(cmd))
					}
				}
			})
		}
	}
}

func TestPastedCommandIsRecorded(t *testing.T) {
	for _, tt := range []struct{ name, chunk, want string }{
		{"single_line", "ls -l\r", "ls -l"},
		{"single_key_and_enter", "l\r", "l"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tp := newTestTerminalParser(t)
			tp.Feed([]byte("$ "))
			typeEchoed(tp, "echo hi")
			tp.Feed([]byte("\r\nhi\r\n$ "))
			// Pasted text reaches the parser before the server echoes it.
			if cmd, _ := tp.WriteInput([]byte(tt.chunk)); cmd != tt.want {
				t.Fatalf("command = %q, want %q", cmd, tt.want)
			}
		})
	}
}
