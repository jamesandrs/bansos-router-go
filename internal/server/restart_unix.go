//go:build !windows

package server

import "syscall"

// execSelf replaces this process image with the fresh daemon (same
// pid, so systemd/launchd supervision and state.json stay valid).
// Go listeners and files are close-on-exec, so the port is freed for
// the new image to bind — including the same port. On error the
// current process is untouched and keeps serving.
func execSelf(exe string, args, env []string) error {
	return syscall.Exec(exe, args, env)
}
