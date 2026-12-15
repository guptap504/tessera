//go:build windows

package updater

import (
	"os"
	"os/exec"
)

// ExecOrSpawnSelf launches the newly installed Windows executable with the same CLI arguments and exits the old process.
func ExecOrSpawnSelf(exePath string, args []string, env []string) error {
	var passArgs []string
	if len(args) > 1 {
		passArgs = args[1:]
	}
	cmd := exec.Command(exePath, passArgs...)
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		return err
	}
	os.Exit(0)
	return nil
}
