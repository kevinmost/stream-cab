//go:build !windows

package obs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// OBSProcessInfo describes a running OBS Studio process.
type OBSProcessInfo struct {
	PID     int
	ExePath string
	Args    []string
}

// FindOBSExecutable locates the OBS Studio binary on non-Windows systems.
func FindOBSExecutable() string {
	if p, err := exec.LookPath("obs"); err == nil {
		return p
	}
	if runtime.GOOS == "darwin" {
		const app = "/Applications/OBS.app/Contents/MacOS/OBS"
		if info, err := os.Stat(app); err == nil && !info.IsDir() {
			return app
		}
	}
	return ""
}

// RunningOBSProcess is not implemented outside Windows.
func RunningOBSProcess() (OBSProcessInfo, bool) {
	return OBSProcessInfo{}, false
}

// GracefulCloseOBS asks OBS to exit with SIGTERM and waits up to timeout without force-killing.
func GracefulCloseOBS(ctx context.Context, timeout time.Duration) error {
	if !IsOBSRunning() {
		return nil
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	_ = exec.Command("pkill", "-TERM", "-x", "obs").Run()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !IsOBSRunning() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	if !IsOBSRunning() {
		return nil
	}
	return errors.New("OBS Studio did not close within 15 seconds. It may be live streaming or showing a prompt on the cab PC.")
}

// LaunchOBS starts OBS detached from the current process group.
func LaunchOBS(exePath string, args []string) error {
	exePath = strings.TrimSpace(exePath)
	if exePath == "" {
		return errors.New("OBS Studio executable was not found")
	}
	cmd := exec.Command(exePath, args...)
	cmd.Dir = filepath.Dir(exePath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("launch OBS Studio: %w", err)
	}
	_ = cmd.Process.Release()
	return nil
}
