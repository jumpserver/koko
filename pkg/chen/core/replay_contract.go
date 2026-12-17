package core

import "time"

// ReplayEvent describes what the operator did. Its text is untrusted, including
// titles containing object names. Only the recorder emits terminal escapes.
type ReplayEvent struct {
	Kind      string
	Title     string
	Detail    string
	Failure   string
	Important bool
	Suppress  bool
	Inline    bool // complete a one-line operation in place if no other operation intervened

	sequence uint64 // assigned when the start frame is durably written
	started  time.Time
}

// Standalone command journals and custom providers need no terminal recorder.
type replayProvider interface {
	StartReplay(*Grant, *AuditRecord) error
	FinishReplay(*Grant, AuditRecord) error
}

func StartReplay(p Provider, g *Grant, record *AuditRecord) error {
	if recorder, ok := p.(replayProvider); ok {
		return recorder.StartReplay(g, record)
	}
	return nil
}

func FinishReplay(p Provider, g *Grant, record AuditRecord) error {
	if recorder, ok := p.(replayProvider); ok {
		return recorder.FinishReplay(g, record)
	}
	return nil
}
