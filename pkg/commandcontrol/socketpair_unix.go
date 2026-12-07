//go:build unix

package commandcontrol

import (
	"net"
	"os"
	"syscall"
)

// SocketPair returns the Koko endpoint and the file to pass to the child via
// exec.Cmd.ExtraFiles. The caller closes the latter immediately after Start.
func SocketPair() (net.Conn, *os.File, error) {
	// Darwin does not support SOCK_CLOEXEC. Protect both descriptors against
	// concurrent fork/exec until they are marked close-on-exec.
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, err
	}
	child := os.NewFile(uintptr(fds[1]), "command-control-child")
	conn, err := InheritedConn(uintptr(fds[0]))
	if err != nil {
		_ = child.Close()
		return nil, nil, err
	}
	return conn, child, nil
}
