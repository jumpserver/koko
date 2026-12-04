package commandcontrol

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

type Client struct {
	conn      net.Conn
	lifetime  context.Context
	cancel    context.CancelCauseFunc
	closeOnce sync.Once
	progress  func(string)
	waiting   atomic.Pointer[reply]
	mu        sync.Mutex
	active    *execution
	last      uint64
	editing   atomic.Bool
	consumed  atomic.Uint64
	editor    *editorInput

	reportsConnection bool
}

type execution struct {
	id   uint64
	kind CommandKind
}
type executionKey struct{}
type reply struct {
	id       uint64
	messages chan message
	done     chan struct{}
}

func NewClient(ctx context.Context, conn net.Conn, progress func(string)) (*Client, error) {
	reports, err := negotiateCapabilities(ctx, conn, true, true)
	if err != nil {
		return nil, err
	}
	life, cancel := context.WithCancelCause(context.Background())
	c := &Client{reportsConnection: reports, conn: conn, lifetime: life, cancel: cancel, progress: progress}
	go c.readReplies()
	return c, nil
}

func (c *Client) ReportsDatabaseConnection() bool { return c.reportsConnection }

func (c *Client) Close() error { return c.shutdown(net.ErrClosed) }
func (c *Client) Closed() bool { return c.lifetime.Err() != nil }
func (c *Client) shutdown(cause error) (err error) {
	c.closeOnce.Do(func() { c.cancel(cause); err = c.conn.Close() })
	return err
}
func (c *Client) fail(err error) error { _ = c.shutdown(err); return err }

// Route replies only to a pending request and cancel active driver contexts
// immediately on peer loss, including while JavaScript is between operations.
func (c *Client) readReplies() {
	for {
		m, err := readMessage(c.conn)
		if err != nil {
			_ = c.shutdown(err)
			return
		}
		slot := c.waiting.Load()
		if slot == nil || m.ID != slot.id {
			_ = c.shutdown(errProtocol)
			return
		}
		switch m.Type {
		case "decision", "ready", "cancel":
			c.waiting.CompareAndSwap(slot, nil)
		case "progress":
		default:
			_ = c.shutdown(errProtocol)
			return
		}
		select {
		case slot.messages <- m:
		case <-slot.done:
		case <-c.lifetime.Done():
			return
		}
	}
}

// exchange sends one request and receives its final answer. Only the editor
// or the innermost execution may have an outstanding request.
func (c *Client) exchange(ctx context.Context, m message) (message, error) {
	slot := &reply{id: m.ID, messages: make(chan message), done: make(chan struct{})}
	if !c.waiting.CompareAndSwap(nil, slot) {
		return message{}, ErrBusy
	}
	defer func() { c.waiting.CompareAndSwap(slot, nil); close(slot.done) }()
	if err := writeMessage(c.conn, m); err != nil {
		return message{}, c.fail(err)
	}
	for {
		select {
		case <-ctx.Done():
			if m.Type == "authorize" {
				_ = writeMessage(c.conn, message{Type: "cancel", ID: m.ID})
			}
			return message{}, c.fail(errors.Join(ErrSessionCanceled, ctx.Err()))
		case <-c.lifetime.Done():
			return message{}, context.Cause(c.lifetime)
		case reply := <-slot.messages:
			if reply.Type != "progress" {
				return reply, nil
			}
			if m.Type != "authorize" {
				return message{}, c.fail(errProtocol)
			}
			if reply.InputOffset != 0 {
				if err := c.syncEditorInput(reply.InputOffset, false); err != nil {
					return message{}, c.fail(err)
				}
			}
			if c.progress != nil && reply.Message != "" {
				c.progress(reply.Message)
			}
		}
	}
}

// EditorInput switches from the trusted login PTY to the dedicated editor
// pipe on the first Ready. Count bytes consumed by readline, including escape
// sequences. Bytes prefetched into our buffer still belong to the same writer.
func (c *Client) EditorInput(tty io.Reader, pipe io.ReadCloser) io.ReadCloser {
	c.editor = &editorInput{client: c, tty: tty, pipe: pipe, data: bufio.NewReader(pipe)}
	return c.editor
}

// Readline stops reading at the submitted newline. Bring every byte already
// reserved by the bridge into its reader, including a write blocked in the
// pipe. Only a command cancellation advances past these bytes.
func (c *Client) syncEditorInput(through uint64, discard bool) error {
	consumed := c.consumed.Load()
	if through == consumed {
		return nil
	}
	// Both the bridge and the reader are bounded. Reject an invalid offset
	// before allocating from a wire value.
	if through < consumed || through-consumed > 2*MaxCommandBytes || c.editor == nil {
		return errProtocol
	}
	n := int(through - consumed)
	r := c.editor
	if discard {
		if _, err := r.data.Discard(n); err != nil {
			return err
		}
		c.consumed.Add(uint64(n))
		return nil
	}
	if n > r.data.Size() {
		r.data = bufio.NewReaderSize(r.data, 2*MaxCommandBytes)
	}
	_, err := r.data.Peek(n)
	return err
}

