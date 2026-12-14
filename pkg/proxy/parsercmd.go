package proxy

import (
	"bytes"
	"os"
	"regexp"
	"strings"
	"sync"
	"unicode"

	"github.com/LeeEirc/terminalparser"
	"github.com/jumpserver/koko/pkg/logger"
)

var terminalDebug = os.Getenv("TERMINALPARSER") != ""

func DefaultEnterKeyPressHandler(p []byte) bool {
	return bytes.ContainsRune(p, '\r')
}

const maxBufSize = 1024 * 100

const (
	InputPreState = iota + 1
	InputState
	InVimState
	OutputState
)

type TerminalParser struct {
	InputBuf bytes.Buffer
	Ps1sStr  string
	Terminal *terminalparser.TerminalVT
	state    int
	once     sync.Once
	mux      sync.Mutex

	IsEnter func(p []byte) bool
	cmd     string

	commands []string

	EmitCommands func(cmd, out string)

	srvOutputBuf bytes.Buffer
	width        uint16
	height       uint16
}

func (s *TerminalParser) SetState(state int) {
	s.state = state
}

func (s *TerminalParser) resetCommand() {
	s.mux.Lock()
	defer s.mux.Unlock()
	s.cmd = ""
	s.commands = nil
	s.resetInput()
}

func (s *TerminalParser) GetCursorRow() string {
	row, err := s.Terminal.CursorRow()
	if err != nil {
		return ""
	}
	return row
}

func (s *TerminalParser) cursorLogicalLine() string {
	line, err := s.Terminal.CursorLogicalLine()
	if err != nil {
		return s.GetCursorRow()
	}
	return line
}

func (s *TerminalParser) feed(p []byte) {
	if _, err := s.Terminal.Write(p); err != nil {
		logger.Warnf("Terminal parser feed failed: %s", err)
	}
	if terminalDebug {
		logger.Debugf("Terminal parser fed %d bytes in state %d", len(p), s.state)
	}
}

func (s *TerminalParser) Feed(p []byte) {
	s.mux.Lock()
	defer s.mux.Unlock()

	s.feed(p)
	s.processOutput(p)
}

// FeedScreen only updates VT state. It is used by full-screen editors so
// alternate-screen transitions remain observable without parsing keystrokes
// or recording editor repaint data as command output.
func (s *TerminalParser) FeedScreen(p []byte) {
	s.mux.Lock()
	defer s.mux.Unlock()
	s.feed(p)
}

// ProcessOutput parses command completion after the same bytes have already
// been applied through FeedScreen.
func (s *TerminalParser) ProcessOutput(p []byte) {
	s.mux.Lock()
	defer s.mux.Unlock()
	s.processOutput(p)
}

func (s *TerminalParser) processOutput(p []byte) {
	if s.state != OutputState {
		return
	}
	// Keep a bounded copy for the one-shot parse, even when a large chunk
	// crosses the limit. The live terminal has already consumed the full frame.
	s.srvOutputBuf.Write(p[:min(len(p), maxBufSize-s.srvOutputBuf.Len())])
	if s.cmd == "" || s.EmitCommands == nil {
		// Pasted commands are settled together when the next input arrives.
		return
	}
	prefix := s.promptPrefix()
	if s.srvOutputBuf.Len() == maxBufSize || (prefix != "" && strings.HasPrefix(s.cursorLogicalLine(), prefix)) {
		s.EmitCommands(s.cmd, s.trySrvOutput())
		s.cmd = ""
	}
}

// The terminal trims trailing spaces, so even a single "$" can be the prompt.
func (s *TerminalParser) promptPrefix() string {
	return s.Ps1sStr[:(len(s.Ps1sStr)+1)/2]
}

func (s *TerminalParser) IsScreenAlternate() bool {
	s.mux.Lock()
	defer s.mux.Unlock()
	alternate, err := s.Terminal.IsScreenAlternate()
	return err == nil && alternate
}

func (s *TerminalParser) Resize(width, height int) error {
	if !validTerminalSize(width, height) {
		return terminalparser.ErrInvalidSize
	}
	s.mux.Lock()
	defer s.mux.Unlock()
	if err := s.Terminal.Resize(uint16(width), uint16(height), 0, 0); err != nil {
		return err
	}
	s.width = uint16(width)
	s.height = uint16(height)
	return nil
}

func (s *TerminalParser) Close() error {
	return s.Terminal.Close()
}

