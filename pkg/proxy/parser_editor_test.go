package proxy

import (
	"testing"

	"github.com/jumpserver-dev/sdk-go/model"
	"github.com/jumpserver/koko/pkg/zmodem"
)

const editorTestPrompt = "[root@db01 ~]# "

func newEditorTestParser(t *testing.T) *Parser {
	t.Helper()
	acls := model.CommandACLs{
		{ID: "allow", Action: model.ActionAccept, Priority: 1, IsActive: true,
			CommandGroups: []model.CommandFilterItem{{ID: "allow", Type: "regex", RePattern: `^(less|vim|tmux)\b`}}},
		{ID: "deny", Action: model.ActionReject, Priority: 100, IsActive: true,
			CommandGroups: []model.CommandFilterItem{{ID: "deny", Type: "regex", RePattern: `.+`}}},
	}
	p := &Parser{
		id:            "editor-test",
		protocolType:  model.ProtocolSSH,
		cmdFilterACLs: acls,
		zmodemParser:  zmodem.New(),
		i18nLang:      "en",
		platform:      &model.Platform{Name: "Linux", BaseOs: "linux"},
	}
	p.initial(80, 24)
	p.userOutputChan = make(chan []byte, 1024)
	p.srvOutputChan = make(chan []byte, 1024)
	p.ParseServerOutput([]byte(editorTestPrompt))
	return p
}

// enterLine types line key by key (echoed by the server) and presses Enter.
// It reports whether the Enter key was blocked by the command filter.
func enterLine(p *Parser, line string) bool {
	for _, r := range line {
		p.ParseUserInput([]byte(string(r)))
		p.ParseServerOutput([]byte(string(r)))
	}
	blocked := p.ParseUserInput([]byte("\r")) == nil
	for len(p.srvOutputChan) > 0 {
		<-p.srvOutputChan
	}
	for len(p.userOutputChan) > 0 {
		<-p.userOutputChan
	}
	return blocked
}

func TestParserSkipsCommandFilterInsideEditors(t *testing.T) {
	cases := []struct {
		name    string
		command string
		enter   string
		screen  string
		quit    string
		exit    string
	}{
		{
			name:    "less",
			command: "less /etc/services",
			enter:   "\r\n\x1b[?1049h\x1b[24;1H\x1b[?1h\x1b=\r",
			screen:  "ftp 21/tcp\r\nssh 22/tcp\r\n\x1b[7m/etc/services\x1b[27m\x1b[K",
			quit:    "q",
			exit:    "\r\x1b[K\x1b[?1l\x1b>\x1b[?1049l\r\n" + editorTestPrompt,
		},
		{
			// vim without vimrc (e.g. vim-minimal) never emits the ESC[2;1 mark.
			name:    "vim without vimrc",
			command: "vim -u NONE /etc/services",
			enter:   "\r\n\x1b[?1049h\x1b[>4;2m\x1b[?1h\x1b=\x1b[?2004h\x1b[1;24r\x1b[22;2t\x1b[22;1t",
			screen:  "\x1b[H\x1b[2Jftp 21/tcp\r\nssh 22/tcp\r\n\x1b[24;1H\"/etc/services\" [readonly] 2L, 22B",
			quit:    "",
			exit:    "\x1b[?2004l\x1b[?1l\x1b>\x1b[?1049l\x1b[23;0;0t\r\n" + editorTestPrompt,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newEditorTestParser(t)
			if enterLine(p, tc.command) {
				t.Fatalf("%q should be allowed", tc.command)
			}
			p.ParseServerOutput([]byte(tc.enter))
			p.ParseServerOutput([]byte(tc.screen))
			if !p.inVimState {
				t.Fatalf("%q should suspend command parsing", tc.command)
			}
			if enterLine(p, "/tcp") {
				t.Fatal("search inside the editor must not be checked as a command")
			}
			if tc.quit != "" {
				p.ParseUserInput([]byte(tc.quit))
			} else if enterLine(p, ":q") {
				t.Fatal(":q inside the editor must not be checked as a command")
			}
			p.ParseServerOutput([]byte(tc.exit))
			if p.inVimState || p.isEditMode {
				t.Fatal("leaving the alternate screen should resume command parsing")
			}
			if !enterLine(p, "rm -rf /tmp/x") {
				t.Fatal("commands after leaving the editor must be filtered again")
			}
		})
	}
}

