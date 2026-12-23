//go:build !windows

package backend

import "syscall"

const restartSupported = true

func execProcess(path string, args, env []string) error { return syscall.Exec(path, args, env) }
