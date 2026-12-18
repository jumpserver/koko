package tunnel

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/jumpserver/koko/pkg/lion/guacd"
)

const (
	uploadAckTimeout       = time.Minute
	uploadProgressInterval = 500 * time.Millisecond
)

type uploadProgress struct {
	StreamIndex    string `json:"stream_index"`
	ConfirmedBytes int64  `json:"confirmed_bytes"`
	TotalBytes     int64  `json:"total_bytes"`
}

type InputStreamInterceptingFilter struct {
	write    func(guacd.Instruction) error
	done     <-chan struct{}
	progress chan uploadProgress

	mu      sync.Mutex
	streams map[string]chan error
}

func (f *InputStreamInterceptingFilter) Filter(ins *guacd.Instruction) *guacd.Instruction {
	if ins.Opcode != guacd.InstructionStreamingAck || len(ins.Args) < 3 {
		return ins
	}

	f.mu.Lock()
	ack := f.streams[ins.Args[0]]
	f.mu.Unlock()
	if ack != nil {
		var err error
		if ins.Args[2] != "0" {
			err = fmt.Errorf("guacd upload failed (%s): %s", ins.Args[2], ins.Args[1])
		}
		// Never block the tunnel reader on an abandoned upload.
		select {
		case ack <- err:
		default:
		}
	}
	return ins
}

func (f *InputStreamInterceptingFilter) upload(ctx context.Context, index string, reader io.Reader, size int64) error {
	f.mu.Lock()
	if _, exists := f.streams[index]; exists {
		f.mu.Unlock()
		return fmt.Errorf("upload stream %s already in use", index)
	}
	ack := make(chan error, 1)
	f.streams[index] = ack
	f.mu.Unlock()

	end := guacd.NewInstruction(guacd.InstructionStreamingEnd, index)
	endSent := false
	defer func() {
		if !endSent {
			// Release the file in guacd even if a blob failed or the upload was canceled.
			select {
			case <-f.done:
			default:
				_ = f.write(end)
			}
		}
		f.mu.Lock()
		delete(f.streams, index)
		f.mu.Unlock()
	}()

	// Only one instruction may be outstanding per stream. RDP and SFTP
	// acknowledge both blob and end with the same stream index and status.
	timer := time.NewTimer(uploadAckTimeout)
	defer timer.Stop()
	sendAndWait := func(ins guacd.Instruction) error {
		if err := f.write(ins); err != nil {
			return err
		}
		timer.Reset(uploadAckTimeout)
		select {
		case err := <-ack:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-f.done:
			return io.ErrClosedPipe
		case <-timer.C:
			return fmt.Errorf("timed out waiting for guacd %s ACK", ins.Opcode)
		}
	}

	var confirmed int64
	lastReport := time.Now()
	buf := make([]byte, 6048)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := reader.Read(buf)
		if n > 0 {
			blob := guacd.NewInstruction(guacd.InstructionStreamingBlob, index,
				base64.StdEncoding.EncodeToString(buf[:n]))
			if writeErr := sendAndWait(blob); writeErr != nil {
				return writeErr
			}
			confirmed += int64(n)
			if confirmed == size || time.Since(lastReport) >= uploadProgressInterval {
				// A slow WebSocket must not hold up the next blob.
				select {
				case f.progress <- uploadProgress{StreamIndex: index, ConfirmedBytes: confirmed, TotalBytes: size}:
				default:
				}
				lastReport = time.Now()
			}
		}
		if err == io.EOF {
			if confirmed != size {
				return io.ErrUnexpectedEOF
			}
			endSent = true
			return sendAndWait(end)
		}
		if err != nil {
			return err
		}
	}
}
