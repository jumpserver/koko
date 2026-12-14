package proxy

import (
	"bytes"
	"strings"
	"testing"

	"github.com/LeeEirc/terminalparser"
	"github.com/jumpserver/koko/pkg/zmodem"
)

func TestTerminalParserEdits(t *testing.T) {
	tp := newTestTerminalParser(t)
	tp.Feed([]byte("$ "))
	tp.WriteInput([]byte("echo x\x7f你"))
	tp.Feed([]byte("echo x\x08\x1b[K你"))
	if cmd, ok := tp.WriteInput([]byte("\r")); !ok || cmd != "echo 你" {
		t.Fatalf("edited command = %q", cmd)
	}
}

func TestTerminalParserWrappedInput(t *testing.T) {
	const prompt = "user@host:~$ "
	const command = "echo 1234567890"
	for _, tc := range []struct{ name, input, echo string }{
		{"history", "\x1b[A", command},
		{"edit", "echo 123456789x\x7f0", "echo 123456789x\x08\x1b[K0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tp := newTestTerminalParser(t)
			if err := tp.Resize(10, 5); err != nil {
				t.Fatal(err)
			}
			tp.Feed([]byte(prompt))
			tp.WriteInput([]byte(tc.input))
			tp.Feed([]byte(tc.echo))
			if cmd, ok := tp.WriteInput([]byte("\r")); !ok || cmd != command {
				t.Fatalf("wrapped command = %q, want %q", cmd, command)
			}
		})
	}
}

func TestTerminalParserResize(t *testing.T) {
	tp := newTestTerminalParser(t)
	if err := tp.Resize(10, 3); err != nil {
		t.Fatal(err)
	}
	if err := tp.Resize(0, 3); err != terminalparser.ErrInvalidSize {
		t.Fatalf("invalid resize error = %v", err)
	}
	const line = "echo 1234567890"
	tp.Feed([]byte("$ "))
	tp.WriteInput([]byte(line))
	tp.Feed([]byte(line))
	if row := tp.GetCursorRow(); row != "4567890" {
		t.Fatalf("wrapped row = %q", row)
	}
	if cmd, _ := tp.WriteInput([]byte("\r")); cmd != line {
		t.Fatalf("wrapped command = %q", cmd)
	}
	tp.Feed([]byte("\r\n123456789012345"))
	if output := tp.TryOutput(); output != "1234567890\n12345\n" {
		t.Fatalf("output after resize = %q", output)
	}
}

func TestTerminalParserPastedCommands(t *testing.T) {
	tp := newTestTerminalParser(t)
	tp.Feed([]byte("user@host$ "))
	var records []string
	tp.EmitCommands = func(cmd, output string) {
		records = append(records, cmd+"="+strings.TrimSpace(output))
	}
	if got, _ := tp.WriteInput([]byte("echo one\recho two\r")); got != "echo one\recho two" {
		t.Fatalf("pasted command for ACL = %q", got)
	}
	tp.Feed([]byte("echo one\r\none\r\nuser@host$ echo two\r\ntwo\r\nuser@host$ "))
	tp.TryMultipleCommands()
	if got := strings.Join(records, ","); got != "echo two=two,echo one=one" {
		t.Fatalf("records = %q", got)
	}
	if tp.srvOutputBuf.Len() != 0 {
		t.Fatal("retained output after recording the paste")
	}
}

func TestTerminalParserAlternateScreen(t *testing.T) {
	for _, tc := range []struct {
		command string
		parse   bool
	}{
		{"tmux attach", true},
		{"sudo /usr/bin/vim notes.txt", false},
	} {
		t.Run(tc.command, func(t *testing.T) {
			tp := newTestTerminalParser(t)
			tp.SetState(OutputState)
			p := Parser{TerminalParser: tp, zmodemParser: zmodem.New(), command: tc.command}
			p.ParseServerOutput([]byte("\x1b[?104"))
			frame := []byte("9h\x1b[Heditor line\x1b[4;1Hstatus\x1b[1;12H")
			if got := p.ParseServerOutput(frame); !bytes.Equal(got, frame) || tp.GetCursorRow() != "editor line" {
				t.Fatal("alternate screen did not preserve the frame and track the cursor")
			}
			if p.IsNeedParse() != tc.parse || bytes.Contains(tp.srvOutputBuf.Bytes(), []byte("editor line")) != tc.parse {
				t.Fatalf("parsing = %t, output size = %d", p.IsNeedParse(), tp.srvOutputBuf.Len())
			}
			if !tc.parse {
				p.ParseUserInput([]byte("dd:w"))
				if tp.InputBuf.Len() != 0 {
					t.Fatal("editor keystrokes entered the command buffer")
				}
			}
			p.ParseServerOutput([]byte("\x1b[?1049l"))
			if !p.IsNeedParse() {
				t.Fatal("command parsing did not resume")
			}
		})
	}
}

func TestTerminalParserSplitZmodemFrame(t *testing.T) {
	tp := newTestTerminalParser(t)
	p := Parser{TerminalParser: tp, zmodemParser: zmodem.New()}
	defer p.zmodemParser.Cleanup()
	for _, part := range []string{"visible**", "\x18B00000000000000\r", "\npayload"} {
		if got := p.ParseServerOutput([]byte(part)); string(got) != part || tp.GetCursorRow() != "visible" {
			t.Fatal("ZMODEM bytes should be forwarded without reaching the terminal parser")
		}
	}
	if p.zmodemParser.Status() != zmodem.ZParserStatusSend {
		t.Fatal("did not recognize the split ZMODEM header")
	}
}

func TestTerminalParserSplitPaste(t *testing.T) {
	tp := newTestTerminalParser(t)
	tp.Feed([]byte("user@host$ "))
	tp.WriteInput([]byte("echo one\recho tw"))
	tp.Feed([]byte("echo one\r\none\r\nuser@host$ echo tw"))
	if cmd, _ := tp.WriteInput([]byte("o\r")); cmd != "echo two" {
		t.Fatalf("continued command = %q", cmd)
	}
}

func TestTerminalParserSplitOutput(t *testing.T) {
	tp := newTestTerminalParser(t)
	var output string
	tp.EmitCommands = func(_, out string) { output = out }
	tp.Feed([]byte("$ "))
	typeEchoed(tp, "echo result")
	tp.Feed([]byte("\r\n"))
	tp.Feed([]byte("result\r\n$ "))
	if output != "result\n" {
		t.Fatalf("command output = %q", output)
	}
}

func TestIsPasswordPrompt(t *testing.T) {
	for _, prompt := range []string{"password:", "[sudo] password for eric:", "Password for 'https://user@host':"} {
		if !IsPasswordPrompt(prompt) {
			t.Error(prompt)
		}
	}
}
