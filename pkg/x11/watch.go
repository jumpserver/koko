package x11

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"io"
	"os/exec"
	"time"

	"github.com/jumpserver/koko/pkg/logger"
)

type watchSource struct {
	ctx    context.Context
	ffmpeg string
	screen string
	env    []string
}

// Watch waits for the first graphical application. The room runs one Watch
// for all observers. Each image is independent of the owner's RFB stream.
func (w *Web) Watch(ctx context.Context, send func([]byte)) {
	select {
	case <-ctx.Done():
		return
	case <-w.ready:
	}
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(w.source.ctx, cancel)
	defer stop()
	// A Redis publisher can stay subscribed across an outage. Keep retrying
	// while it has viewers, and reset the backoff on the first good frame.
	delay := time.Second
	for run.Err() == nil {
		err := w.source.capture(run, func(frame []byte) {
			delay = time.Second
			send(frame)
		})
		if ctx.Err() != nil {
			return
		}
		send(nil)
		if w.source.ctx.Err() != nil {
			return
		}
		logger.Warnf("X11 observer capture stopped: %v, retrying in %s", err, delay)
		select {
		case <-run.Done():
			return
		case <-time.After(delay):
			delay = min(2*delay, 30*time.Second)
		}
	}
}

func (s watchSource) capture(ctx context.Context, send func([]byte)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.ffmpeg, "-nostdin", "-loglevel", "error",
		"-probesize", "32", "-analyzeduration", "0", "-filter_threads", "1",
		"-f", "x11grab", "-framerate", "2", "-video_size", screenSize, "-i", s.screen,
		"-threads", "1", "-pix_fmt", "yuvj420p", "-f", "rawvideo", "pipe:1")
	cmd.Env = s.env
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	defer func() {
		cancel()
		_ = cmd.Wait()
	}()
	timeout := time.AfterFunc(5*time.Second, cancel)
	defer timeout.Stop()

	// Full-range planar 4:2:0 maps directly onto Go's JPEG input.
	const pixels = screenWidth * screenHeight
	frame := make([]byte, pixels*3/2)
	var previous []byte
	for {
		if _, err := io.ReadFull(out, frame); err != nil {
			return err
		}
		timeout.Reset(5 * time.Second)
		if bytes.Equal(frame, previous) {
			continue
		}
		img := &image.YCbCr{
			Y: frame[:pixels], Cb: frame[pixels : pixels*5/4], Cr: frame[pixels*5/4:],
			YStride: screenWidth, CStride: screenWidth / 2,
			SubsampleRatio: image.YCbCrSubsampleRatio420, Rect: image.Rect(0, 0, screenWidth, screenHeight),
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		send(buf.Bytes())
		previous = append(previous[:0], frame...)
	}
}
