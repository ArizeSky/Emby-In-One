//go:build windows

package backend

import "errors"

// Windows cannot replace a running process image.
const restartSupported = false

func execProcess(string, []string, []string) error {
	return errors.New("restarting in place is not supported on Windows")
}
