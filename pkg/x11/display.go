package x11

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/sdk-go/replay"
)

const screenWidth, screenHeight = 1280, 720

var screenSize = fmt.Sprintf("%dx%d", screenWidth, screenHeight)

// Each graphical session has a private X server. Only its framebuffer is captured.
// Neither the asset nor FFmpeg gets a connection to the user's desktop.
var displaySlots = make(chan struct{}, 4)

type display struct {
	ctx         context.Context
	socket      string
	cookie      []byte
	dir         string
	cancel      context.CancelFunc
	children    sync.WaitGroup
	finishVideo func() error
	closeOnce   sync.Once
}

func (f *forwarder) getDisplay(origin []byte) (*display, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.ctx.Err(); err != nil {
		return nil, err
	}
	if f.display != nil {
		return f.display, f.display.ctx.Err()
	}
	select {
	case displaySlots <- struct{}{}:
	default:
		return nil, errors.New("X11 display capacity reached")
	}
	ctx, cancel := context.WithCancel(context.Background())
	d := &display{ctx: ctx, cancel: cancel, cookie: make([]byte, 16)}
	rand.Read(d.cookie)
	if err := d.startServer(f, origin); err != nil {
		d.close()
		return nil, err
	}
	go func() {
		select {
		case <-stopping:
		case <-d.ctx.Done():
		}
		d.close()
	}()
	f.display = d
	if f.web != nil {
		conn, err := net.DialTimeout("unix", filepath.Join(d.dir, "rfb"), 3*time.Second)
		if err != nil {
			d.close()
			return nil, err
		}
		close(f.web.ready)
		go f.web.serve(d, conn, f.OnInput)
	}
	return d, nil
}

// Each display gets its own private Xauthority file with a FamilyWild entry.
func writeAuthority(path string, cookie []byte) error {
	data := []byte{0xff, 0xff, 0, 0, 0, 0}
	for _, field := range [][]byte{[]byte(authProtocol), cookie} {
		data = binary.BigEndian.AppendUint16(data, uint16(len(field)))
		data = append(data, field...)
	}
	return os.WriteFile(path, data, 0600)
}

func (d *display) env(screen, auth string) []string {
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + d.dir, "LANG=C",
		"DISPLAY=" + screen, "XAUTHORITY=" + auth, "XEPHYR_NO_SHM=1"}
}

// The X server and window manager process requests from the asset. Do not
// give them the proxy's root privileges or access to its recording directory.
func displayCredential(paths []string) (*syscall.SysProcAttr, error) {
	if os.Geteuid() != 0 {
		return nil, nil
	}
	account, err := user.Lookup("koko-x11")
	if err != nil {
		account, err = user.Lookup("nobody")
		if err != nil {
			return nil, err
		}
	}
	uid, err := strconv.ParseUint(account.Uid, 10, 32)
	if err != nil || uid == 0 {
		return nil, errors.New("invalid X11 service account")
	}
	gid, err := strconv.ParseUint(account.Gid, 10, 32)
	if err != nil || gid == 0 {
		return nil, errors.New("invalid X11 service group")
	}
	for _, path := range paths {
		if err := os.Chown(path, int(uid), int(gid)); err != nil {
			return nil, err
		}
	}
	return &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}}, nil
}

