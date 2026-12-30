//go:build windows

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/kevinmost/stream-cab/internal/media"
)

const (
	defaultInstallDir = `C:\stream-cab-daemon`
	daemonExeName     = "stream-cab-daemon.exe"
	daemonTaskName    = "StreamCab-Daemon"
)

// registerTask runs the daemon without a window when its user logs on. It must
// run as that user, who alone can read the secrets that pairing saved. Paths
// come from the environment, so that they need no quoting.
const registerTask = `$ErrorActionPreference = "Stop"
$user = "$env:USERDOMAIN\$env:USERNAME"
$action = New-ScheduledTaskAction -Execute "$env:SystemRoot\System32\conhost.exe" -Argument ('--headless "' + $env:STREAM_CAB_EXE + '"') -WorkingDirectory $env:STREAM_CAB_DIR
$trigger = New-ScheduledTaskTrigger -AtLogOn -User $user
$principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited
$settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1) -StartWhenAvailable -Hidden
Register-ScheduledTask -TaskName $env:STREAM_CAB_TASK -Action $action -Trigger $trigger -Principal $principal -Settings $settings -Description "Stream Cab Daemon" -Force | Out-Null
Start-ScheduledTask -TaskName $env:STREAM_CAB_TASK`

// installService copies this program into the current folder, gets FFmpeg, and
// starts the daemon as a scheduled task.
func installService(ctx context.Context, out io.Writer) error {
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	exe := filepath.Join(dir, daemonExeName)

	stopDaemon()
	if err := copySelf(exe); err != nil {
		return fmt.Errorf("copy the daemon to %s: %w", exe, err)
	}

	if _, _, ok := media.ResolveFFmpegPaths("ffmpeg", "ffprobe"); !ok {
		// The Admin page can install it later, so a failure here is not fatal.
		if !media.WingetAvailable() {
			fmt.Fprintln(out, "FFmpeg is missing and winget is unavailable. Install FFmpeg later.")
		} else {
			fmt.Fprintln(out, "Installing FFmpeg. This can take a few minutes...")
			cmd := exec.CommandContext(ctx, "winget", "install", "--id", "Gyan.FFmpeg", "--exact", "--silent",
				"--accept-package-agreements", "--accept-source-agreements")
			cmd.Stdout, cmd.Stderr = out, out
			if err := cmd.Run(); err != nil {
				fmt.Fprintf(out, "FFmpeg did not install (%v). Install it later from the Admin page.\n", err)
			}
		}
	}

	user := os.Getenv("USERDOMAIN") + `\` + os.Getenv("USERNAME")
	if msg, err := exec.CommandContext(ctx, "icacls", filepath.Join(dir, "data-daemon"), "/inheritance:r",
		"/grant:r", user+":(OI)(CI)F", "SYSTEM:(OI)(CI)F").CombinedOutput(); err != nil {
		fmt.Fprintf(out, "Could not restrict the data folder: %v: %s\n", err, strings.TrimSpace(string(msg)))
	}

	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", registerTask)
	cmd.Env = append(os.Environ(), "STREAM_CAB_EXE="+exe, "STREAM_CAB_DIR="+dir, "STREAM_CAB_TASK="+daemonTaskName)
	if msg, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("register the startup task: %w: %s", err, strings.TrimSpace(string(msg)))
	}
	return nil
}

// stopDaemon stops an earlier install, so that its program can be replaced.
func stopDaemon() {
	_ = exec.Command("schtasks", "/End", "/TN", daemonTaskName).Run()
	_ = exec.Command("taskkill", "/F", "/FI", fmt.Sprintf("PID ne %d", os.Getpid()), "/IM", daemonExeName).Run()
}

func copySelf(dst string) error {
	src, err := os.Executable()
	if err != nil {
		return err
	}
	if strings.EqualFold(src, dst) {
		return nil
	}
	raw, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	tmp := dst + ".download"
	if err := os.WriteFile(tmp, raw, 0o755); err != nil {
		return err
	}
	// Windows holds a stopped program's file for a moment.
	for attempt := 0; ; attempt++ {
		if err = os.Rename(tmp, dst); err == nil {
			break
		}
		if attempt == 20 {
			return err
		}
		time.Sleep(250 * time.Millisecond)
	}
	// Records of an earlier update would roll this copy back.
	_ = os.Remove(dst + ".pending.json")
	_ = os.Remove(dst + ".rolledback.json")
	return nil
}
