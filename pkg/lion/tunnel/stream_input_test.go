package tunnel

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jumpserver/koko/pkg/lion/guacd"
)

func TestUploadWaitsForEndAck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sent := make(chan string, 1)
		f := InputStreamInterceptingFilter{
			streams:  make(map[string]chan error),
			write:    func(ins guacd.Instruction) error { sent <- ins.Opcode; return nil },
			progress: make(chan uploadProgress, 1),
		}
		result := make(chan error, 1)
		data := strings.Repeat("x", 6048*2+1)
		size := int64(len(data))
		go func() { result <- f.upload(t.Context(), "1", strings.NewReader(data), size) }()

		for i, step := range []struct {
			opcode string
			report int64
		}{{"blob", 0}, {"blob", 6048}, {"blob", 0}, {"end", size}} {
			if got := <-sent; got != step.opcode {
				t.Fatalf("sent %s, want %s", got, step.opcode)
			}
			if i == 0 {
				time.Sleep(uploadProgressInterval)
			}
			synctest.Wait()
			if len(result) != 0 || len(sent) != 0 {
				t.Fatalf("upload advanced before %s ACK", step.opcode)
			}
			select {
			case got := <-f.progress:
				if got != (uploadProgress{"1", step.report, size}) {
					t.Fatalf("unexpected progress: %+v", got)
				}
			default:
				if step.report != 0 {
					t.Fatalf("missing progress for %d bytes", step.report)
				}
			}
			ack := guacd.NewInstruction("ack", "1", "OK", "0")
			f.Filter(&ack)
		}
		if err := <-result; err != nil {
			t.Fatal(err)
		}
	})
}

func TestUploadRejectsFailedAck(t *testing.T) {
	for _, data := range []string{"data", ""} {
		f := InputStreamInterceptingFilter{streams: make(map[string]chan error)}
		f.write = func(ins guacd.Instruction) error {
			ack := guacd.NewInstruction("ack", ins.Args[0], "failed", "512")
			f.Filter(&ack)
			return nil
		}
		if err := f.upload(t.Context(), "1", strings.NewReader(data), int64(len(data))); err == nil {
			t.Fatalf("upload of %q succeeded despite failed ACK", data)
		}
	}
}
