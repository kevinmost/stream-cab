//go:build !windows

package main

import (
	"log/slog"
	"os"
	"syscall"
)

func scheduleSelfRestart(_ string, logger *slog.Logger) {
	exe, err := os.Executable()
	if err != nil {
		logger.Error("Failed to locate executable for restart after update", "err", err)
		return
	}
	logger.Info("Re-executing updated daemon binary", "exe", exe)
	if err := syscall.Exec(exe, os.Args, os.Environ()); err != nil {
		logger.Error("Re-exec failed after update; exiting so supervisor can restart", "err", err)
	}
}

// prepareRestart returns a finish func that re-executes the binary, or calls stop if that fails.
func prepareRestart(_ string, stop func(), logger *slog.Logger) (func(), error) {
	exe, err := restartableExecutable()
	if err != nil {
		return nil, err
	}
	return func() {
		logger.Info("Re-executing daemon binary", "exe", exe)
		if err := syscall.Exec(exe, os.Args, os.Environ()); err != nil {
			logger.Error("Re-exec failed; exiting so supervisor can restart", "err", err)
			stop()
		}
	}, nil
}

func restartTaskIfExists(_ string) bool {
	return false
}
