//go:build windows

package server

import (
	"os"
	"os/exec"
)

// execSelf has no Windows equivalent: spawn the fresh daemon detached
// and exit. --bg-child (already in args) skips its already-running
// probe; this process exits immediately after spawn so the child can
// bind the port. Only returns when the spawn itself fails.
func execSelf(exe string, args, env []string) error {
	cmd := exec.Command(exe, args[1:]...)
	cmd.Env = env
	cmd.Stdout, cmd.Stderr, cmd.Stdin = os.Stdout, os.Stderr, nil
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release()
	os.Exit(0)
	return nil
}