func (s *TerminalParser) parseSrvOutputRows() []string {
	output := s.srvOutputBuf.Bytes()
	if len(output) == 0 {
		return nil
	}
	output = tmuxBar2Regx.ReplaceAll(output, nil)
	options := []terminalparser.Option{terminalparser.WithMaxScrollback(500)}
	if s.width > 0 && s.height > 0 {
		options = append(options, terminalparser.WithSize(s.width, s.height))
	}
	outputs, err := terminalparser.Parse(output, options...)
	if err != nil {
		logger.Warnf("Terminal output parse failed: %s", err)
	}
	return outputs
}

func (s *TerminalParser) resetSrvOutput() {
	s.srvOutputBuf.Reset()
	if s.srvOutputBuf.Cap() > maxBufSize {
		s.srvOutputBuf = bytes.Buffer{}
	}
}

func (s *TerminalParser) trySrvOutput() string {
	outputs := s.parseSrvOutputRows()
	var str strings.Builder
	ps1 := strings.TrimSpace(s.Ps1sStr)
	for _, o := range outputs {
		o = strings.TrimSpace(o)
		o = strings.ReplaceAll(o, ps1, "")
		if len(o) > 0 && str.Len() < maxBufSize {
			str.WriteString(o)
			str.WriteString("\n")
		}
	}
	s.resetSrvOutput()
	return str.String()
}

func (s *TerminalParser) TryOutput() string {
	s.mux.Lock()
	defer s.mux.Unlock()
	s.cmd = ""
	return s.trySrvOutput()
}

