package handler

import (
	"io"

	"github.com/gliderlabs/ssh"
	"go.mitchellh.com/libghostty"

	"github.com/jumpserver/koko/pkg/utils"
)

// Hand the existing connection to the physical terminal until it ends. Unlike
// immersive mode, no Koko shortcut, screen rendering or terminal reply remains
// in this path; the remote shell still owns exit and all control characters.
func (m *assetTUIMultiSessionManager) enterPlainTextMode() error {
	m.outputMu.Lock()
	defer m.outputMu.Unlock()
	m.mu.Lock()
	if m.plainTextSession != nil || m.zmodemSession != nil || len(m.sessions) == 0 {
		m.mu.Unlock()
		return nil
	}
	session := m.sessions[max(0, min(m.active, len(m.sessions)-1))]
	if session.done {
		m.mu.Unlock()
		return nil
	}
	width, height, active := m.width, m.height, m.viewActive
	m.mu.Unlock()
	if err := session.screen.Resize(uint16(width), uint16(height), 0, 0); err != nil {
		return err
	}
	snapshot, err := session.screen.plainTextSnapshot()
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.plainTextSession = session
	m.commandMode = false
	m.immersive = false
	m.immersiveHint = false
	m.immersiveHintID++
	m.helpVisible = false
	m.sessionListVisible = false
	m.confirmAction = assetTUIMultiConfirmNone
	m.notice = ""
	m.noticeID++
	session.scrollOffset = 0
	m.mu.Unlock()
	if active {
		_, _ = io.WriteString(m.physical, assetTUIInputModesReset+tuiExitAltScreen+
			tuiResetViewport+tuiCursorBlinkRestore+tuiShowCursor+utils.CharClear)
		_, _ = m.physical.Write(snapshot)
		// The streaming detector may be holding a possible ZMODEM header.
		_, _ = m.physical.Write(session.zmodemStartBuf)
	}
	session.zmodemStartBuf = nil
	session.conn.setWindow(ssh.Window{Width: width, Height: height})
	return nil
}

func (s *assetTUIMultiScreen) plainTextSnapshot() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	formatter, err := libghostty.NewFormatter(s.styledTerminal,
		libghostty.WithFormatterFormat(libghostty.FormatterFormatVT),
		libghostty.WithFormatterExtraModes(true),
		libghostty.WithFormatterExtraScrollingRegion(true),
		libghostty.WithFormatterExtraTabstops(true),
		libghostty.WithFormatterExtraKeyboard(true),
		libghostty.WithFormatterExtraCursor(true),
		libghostty.WithFormatterExtraStyle(true),
		libghostty.WithFormatterExtraCharsets(true),
	)
	if err != nil {
		return nil, err
	}
	defer formatter.Close()
	return formatter.Format()
}

func (m *assetTUIMultiSessionManager) forwardPlainTextInput(data []byte) bool {
	m.mu.RLock()
	session := m.plainTextSession
	m.mu.RUnlock()
	if session == nil {
		return false
	}
	_ = session.conn.sendInput(data)
	return true
}

// outputMu serializes the final raw output and restoring the TUI screen.
func (m *assetTUIMultiSessionManager) finishPlainTextLocked(session *assetTUIMultiSession) bool {
	m.mu.Lock()
	if m.plainTextSession != session {
		m.mu.Unlock()
		return false
	}
	m.plainTextSession = nil
	m.commandMode = true
	active := m.viewActive
	m.mu.Unlock()
	if active {
		_, _ = io.WriteString(m.physical, assetTUIInputModesReset+tuiExitAltScreen+
			tuiResetViewport+tuiEnterAltScreen)
	}
	return true
}
