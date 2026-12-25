//go:build !linux

package backup

import "os/exec"

// startTied starts cmd and calls exited once it has ended. Only Linux
// can tie a child's life to its parent's.
func startTied(cmd *exec.Cmd, exited func(error)) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { exited(cmd.Wait()) }()
	return nil
}