func (d *display) startServer(f *forwarder, origin []byte) error {
	select {
	case <-stopping:
		return errors.New("X11 service is stopping")
	default:
	}
	dir, err := os.MkdirTemp("", "koko-x11-")
	if err != nil {
		return err
	}
	d.dir = dir
	auth := filepath.Join(dir, "display")
	if err := writeAuthority(auth, d.cookie); err != nil {
		return err
	}
	rc := filepath.Join(dir, "twmrc")
	if err := os.WriteFile(rc, []byte(twmConfig), 0600); err != nil {
		return err
	}
	paths := []string{auth, rc}
	name := "Xvnc"
	parent, parentAuth := "", ""
	// Keep the RFB socket private and prevent runtime changes to the
	// clipboard permissions granted to this terminal.
	args := []string{"-rfbport", "-1", "-rfbunixpath", filepath.Join(dir, "rfb"), "-SecurityTypes", "None",
		"-UseIPv4=0", "-UseIPv6=0", "-AllowOverride=",
		"-AcceptSetDesktopSize=0", "-geometry", screenSize, "-depth", "24", "-FrameRate", "12"}
	if f.web != nil {
		args = append(args, "-AcceptCutText="+strconv.FormatBool(f.web.Clipboard.Paste),
			"-SendCutText="+strconv.FormatBool(f.web.Clipboard.Copy))
	} else {
		name = "Xephyr"
		args = []string{"-no-host-grab", "-screen", screenSize, "-title", "JumpServer X11"}
		parentAuth = filepath.Join(dir, "parent")
		ln, err := f.parentDisplay(origin, parentAuth)
		if err != nil {
			return err
		}
		defer ln.Close()
		paths = append(paths, parentAuth)
		number := ln.Addr().(*net.TCPAddr).Port - 6000
		if number <= 0 {
			return errors.New("invalid X11 display port")
		}
		parent = fmt.Sprintf("127.0.0.1:%d.%d", number, FromContext(f.ctx).ScreenNumber)
	}
	cred, err := displayCredential(append(paths, dir))
	if err != nil {
		return err
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer reader.Close()
	common := []string{"-displayfd", "3", "-auth", auth, "-nolisten", "tcp", "-noreset", "-extension", "GLX", "-ld", "262144"}
	server := exec.CommandContext(d.ctx, name, append(common, args...)...)
	server.ExtraFiles = []*os.File{writer}
	server.SysProcAttr = cred
	server.Env = d.env(parent, parentAuth)
	server.Cancel = func() error { return server.Process.Signal(syscall.SIGTERM) }
	server.WaitDelay = 2 * time.Second
	err = server.Start()
	_ = writer.Close()
	if err != nil {
		return err
	}
	d.watch(server)
	_ = reader.SetReadDeadline(time.Now().Add(12 * time.Second))
	stop := context.AfterFunc(f.ctx, func() { _ = reader.Close() })
	// -displayfd publishes the display allocated by the server itself.
	var number uint16
	_, err = fmt.Fscanln(io.LimitReader(reader, 8), &number)
	stop()
	if err != nil {
		return fmt.Errorf("start %s: %w", name, err)
	}
	d.socket = fmt.Sprintf("/tmp/.X11-unix/X%d", number)
	screen := fmt.Sprintf(":%d", number)
	// Explicit bindings only: no terminal, programs or menus on the proxy.
	wm := exec.CommandContext(d.ctx, "twm", "-f", rc)
	wm.SysProcAttr = cred
	wm.Env = d.env(screen, auth)
	if err := wm.Start(); err != nil {
		return err
	}
	d.watch(wm)
	if f.web != nil {
		f.web.source = watchSource{ctx: d.ctx, ffmpeg: f.FFmpegPath, screen: screen, env: d.env(screen, auth)}
	}
	if f.VideoPath != "" {
		return d.capture(f, screen, auth)
	}
	return nil
}

// Xephyr connects back to this one-shot, authenticated loopback socket.
func (f *forwarder) parentDisplay(origin []byte, auth string) (*net.TCPListener, error) {
	parentCookie := make([]byte, 16)
	rand.Read(parentCookie)
	if err := writeAuthority(auth, parentCookie); err != nil {
		return nil, err
	}
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	// An unresponsive SSH peer may keep OpenChannel blocked even after
	// Xephyr times out. Include that pending channel in the process limit.
	select {
	case channelSlots <- struct{}{}:
	default:
		ln.Close()
		return nil, errors.New("X11 connection limit reached")
	}
	go func() {
		defer func() { <-channelSlots }()
		conn, err := ln.AcceptTCP()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		setup, err := readSetup(conn, parentCookie)
		if err == nil {
			_ = conn.SetReadDeadline(time.Time{})
			_ = f.toClient(conn, setup, origin)
		}
	}()
	return ln, nil
}

const twmConfig = `NoDefaults
NoGrabServer
RandomPlacement
RightTitleButton ":xlogo" = f.delete
RightTitleButton ":resize" = f.resize
Button1 = : title : f.move
Button1 = : frame : f.raise
Button3 = : title : f.raiselower
`

func (d *display) capture(f *forwarder, screen, auth string) error {
	cmd := exec.Command(f.FFmpegPath, "-loglevel", "error", "-probesize", "32", "-analyzeduration", "0", "-nostats", "-progress", "pipe:1",
		"-filter_threads", "1", "-f", "x11grab", "-framerate", "8", "-video_size", screenSize,
		"-i", screen, "-c:v", "libx264", "-threads", "1", "-preset", "ultrafast", "-tune", "zerolatency",
		"-pix_fmt", "yuv420p", "-crf", "25", "-maxrate", "2M", "-bufsize", "4M",
		"-fs", "1G", "-movflags", "+faststart", "-n", f.VideoPath+".tmp.mp4")
	cmd.Env = d.env(screen, auth)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	progress, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	ready := make(chan struct{})
	go func() {
		scanner := bufio.NewScanner(progress)
		for scanner.Scan() {
			if value, ok := strings.CutPrefix(scanner.Text(), "frame="); ok {
				if frame, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && frame > 0 {
					close(ready)
					break
				}
			}
		}
		_, _ = io.Copy(io.Discard, progress)
		err := cmd.Wait()
		d.cancel() // never continue forwarding after capture stops
		done <- err
	}()
	d.finishVideo = func() error {
		_, _ = io.WriteString(stdin, "q\n")
		_ = stdin.Close()
		// Allow time to move the MP4 index to the front on slower disks.
		timeout := time.AfterFunc(15*time.Second, func() { _ = cmd.Process.Kill() })
		defer timeout.Stop()
		if err := <-done; err != nil {
			return err
		}
		return replay.FinalizeX11Video(f.VideoPath, start, time.Now())
	}
	// Keep the first asset connection pending until the first frame exists.
	select {
	case <-ready:
		return d.ctx.Err()
	case err := <-done:
		d.finishVideo = nil
		if err != nil {
			return fmt.Errorf("FFmpeg stopped before recording X11: %w", err)
		}
		return errors.New("FFmpeg stopped before the first X11 frame")
	case <-f.ctx.Done():
		return f.ctx.Err()
	case <-stopping:
		return errors.New("X11 service is stopping")
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		return errors.New("X11 capture startup timed out")
	}
}

var stopping = make(chan struct{})
var stopOnce sync.Once

// Shutdown lets all displays finalize in parallel, even if their SSH shells
// remain connected. Each slot is returned only after its children have exited.
func Shutdown() {
	stopOnce.Do(func() {
		close(stopping)
		timeout := time.After(8 * time.Second)
		for range cap(displaySlots) {
			select {
			case displaySlots <- struct{}{}:
				defer func() { <-displaySlots }()
			case <-timeout:
				logger.Warn("Timed out waiting for X11 displays to stop")
				return
			}
		}
	})
}

// The display needs both the X server and its window manager.
func (d *display) watch(cmd *exec.Cmd) {
	d.children.Go(func() {
		_ = cmd.Wait()
		d.cancel()
	})
}

func (d *display) close() {
	d.closeOnce.Do(func() {
		defer func() { <-displaySlots }()
		if d.finishVideo != nil {
			if err := d.finishVideo(); err != nil {
				logger.Errorf("Finalize X11 recording: %v", err)
			}
		}
		d.cancel()
		d.children.Wait()
		if d.dir != "" {
			_ = os.RemoveAll(d.dir)
		}
	})
}
