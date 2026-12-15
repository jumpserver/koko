package asciinema

import (
	"encoding/json"
	"io"
	"time"
)

const (
	version      = 2
	defaultShell = "/bin/bash"
	defaultTerm  = "xterm"
)

var (
	newLine = []byte{'\n'}
)

func NewWriter(w io.Writer, opts ...Option) *Writer {
	conf := Config{
		Width:    80,
		Height:   40,
		EnvShell: defaultShell,
		EnvTerm:  defaultTerm,
	}
	for _, setter := range opts {
		setter(&conf)
	}
	return &Writer{
		Config:        conf,
		TimestampNano: conf.Timestamp.UnixNano(),
		writer:        w,
	}
}

type Writer struct {
	Config
	TimestampNano int64
	writer        io.Writer
}

func (w *Writer) WriteHeader() error {
	header := Header{
		Version:   version,
		Width:     w.Width,
		Height:    w.Height,
		Timestamp: w.Timestamp.Unix(),
		Title:     w.Title,
		Env: Env{
			Shell: w.EnvShell,
			Term:  w.EnvTerm,
		},
		SubsecondNanos: int64(w.Timestamp.Nanosecond()),
	}
	raw, err := json.Marshal(header)
	if err != nil {
		return err
	}
	_, err = w.writer.Write(raw)
	if err != nil {
		return err
	}
	_, err = w.writer.Write(newLine)
	return err
}

func (w *Writer) WriteRow(p []byte) error {
	now := time.Now().UnixNano()
	ts := float64(now-w.TimestampNano) / 1000 / 1000 / 1000
	return w.WriteStdout(ts, p)
}

func (w *Writer) WriteStdout(ts float64, data []byte) error {
	return w.writeEvent(ts, "o", string(data))
}

func (w *Writer) WriteMarker(ts float64, label string) error {
	return w.writeEvent(ts, "m", label)
}

func (w *Writer) writeEvent(ts float64, kind, data string) error {
	row := []interface{}{ts, kind, data}
	raw, err := json.Marshal(row)
	if err != nil {
		return err
	}
	_, err = w.writer.Write(raw)
	if err != nil {
		return err
	}
	_, err = w.writer.Write(newLine)
	return err
}

type Header struct {
	Version   int    `json:"version"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	Timestamp int64  `json:"timestamp"`
	Title     string `json:"title"`
	Env       Env    `json:"env"`

	// Keep the v2 timestamp in whole seconds and retain the event clock's
	// fractional origin for aligning X11 after a recorder restart.
	SubsecondNanos int64 `json:"subsecond_nanos,omitempty"`
}

type Env struct {
	Shell string `json:"SHELL"`
	Term  string `json:"TERM"`
}
