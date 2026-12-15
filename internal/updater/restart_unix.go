//go:build !windows

package updater

import "syscall"

// ExecOrSpawnSelf replaces the current Unix process image in-place with the newly installed executable,
// preserving the same PID, CLI flags, environment, and launchd/systemd supervision seamlessly.
func ExecOrSpawnSelf(exePath string, args []string, env []string) error {
	if len(args) == 0 {
		args = []string{exePath}
	}
	return syscall.Exec(exePath, args, env)
}
