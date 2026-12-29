//go:build windows

package obs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows/registry"
)

const createNewProcessGroup = 0x00000200

// OBSProcessInfo describes a running OBS Studio process.
type OBSProcessInfo struct {
	PID     int
	ExePath string
	Args    []string
}

// FindOBSExecutable locates obs64.exe on Windows by checking the registry and standard install
// directories (avoiding spawning PowerShell for process inspection).
func FindOBSExecutable() string {
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\OBS Studio`, registry.QUERY_VALUE); err == nil {
		if dir, _, err := k.GetStringValue(""); err == nil && strings.TrimSpace(dir) != "" {
			cand := filepath.Join(strings.TrimSpace(dir), "bin", "64bit", "obs64.exe")
			if fileExists(cand) {
				_ = k.Close()
				return cand
			}
		}
		_ = k.Close()
	}
	var roots []string
	for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)"} {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			roots = append(roots, filepath.Join(v, "obs-studio"))
		}
	}
	if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
		roots = append(roots, filepath.Join(local, "Programs", "obs-studio"))
	}
	for _, root := range roots {
		cand := filepath.Join(root, "bin", "64bit", "obs64.exe")
		if fileExists(cand) {
			return cand
		}
	}
	return ""
}

// RunningOBSProcess captures the first running obs64.exe process's PID, executable path, and arguments.
func RunningOBSProcess() (OBSProcessInfo, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	script := `Get-CimInstance Win32_Process -Filter "Name='obs64.exe'" | Select-Object -First 1 ProcessId,ExecutablePath,CommandLine | ConvertTo-Json -Compress`
	out, err := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script).Output()
	if err != nil {
		return OBSProcessInfo{}, false
	}
	raw := strings.TrimSpace(string(out))
	if raw == "" || raw == "null" {
		return OBSProcessInfo{}, false
	}
	var doc struct {
		ProcessId      int    `json:"ProcessId"`
		ExecutablePath string `json:"ExecutablePath"`
		CommandLine    string `json:"CommandLine"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil || doc.ProcessId <= 0 {
		return OBSProcessInfo{}, false
	}
	parts := splitWindowsCommandLine(doc.CommandLine)
	var args []string
	if len(parts) > 1 {
		args = parts[1:]
	}
	return OBSProcessInfo{
		PID:     doc.ProcessId,
		ExePath: strings.TrimSpace(doc.ExecutablePath),
		Args:    args,
	}, true
}

// GracefulCloseOBS asks OBS Studio windows to close normally and waits up to timeout.
// It never force-kills obs64.exe.
func GracefulCloseOBS(ctx context.Context, timeout time.Duration) error {
	if !IsOBSRunning() {
		return nil
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	psCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	_ = exec.CommandContext(psCtx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
		`Get-Process -Name obs64 -ErrorAction SilentlyContinue | ForEach-Object { [void]$_.CloseMainWindow() }`).Run()
	cancel()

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

// LaunchOBS starts OBS Studio detached with its working directory set to the executable's folder
// so locale and plugin assets resolve cleanly.
func LaunchOBS(exePath string, args []string) error {
	exePath = strings.TrimSpace(exePath)
	if exePath == "" {
		return errors.New("OBS Studio executable was not found")
	}
	cmd := exec.Command(exePath, args...)
	cmd.Dir = filepath.Dir(exePath)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewProcessGroup}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("launch OBS Studio: %w", err)
	}
	_ = cmd.Process.Release()
	return nil
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func splitWindowsCommandLine(s string) []string {
	var args []string
	var cur strings.Builder
	inQuote := false
	tokenStarted := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch ch {
		case '"':
			tokenStarted = true
			if inQuote && i+1 < len(s) && s[i+1] == '"' {
				cur.WriteByte('"')
				i++
			} else {
				inQuote = !inQuote
			}
		case ' ', '\t':
			if inQuote {
				cur.WriteByte(ch)
			} else if tokenStarted {
				args = append(args, cur.String())
				cur.Reset()
				tokenStarted = false
			}
		default:
			tokenStarted = true
			cur.WriteByte(ch)
		}
	}
	if tokenStarted {
		args = append(args, cur.String())
	}
	return args
}