func TestParserEditModeMarksSplitAcrossReads(t *testing.T) {
	const (
		enter  = "\r\n\x1b[?1049h\x1b[24;1H\x1b[?1h\x1b=\r"
		exit   = "\r\x1b[K\x1b[?1l\x1b>\x1b[?1049l\r\n" + editorTestPrompt
		markAt = len("\r\x1b[K\x1b[?1l\x1b>")
	)
	openLess := func(t *testing.T, chunks ...string) *Parser {
		p := newEditorTestParser(t)
		if enterLine(p, "less /etc/services") {
			t.Fatal("less should be allowed")
		}
		for _, chunk := range chunks {
			p.ParseServerOutput([]byte(chunk))
		}
		p.ParseServerOutput([]byte("ftp 21/tcp\r\n:"))
		if enterLine(p, "/tcp") {
			t.Fatal("search inside less must not be checked as a command")
		}
		p.ParseUserInput([]byte("q"))
		return p
	}
	assertFilteredAgain := func(t *testing.T, p *Parser) {
		t.Helper()
		if !p.IsNeedParse() {
			t.Fatal("leaving the alternate screen should resume command parsing")
		}
		if !enterLine(p, "rm -rf /tmp/x") {
			t.Fatal("commands after leaving less must be filtered again")
		}
	}

	for cut := markAt + 1; cut < markAt+len("\x1b[?1049l"); cut++ {
		p := openLess(t, enter)
		p.ParseServerOutput([]byte(exit[:cut]))
		p.ParseServerOutput([]byte(exit[cut:]))
		assertFilteredAgain(t, p)
	}

	var enterBytes []string
	for i := range enter {
		enterBytes = append(enterBytes, enter[i:i+1])
	}
	p := openLess(t, enterBytes...)
	for i := range exit {
		p.ParseServerOutput([]byte(exit[i : i+1]))
	}
	assertFilteredAgain(t, p)
}

func TestParserEditModeSwitchesInOrder(t *testing.T) {
	p := newEditorTestParser(t)
	if enterLine(p, "vim /etc/hosts") {
		t.Fatal("vim should be allowed")
	}
	p.ParseServerOutput([]byte("\r\n\x1b[?1049h\x1b[H\x1b[2J~"))
	// vim leaves and re-enters the alternate screen around ":!cmd".
	p.ParseServerOutput([]byte("\x1b[?1049l\r\nPress ENTER\x1b[?1049h\x1b[H\x1b[2J~"))
	if !p.inVimState {
		t.Fatal("re-entering vim in the same read should keep command parsing suspended")
	}
	p.ParseServerOutput([]byte("\x1b[?1049l\x1b[?1049h~\x1b[?1049l\r\n" + editorTestPrompt))
	if !p.IsNeedParse() {
		t.Fatal("the last switch in a read decides the state")
	}
}

func TestParserKeepsCommandFilterInsideTmux(t *testing.T) {
	p := newEditorTestParser(t)
	if enterLine(p, "tmux") {
		t.Fatal("tmux should be allowed")
	}
	p.ParseServerOutput([]byte("\r\n\x1b[?1049h\x1b[H\x1b[2J" + editorTestPrompt))
	if p.inVimState || !p.isScreenMode {
		t.Fatal("tmux should stay in parsed screen mode")
	}
	if !enterLine(p, "rm -rf /tmp/x") {
		t.Fatal("commands inside tmux must still be filtered")
	}
}

func TestTerminalCommandName(t *testing.T) {
	cases := map[string]string{
		"less /etc/services":          "less",
		"/usr/bin/vim a.txt":          "vim",
		"sudo vi /etc/hosts":          "vi",
		"LESS=-R less a.log":          "less",
		"env TERM=xterm sudo top":     "top",
		"'vim' a.txt":                 "vim",
		"cat a.log | less":            "cat",
		"":                            "",
		"tmux new -s work":            "tmux",
		"exec screen -r":              "screen",
		"command nano /etc/resolv.cf": "nano",
	}
	for command, want := range cases {
		if got := terminalCommandName(command); got != want {
			t.Errorf("terminalCommandName(%q) = %q, want %q", command, got, want)
		}
	}
}
