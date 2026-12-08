package localcommand

import (
	"os"
	"syscall"

	"github.com/creack/pty"
)

type Option func(*LocalCommand)

// WithExtraFiles passes files to the child starting at descriptor 3.
func WithExtraFiles(files ...*os.File) Option {
	return func(lcmd *LocalCommand) { lcmd.extraFiles = files }
}

func WithEnv(env []string) Option {
	return func(lcmd *LocalCommand) {
		lcmd.env = env
	}
}

func WithCmdCredential(credential *syscall.Credential) Option {
	return func(lcmd *LocalCommand) {
		lcmd.cmdCredential = credential
	}
}

func WithPtyWin(width, height int) Option {
	return func(lcmd *LocalCommand) {
		win := pty.Winsize{
			Rows: uint16(height),
			Cols: uint16(width),
		}
		lcmd.ptyWin = &win
	}
}

func WithWorkDir(dir string) Option {
	return func(lcmd *LocalCommand) {
		lcmd.workDir = dir
	}
}

// WithExitCleanup runs f after a successfully started child exits and its PTY
// closes. Close waits for f to finish. The caller handles cleanup if New fails.
func WithExitCleanup(f func()) Option {
	return func(lcmd *LocalCommand) {
		lcmd.cleanup = f
	}
}
