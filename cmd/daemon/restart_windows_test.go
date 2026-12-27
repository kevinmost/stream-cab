//go:build windows

package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPrepareRestartRejectsEmptyTaskName(t *testing.T) {
	finish, err := prepareRestart("", func() {
		t.Error("stop must not be called")
	}, slog.New(slog.DiscardHandler))
	if err == nil {
		t.Fatal("prepareRestart with empty task name succeeded, want error")
	}
	if finish != nil {
		t.Fatal("expected nil finish func on error")
	}
}

func TestPrepareRestartRejectsMissingTask(t *testing.T) {
	missing := fmt.Sprintf("StreamCab-Missing-%d", time.Now().UnixNano())
	finish, err := prepareRestart(missing, func() {
		t.Error("stop must not be called")
	}, slog.New(slog.DiscardHandler))
	if err == nil {
		t.Fatalf("prepareRestart with missing task %q succeeded, want error", missing)
	}
	if finish != nil {
		t.Fatal("expected nil finish func on error")
	}
}

// TestWindowsScheduledTaskRestart runs one real restart through Windows Task Scheduler.
// Gated behind an env var because the restart helper kills every stream-cab-daemon.exe process,
// so this must only run on a disposable GitHub-hosted runner (never a self-hosted or cab PC).
func TestWindowsScheduledTaskRestart(t *testing.T) {
	if os.Getenv("STREAM_CAB_RUN_WINDOWS_RESTART_E2E") != "1" {
		t.Skip("set STREAM_CAB_RUN_WINDOWS_RESTART_E2E=1 on a disposable GitHub-hosted Windows runner")
	}

	tmpDir := t.TempDir()
	exePath := filepath.Join(tmpDir, "stream-cab-daemon.exe")
	dataDir := filepath.Join(tmpDir, "data")
	logPath := filepath.Join(dataDir, "daemon.log")
	cfgPath := filepath.Join(tmpDir, "daemon.json")
	taskName := fmt.Sprintf("StreamCab-CI-Restart-%d", time.Now().UnixNano())

	build := exec.Command("go", "build", "-o", exePath, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build stream-cab-daemon.exe: %v\n%s", err, out)
	}

	var (
		mu             sync.Mutex
		cmdAccepted    bool
		initialExited  bool
		restartedOnce  bool
	)
	firstHB := make(chan struct{})
	runningCh := make(chan struct{})
	doneCh := make(chan struct{})
	failedCh := make(chan string, 4)
	restartedHB := make(chan struct{})
	var firstHBOnce, runningOnce, doneOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/daemon/v1/heartbeat":
			firstHBOnce.Do(func() { close(firstHB) })
			mu.Lock()
			sendCmd := !cmdAccepted
			afterExit := initialExited
			notifyRestart := afterExit && !restartedOnce
			if notifyRestart {
				restartedOnce = true
			}
			mu.Unlock()
			if notifyRestart {
				close(restartedHB)
			}
			pending := []map[string]any{}
			if sendCmd {
				pending = append(pending, map[string]any{
					"id":   "restart-e2e",
					"type": "restart",
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cab_id":           "win-e2e",
				"next_poll_sec":    1,
				"pending_commands": pending,
			})
		case "/daemon/v1/commands/restart-e2e/result":
			var report struct {
				Status       string `json:"status"`
				StatusDetail string `json:"status_detail"`
				ErrorMessage string `json:"error_message"`
			}
			_ = json.NewDecoder(r.Body).Decode(&report)
			switch report.Status {
			case "running":
				mu.Lock()
				cmdAccepted = true
				mu.Unlock()
				runningOnce.Do(func() { close(runningCh) })
			case "done":
				doneOnce.Do(func() { close(doneCh) })
			case "failed":
				failedCh <- fmt.Sprintf("%s / %s", report.StatusDetail, report.ErrorMessage)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	cfgBytes, err := json.Marshal(map[string]any{
		"server_url":           srv.URL,
		"cab_token":            "win-e2e-token",
		"data_dir":             dataDir,
		"obs_ws_url":           "ws://127.0.0.1:1",
		"auto_start_recording": false,
	})
	if err != nil {
		t.Fatalf("marshal daemon.json: %v", err)
	}
	if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
		t.Fatalf("write daemon.json: %v", err)
	}

	// Register the task the same way scripts/install-daemon.ps1 does (conhost.exe --headless, Interactive logon).
	registerScript := `
$ErrorActionPreference = "Stop"
$Conhost = "$env:SystemRoot\System32\conhost.exe"
$CurrentUserId = "$env:USERDOMAIN\$env:USERNAME"
$Principal = New-ScheduledTaskPrincipal -UserId $CurrentUserId -LogonType Interactive -RunLevel Limited
$Arg = '--headless "{0}" --config "{1}" --task-name "{2}" --disable-auto-sync' -f $env:TEST_EXE, $env:TEST_CFG, $env:TEST_TASK
$Action = New-ScheduledTaskAction -Execute $Conhost -Argument $Arg -WorkingDirectory $env:TEST_DIR
$Settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit ([TimeSpan]::Zero) -StartWhenAvailable -Hidden
Register-ScheduledTask -TaskName $env:TEST_TASK -Action $Action -Principal $Principal -Settings $Settings -Force | Out-Null
`
	reg := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", registerScript)
	reg.Env = append(os.Environ(),
		"TEST_EXE="+exePath,
		"TEST_CFG="+cfgPath,
		"TEST_TASK="+taskName,
		"TEST_DIR="+tmpDir,
	)
	if out, err := reg.CombinedOutput(); err != nil {
		t.Fatalf("register scheduled task %q: %v\n%s", taskName, err, out)
	}

	t.Cleanup(func() {
		if t.Failed() {
			infoCmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command",
				`Get-ScheduledTaskInfo -TaskName $env:TEST_TASK | Format-List; Get-ScheduledTask -TaskName $env:TEST_TASK | Select-Object State | Format-List`)
			infoCmd.Env = append(os.Environ(), "TEST_TASK="+taskName)
			if out, err := infoCmd.CombinedOutput(); err == nil {
				t.Logf("Scheduled task info:\n%s", out)
			}
			if raw, err := os.ReadFile(logPath); err == nil {
				t.Logf("daemon.log:\n%s", raw)
			}
		}
		_ = exec.Command("schtasks", "/End", "/TN", taskName).Run()
		_ = exec.Command("schtasks", "/Delete", "/TN", taskName, "/F").Run()
		_ = exec.Command("taskkill", "/F", "/IM", "stream-cab-daemon.exe").Run()
		// Let Windows release file handles on stream-cab-daemon.exe and daemon.log before t.TempDir cleanup.
		time.Sleep(500 * time.Millisecond)
	})

	proc := exec.Command(exePath, "--config", cfgPath, "--task-name", taskName, "--disable-auto-sync")
	proc.Dir = tmpDir
	if err := proc.Start(); err != nil {
		t.Fatalf("start initial daemon: %v", err)
	}
	exited := make(chan error, 1)
	go func() {
		err := proc.Wait()
		mu.Lock()
		initialExited = true
		mu.Unlock()
		exited <- err
	}()

	select {
	case <-firstHB:
	case msg := <-failedCh:
		t.Fatalf("restart command failed: %s", msg)
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for initial daemon heartbeat")
	}

	select {
	case <-runningCh:
	case msg := <-failedCh:
		t.Fatalf("restart command failed before running: %s", msg)
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for running report")
	}

	select {
	case <-doneCh:
	case msg := <-failedCh:
		t.Fatalf("restart command failed during prepare: %s", msg)
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for done report")
	}

	select {
	case <-exited:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for initial daemon process to exit")
	}

	select {
	case <-restartedHB:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for restarted daemon heartbeat from Windows Task Scheduler")
	}

	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read daemon.log: %v", err)
	}
	if starts := strings.Count(string(rawLog), "Stream Cab Daemon started"); starts < 2 {
		t.Fatalf("daemon.log recorded %d starts, want at least 2\n%s", starts, rawLog)
	}
}
