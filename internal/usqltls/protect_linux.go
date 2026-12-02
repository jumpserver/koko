package usqltls

import "golang.org/x/sys/unix"

// Other WebCLI processes share our UID. Prevent them from inspecting this
// process through procfs or ptrace before reading its session credentials.
func protectSession() error {
	return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
}