func IsPrintable(s string) bool {
	for _, r := range s {
		switch r {
		case '\t', '\n', '\r':
			continue
		default:
		}
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

func (s *TerminalParser) WriteInput(chars []byte) (string, bool) {
	if len(chars) == 0 {
		return "", false
	}
	s.mux.Lock()
	defer s.mux.Unlock()

	s.once.Do(func() {
		s.state = InputState
		s.Ps1sStr = s.GetPs1()
	})

	// 复制粘贴多行命令执行
	s.tryMultipleCommands()

	isEnterFunc := DefaultEnterKeyPressHandler
	if s.IsEnter != nil {
		isEnterFunc = s.IsEnter
	}

	isEnter := isEnterFunc(chars)
	// Nothing typed has been echoed yet, so the cursor line is the prompt.
	// A chunk that is only the Enter key may instead confirm a command that
	// is already on the editing line (for example bash histverify), so keep
	// the previous prompt for it.
	if s.state == OutputState && (!isEnter || len(bytes.Trim(chars, "\r\n")) != 0) {
		s.state = InputState
		// A previous paste may have left an unfinished line on the screen.
		s.Ps1sStr = s.GetPs1()
	}
	s.InputBuf.Write(chars)
	if !isEnter {
		return "", false
	}

	input := s.InputBuf.String()
	s.state = OutputState
	cmd := s.TryLastRowInput()
	echoed := cmd != ""
	// Without echo at a password prompt, only the lines after the first
	// terminator in a paste may be commands. Never log the raw input.
	if !echoed && IsPasswordPrompt(s.Ps1sStr) {
		end := strings.IndexAny(input, "\r\n")
		if end < 0 {
			return "", true
		}
		input = strings.TrimLeft(input[end+1:], "\r\n")
		cmd = strings.TrimSpace(input)
	} else {
		// Printable input can fill in delayed echo or text scrolled off screen.
		// For edits and history navigation use the terminal's logical line.
		typed := strings.TrimSpace(input)
		if IsPrintable(typed) && (strings.Contains(typed, cmd[len(cmd)/2:]) || strings.ContainsAny(typed, "\r\n")) {
			cmd = typed
		} else if cmd == "" && len(chars) > 1 {
			cmd = strings.TrimSpace(string(chars))
		}
	}
	// A paste may reach us before its echo. In that case the next prompt
	// prefix could still be the echoed command rather than its completion.
	s.cmd = ""
	if strings.ContainsRune(cmd, '\r') || (strings.ContainsRune(cmd, '\n') && isEnterFunc(charLF)) {
		// Keep the trailing separator so the last submitted command is
		// distinguishable from an unfinished line at the end of a paste.
		lines := strings.ReplaceAll(strings.ReplaceAll(input, "\r\n", "\n"), "\r", "\n")
		s.commands = strings.Split(lines, "\n")
		s.InputBuf.WriteString(s.commands[len(s.commands)-1])
	} else if echoed {
		s.cmd = cmd
	}
	return cmd, true
}

func (s *TerminalParser) TryLastRowInput() string {
	cmd := strings.TrimPrefix(s.cursorLogicalLine(), s.Ps1sStr)
	s.resetInput()
	return strings.TrimSpace(cmd)
}

func (s *TerminalParser) resetInput() {
	clear(s.InputBuf.Bytes())
	s.InputBuf.Reset()
	if s.InputBuf.Cap() > maxBufSize {
		s.InputBuf = bytes.Buffer{}
	}
}

func (s *TerminalParser) GetPs1() string {
	return strings.TrimSuffix(s.cursorLogicalLine(), s.InputBuf.String())
}

func (s *TerminalParser) findCommands(rows, cmds []string, startCmd string) {
	// 从最后一行开始往前查询命令
	outputs := make([]string, 0, 10)
	j := len(rows) - 1

	// 去除 startCMd的干扰
	for j >= 0 {
		row := rows[j]
		j--
		if strings.Contains(row, startCmd) {
			break
		}
	}
	halfPs1 := s.promptPrefix()
	for i := len(cmds) - 1; i >= 0; i-- {
		currentCommand := cmds[i]
		if currentCommand == "" {
			continue
		}
		for j >= 0 {
			rowStr := rows[j]
			j--
			// The prompt preceding the first echo may predate the output buffer.
			if j < 0 && rowStr == currentCommand || strings.Contains(rowStr, currentCommand) && strings.Contains(rowStr, halfPs1) {
				// 匹配到 当前的命令，获取下所有的output
				output := reverseString(outputs)
				if s.EmitCommands != nil {
					s.EmitCommands(currentCommand, output)
				}
				outputs = make([]string, 0, 10)
				break
			}
			outputStr := strings.TrimPrefix(rowStr, s.Ps1sStr)
			if outputStr != "" {
				outputs = append(outputs, outputStr)
			}
		}
	}
}

func (s *TerminalParser) tryMultipleCommands() {
	if len(s.commands) >= 1 {
		commands := s.commands

		// 需要从返回的数据里，获取到当前的命令结果
		lastCommand := commands[len(commands)-1]
		startCommand := lastCommand
		if startCommand == "" {
			startCommand = s.Ps1sStr
		} else {
			//排除最后一个未执行的
			commands = commands[:len(commands)-1]
		}
		rows := s.parseSrvOutputRows()
		s.findCommands(rows, commands, startCommand)
		s.resetSrvOutput()
		s.commands = nil
	}
}

func (s *TerminalParser) TryMultipleCommands() {
	s.mux.Lock()
	defer s.mux.Unlock()
	s.tryMultipleCommands()
}

func reverseString(rows []string) string {
	var str strings.Builder

	for i := len(rows) - 1; i >= 0; i-- {
		str.WriteString(rows[i])
		str.Write([]byte{'\r', '\n'})
	}
	return str.String()
}

// filtering for password input scenarios
var passwordPromptRegexps = []*regexp.Regexp{
	regexp.MustCompile(`(?i)password:?$`),                    // 常见的 Password:
	regexp.MustCompile(`(?i)\[sudo]\s*password\s*for\s+.*:`), // [sudo] password for user:
	regexp.MustCompile(`(?i)enter\s+passphrase\s+for\s+.*:`), // SSH/GPG 私钥 passphrase
	regexp.MustCompile(`(?i)passphrase\s+for\s+key\s+.*:`),   // git/ssh key 提示
	regexp.MustCompile(`(?i)password\s+for\s+'.*':?$`),       // git: Password for 'https://user@host':
	regexp.MustCompile(`(?i)请输入密码[:：]?$`),
	regexp.MustCompile(`(?i)mot de passe[:：]?$`),
	regexp.MustCompile(`(?i)contraseña[:：]?$`),
	regexp.MustCompile(`(?i)senha[:：]?$`),
}

func IsPasswordPrompt(ps1 string) bool {
	ps1 = strings.TrimSpace(ps1)
	for _, re := range passwordPromptRegexps {
		if re.MatchString(ps1) {
			return true
		}
	}
	return isLocalizedPasswordPrompt(ps1)
}

var tmuxBar2Regx = regexp.MustCompile(`\[(\d+)]\s+\d+:.+\s+.+\s+.+\s+.+\x1b\(B`)