type editorInput struct {
	client *Client
	tty    io.Reader
	pipe   io.Closer
	data   *bufio.Reader
}

func (r *editorInput) Read(p []byte) (int, error) {
	if !r.client.editing.Load() {
		return r.tty.Read(p)
	}
	if len(p) == 0 {
		return 0, nil
	}
	b, err := r.data.ReadByte()
	if err != nil {
		return 0, err
	}
	p[0] = b
	r.client.consumed.Add(1)
	return 1, nil
}

func (r *editorInput) Close() error { return r.pipe.Close() }

// Ready marks a physical readline boundary. A fresh line can be assigned
// to a new writer. A continuation belongs to the current statement's writer.
func (c *Client) Ready(ctx context.Context, fresh bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active != nil {
		return ErrBusy
	}
	ctx, cancel := context.WithTimeout(ctx, ioTimeout)
	defer cancel()
	c.editing.Store(true)
	m, err := c.exchange(ctx, message{Type: "ready", Fresh: fresh, Consumed: c.consumed.Load()})
	if err == nil && m.Type != "ready" {
		return c.fail(errProtocol)
	}
	return err
}

func (c *Client) Execute(ctx context.Context, req Request, run func(context.Context) error) error {
	if err := req.validate(); err != nil {
		return err
	}
	parent, _ := ctx.Value(executionKey{}).(*execution)
	c.mu.Lock()
	var parentKind CommandKind
	if parent != nil {
		parentKind = parent.kind
	}
	if c.active != parent || !validParent(req.Kind, parentKind) {
		c.mu.Unlock()
		return ErrBusy
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	if c.last == ^uint64(0) {
		c.mu.Unlock()
		return c.fail(errProtocol)
	}
	c.last++
	active := &execution{id: c.last, kind: req.Kind}
	c.active = active
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if c.active == active {
			c.active = parent
		}
		c.mu.Unlock()
	}()
	auth := message{Type: "authorize", CanCancel: true, ID: active.id, Kind: req.Kind, Command: req.Command, Raw: req.Raw, Oversized: req.Oversized, Blocked: req.Blocked}
	if parent != nil {
		auth.ParentID = parent.id
	}
	// KoKo owns the approval deadline and the input boundary to discard on timeout.
	decision, err := c.exchange(ctx, auth)
	if err != nil {
		return err
	}
	if decision.Type != "decision" {
		return c.fail(errProtocol)
	}
	switch decision.Action {
	case Cancel:
		if err := c.syncEditorInput(decision.InputOffset, true); err != nil {
			return c.fail(err)
		}
		if decision.Status != Denied {
			return ErrCommandCanceled
		}
		fallthrough
	case Deny, Abort:
		e := ErrDenied
		if decision.Action == Abort {
			e = ErrSessionCanceled
		}
		if decision.Message != "" {
			e = fmt.Errorf("%w: %s", e, decision.Message)
		}
		if decision.Action == Abort {
			return c.fail(e)
		}
		return e
	case Allow:
	default:
		return c.fail(errProtocol)
	}
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	stopPeer := context.AfterFunc(c.lifetime, stop)
	defer stopPeer()
	if c.Closed() {
		return context.Cause(c.lifetime)
	}
	if err := runCtx.Err(); err != nil {
		_ = writeMessage(c.conn, message{Type: "cancel", ID: active.id})
		return c.fail(errors.Join(ErrSessionCanceled, err))
	}
	start := time.Now()
	var counts rowCounts
	runCtx = context.WithValue(context.WithValue(runCtx, executionKey{}, active), countsKey{}, &counts)
	err = run(runCtx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active != active {
		return c.fail(errProtocol)
	}
	// Revoke the context before reporting so it cannot start another operation.
	c.active = parent
	if c.Closed() {
		return errors.Join(err, context.Cause(c.lifetime))
	}
	status := Succeeded
	switch {
	case errors.Is(err, ErrOutcomeUnknown):
		status = Unknown
	case errors.Is(err, ErrCommandCanceled):
		status = Canceled
	case runCtx.Err() != nil:
		status = Canceled
		if err == nil {
			err = runCtx.Err()
		}
	case err != nil:
		status = Failed
	}
	report := message{Type: "result", ID: active.id, Status: status, Duration: time.Since(start), RowsAffected: counts.affected.Load(), RowsReturned: counts.returned.Load()}
	if summary := counts.summary.Load(); summary != nil {
		report.Summary = *summary
	}
	if tx := counts.transaction.Load(); tx != nil {
		report.Status, report.TxItems = tx.status, tx.items
	}
	if sendErr := writeMessage(c.conn, report); sendErr != nil {
		return errors.Join(err, c.fail(sendErr))
	}
	return err
}
