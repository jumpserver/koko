package proxy

import (
	"strings"
	"testing"

	"github.com/LeeEirc/terminalparser"
	"github.com/jumpserver/koko/pkg/zmodem"
	"github.com/jumpserver/koko/sdk-go/model"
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

// A command can already be on the editing line when the Enter key arrives,
// for example when bash history verification (histverify) puts the expanded
// command back on the line and waits for the user to confirm it.
func TestPrefilledCommandIsConfirmed(t *testing.T) {
	for _, tt := range []struct{ name, prefilled string }{
		{"short", "pwd"},
		{"with_arguments", "echo hello world"},
		{"ends_with_password", "echo password"},
		{"ends_with_senha", "grep -i senha"},
		{"ends_with_prompt_like_text", "echo Password:"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tp := newTestTerminalParser(t)
			tp.Feed([]byte("$ "))
			typeEchoed(tp, "echo hi")
			tp.Feed([]byte("\r\nhi\r\n$ "))
			tp.Feed([]byte(tt.prefilled))
			if cmd, _ := tp.WriteInput([]byte("\r")); cmd != tt.prefilled {
				t.Fatalf("command = %q, want %q", cmd, tt.prefilled)
			}
		})
	}
}

// After a wrong password the prompt is shown again with the same text.
func TestPasswordRetryIsIgnored(t *testing.T) {
	const prompt = "[sudo] password for user: "
	tp := newTestTerminalParser(t)
	tp.Feed([]byte("$ "))
	typeEchoed(tp, "sudo -i")
	tp.Feed([]byte("\r\n" + prompt))
	for _, pw := range []string{"wrong\r", "secret\r"} {
		if cmd, _ := tp.WriteInput([]byte(pw)); cmd != "" {
			t.Fatalf("password input was recorded as a command (%d bytes)", len(cmd))
		}
		tp.Feed([]byte("\r\nSorry, try again.\r\n" + prompt))
	}
}

// The prompt may change between two redraws (clock, history number). The
// command on the editing line must still be recorded, as it is on dev.
func TestPrefilledCommandWithChangingPrompt(t *testing.T) {
	for _, prefilled := range []string{"echo hi", "echo password", "echo Password:"} {
		tp := newTestTerminalParser(t)
		tp.Feed([]byte("10:00:01 $ "))
		typeEchoed(tp, "true")
		tp.Feed([]byte("\r\n10:00:05 $ " + prefilled))
		if cmd, _ := tp.WriteInput([]byte("\r")); !strings.HasSuffix(cmd, prefilled) {
			t.Fatalf("command = %q, want it to end with %q", cmd, prefilled)
		}
	}
}

// A command pasted right after a password prompt must be recorded with
// the shell prompt, not the password prompt, as its prompt.
func TestPastedCommandAfterPasswordPrompt(t *testing.T) {
	const prompt = "[sudo] password for user: "
	for _, password := range []string{"secret\r", "s", "secret"} {
		for _, shell := range []string{"$ ", "root@host:~# "} {
			tp := newTestTerminalParser(t)
			tp.Feed([]byte("$ "))
			typeEchoed(tp, "sudo id")
			tp.Feed([]byte("\r\n" + prompt))
			if password == "secret\r" {
				if cmd, _ := tp.WriteInput([]byte(password)); cmd != "" {
					t.Fatalf("password input was recorded as a command (%d bytes)", len(cmd))
				}
			} else {
				for _, c := range password {
					if cmd, _ := tp.WriteInput([]byte(string(c))); cmd != "" {
						t.Fatalf("password input was recorded as a command (%d bytes)", len(cmd))
					}
				}
				if cmd, _ := tp.WriteInput([]byte("\r")); cmd != "" {
					t.Fatalf("password input was recorded as a command (%d bytes)", len(cmd))
				}
			}
			tp.Feed([]byte("\r\nuid=0(root)\r\n" + shell))
			if cmd, _ := tp.WriteInput([]byte("whoami\r")); cmd != "whoami" {
				t.Fatalf("command = %q, want %q", cmd, "whoami")
			}
		}
	}
}

// A chunk that holds the password and the next commands must not record the
// password, which is its first line.
func TestPasswordWithNextCommandsInOneChunk(t *testing.T) {
	const prompt = "[sudo] password for user: "
	for _, tc := range []struct{ chunk, want string }{
		{"secret\rwhoami\r", "whoami"},
		{"secret\rls\rpwd\r", "ls\rpwd"},
		{"secret\r\r", ""},
	} {
		tp := newTestTerminalParser(t)
		tp.Feed([]byte("$ "))
		typeEchoed(tp, "sudo id")
		tp.Feed([]byte("\r\n" + prompt))
		cmd, _ := tp.WriteInput([]byte(tc.chunk))
		if strings.Contains(cmd, "secret") {
			t.Fatalf("password input was recorded as a command (%d bytes)", len(cmd))
		}
		if cmd != tc.want {
			t.Fatalf("command = %q, want %q", cmd, tc.want)
		}
	}
}
