package commandcontrol

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	version         = 4
	ioTimeout       = 5 * time.Second
	MaxMessageBytes = 4096
	// JSON can expand one byte to six (e.g. a control character). Enforce
	// the wire limit before allocating and the command limit after decoding.
	maxFrameBytes = 12*MaxCommandBytes + MaxMessageBytes
)

var errProtocol = errors.New("invalid command control message")

type message struct {
	Blocked      bool              `json:"blocked,omitempty"`
	Summary      string            `json:"summary,omitempty"`
	TxItems      []ExecutionStatus `json:"tx_items,omitempty"`
	Oversized    bool              `json:"oversized,omitempty"`
	Capabilities []string          `json:"capabilities,omitempty"`
	Version      int               `json:"version"`
	CanCancel    bool              `json:"can_cancel,omitempty"`
	InputOffset  uint64            `json:"input_offset,omitempty"`
	Consumed     uint64            `json:"consumed,omitempty"`
	Fresh        bool              `json:"fresh,omitempty"`
	ParentID     uint64            `json:"parent_id,omitempty"`
	Type         string            `json:"type"`
	ID           uint64            `json:"id,omitempty"`
	Kind         CommandKind       `json:"kind,omitempty"`
	Command      string            `json:"command,omitempty"`
	Raw          string            `json:"raw,omitempty"`
	Action       Action            `json:"action,omitempty"`
	Message      string            `json:"message,omitempty"`
	Notice       bool              `json:"notice,omitempty"`
	Status       ExecutionStatus   `json:"status,omitempty"`
	RowsAffected *int64            `json:"rows_affected,omitempty"`
	RowsReturned *int64            `json:"rows_returned,omitempty"`
	Duration     time.Duration     `json:"duration_ns,omitempty"`
}

// InheritedConn takes ownership of an inherited socket descriptor.
func InheritedConn(fd uintptr) (net.Conn, error) {
	f := os.NewFile(fd, "command-control")
	if f == nil {
		return nil, errors.New("invalid command control fd")
	}
	defer f.Close()
	return net.FileConn(f)
}

func readMessage(r io.Reader) (message, error) {
	var m message
	var size [4]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return m, err
	}
	n := binary.BigEndian.Uint32(size[:])
	if n == 0 || n > maxFrameBytes {
		return m, errProtocol
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return m, err
	}
	if !utf8.Valid(body) || json.Unmarshal(body, &m) != nil || m.Version != version || len(m.Message) > MaxMessageBytes || !validSummary(m.Summary) {
		return m, errProtocol
	}
	return m, nil
}

func validSummary(value string) bool {
	return len(value) <= MaxSummaryBytes && utf8.ValidString(value) && strings.IndexFunc(value, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\t'
	}) < 0
}

func writeMessage(conn net.Conn, m message) error {
	if len(m.Message) > MaxMessageBytes || !utf8.ValidString(m.Message) || !validSummary(m.Summary) {
		return errProtocol
	}
	m.Version = version
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if len(body) > maxFrameBytes {
		return errProtocol
	}
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], uint32(len(body)))
	if err := conn.SetWriteDeadline(time.Now().Add(ioTimeout)); err != nil {
		return err
	}
	_, err = (&net.Buffers{size[:], body}).WriteTo(conn)
	return err
}

type incoming struct {
	message
	err error
}

// The reader also detects peer closure while a policy or driver is running.
// Unbuffered delivery bounds outstanding frames. Closing stop releases it
// even when its owner exits before receiving the last frame.
func readLoop(conn net.Conn, stop <-chan struct{}) <-chan incoming {
	msgs := make(chan incoming)
	go func() {
		defer close(msgs)
		for {
			m, err := readMessage(conn)
			select {
			case msgs <- incoming{m, err}:
			case <-stop:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return msgs
}

func handshake(ctx context.Context, conn net.Conn, client bool) error {
	_, err := negotiateCapabilities(ctx, conn, client, false)
	return err
}

func negotiateCapabilities(ctx context.Context, conn net.Conn, client, reportConnection bool) (reports bool, err error) {
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer func() {
		if !stop() || ctx.Err() != nil {
			err = ctx.Err()
		}
		if err != nil {
			_ = conn.Close()
		}
	}()

	deadline := time.Now().Add(ioTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := conn.SetReadDeadline(deadline); err != nil {
		return false, err
	}
	const managedExecution = "database-execution"
	const databaseReport = "database-connection-report"
	hello := message{Type: "hello", Capabilities: []string{managedExecution}}
	if reportConnection {
		hello.Capabilities = append(hello.Capabilities, databaseReport)
	}
	if client {
		if err := writeMessage(conn, hello); err != nil {
			return false, err
		}
	}
	m, err := readMessage(conn)
	if err != nil {
		return false, err
	}
	if m.Type != "hello" || m.ID != 0 || !slices.Contains(m.Capabilities, managedExecution) {
		return false, errProtocol
	}
	if !client {
		if err := writeMessage(conn, hello); err != nil {
			return false, err
		}
	}
	return reportConnection && slices.Contains(m.Capabilities, databaseReport), conn.SetReadDeadline(time.Time{})
}

func checkID(m incoming, id uint64) error {
	if m.err != nil {
		return m.err
	}
	if m.ID != id {
		return fmt.Errorf("%w: unexpected request ID", errProtocol)
	}
	return nil
}
