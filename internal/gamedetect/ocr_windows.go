//go:build windows

package gamedetect

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

const belowNormalPriorityClass = 0x00004000

type ocrWorker struct {
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stdout     *bufio.Reader
	scriptPath string
	done       chan struct{}
}

type windowsOCREngine struct {
	mu     sync.Mutex
	worker *ocrWorker
}

// NewSystemOCR returns an offline OCR engine backed by a persistent Windows.Media.Ocr worker.
func NewSystemOCR() OCREngine {
	return &windowsOCREngine{}
}

const windowsOCRWorkerScript = `
$ErrorActionPreference = 'Stop'
[Console]::InputEncoding = [System.Text.UTF8Encoding]::new($false)
[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)
$OutputEncoding = [System.Text.UTF8Encoding]::new($false)

Add-Type -AssemblyName System.Runtime.WindowsRuntime
$null = [Windows.Storage.StorageFile,Windows.Storage,ContentType=WindowsRuntime]
$null = [Windows.Storage.Streams.IRandomAccessStream,Windows.Storage.Streams,ContentType=WindowsRuntime]
$null = [Windows.Graphics.Imaging.BitmapDecoder,Windows.Graphics.Imaging,ContentType=WindowsRuntime]
$null = [Windows.Graphics.Imaging.SoftwareBitmap,Windows.Graphics.Imaging,ContentType=WindowsRuntime]
$null = [Windows.Media.Ocr.OcrEngine,Windows.Media.Ocr,ContentType=WindowsRuntime]
$null = [Windows.Media.Ocr.OcrResult,Windows.Media.Ocr,ContentType=WindowsRuntime]

$asTaskGeneric = ([System.WindowsRuntimeSystemExtensions].GetMethods() | Where-Object {
  $_.Name -eq 'AsTask' -and $_.GetParameters().Count -eq 1 -and $_.GetParameters()[0].ParameterType.Name -eq 'IAsyncOperation` + "`" + `1'
})[0]

Function Await($WinRtTask, $ResultType) {
  $asTask = $asTaskGeneric.MakeGenericMethod($ResultType)
  $netTask = $asTask.Invoke($null, @($WinRtTask))
  $netTask.Wait(-1) | Out-Null
  return $netTask.Result
}

$engine = [Windows.Media.Ocr.OcrEngine]::TryCreateFromUserProfileLanguages()

while ($true) {
  $dir = [Console]::In.ReadLine()
  if ([string]::IsNullOrEmpty($dir)) {
    break
  }
  try {
    if ($null -eq $engine) {
      Write-Output '{"ok":true,"results":{}}'
      [Console]::Out.Flush()
      continue
    }
    $results = @{}
    Get-ChildItem -Path $dir -Filter '*.png' | ForEach-Object {
      $key = [System.IO.Path]::GetFileNameWithoutExtension($_.Name)
      $file = Await ([Windows.Storage.StorageFile]::GetFileFromPathAsync($_.FullName)) ([Windows.Storage.StorageFile])
      $stream = Await ($file.OpenAsync([Windows.Storage.FileAccessMode]::Read)) ([Windows.Storage.Streams.IRandomAccessStream])
      $bitmap = $null
      try {
        $decoder = Await ([Windows.Graphics.Imaging.BitmapDecoder]::CreateAsync($stream)) ([Windows.Graphics.Imaging.BitmapDecoder])
        $bitmap = Await ($decoder.GetSoftwareBitmapAsync()) ([Windows.Graphics.Imaging.SoftwareBitmap])
        $ocrRes = Await ($engine.RecognizeAsync($bitmap)) ([Windows.Media.Ocr.OcrResult])
        $results[$key] = $ocrRes.Text
      } finally {
        if ($null -ne $bitmap) { $bitmap.Dispose() }
        $stream.Dispose()
      }
    }
    @{ ok = $true; results = $results } | ConvertTo-Json -Compress -Depth 4
    [Console]::Out.Flush()
  } catch {
    @{ ok = $false; error = $_.Exception.Message } | ConvertTo-Json -Compress
    [Console]::Out.Flush()
  }
}
`

type ocrWorkerResponse struct {
	OK      bool              `json:"ok"`
	Results map[string]string `json:"results"`
	Error   string            `json:"error"`
}

func (e *windowsOCREngine) startWorkerLocked() (*ocrWorker, error) {
	f, err := os.CreateTemp("", "stream-cab-ocr-worker-*.ps1")
	if err != nil {
		return nil, fmt.Errorf("create ocr worker script: %w", err)
	}
	scriptPath := f.Name()
	if _, err := f.WriteString(windowsOCRWorkerScript); err != nil {
		_ = f.Close()
		_ = os.Remove(scriptPath)
		return nil, fmt.Errorf("write ocr worker script: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(scriptPath)
		return nil, fmt.Errorf("close ocr worker script: %w", err)
	}

	cmd := exec.Command("powershell.exe",
		"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-WindowStyle", "Hidden",
		"-File", scriptPath,
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: belowNormalPriorityClass,
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = os.Remove(scriptPath)
		return nil, fmt.Errorf("ocr worker stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		_ = os.Remove(scriptPath)
		return nil, fmt.Errorf("ocr worker stdout: %w", err)
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = os.Remove(scriptPath)
		return nil, fmt.Errorf("start windows ocr worker: %w", err)
	}

	w := &ocrWorker{
		cmd:        cmd,
		stdin:      stdin,
		stdout:     bufio.NewReader(stdout),
		scriptPath: scriptPath,
		done:       make(chan struct{}),
	}
	go func() {
		defer close(w.done)
		_ = cmd.Wait()
	}()
	e.worker = w
	return w, nil
}

func (e *windowsOCREngine) resetWorkerLocked() {
	w := e.worker
	if w == nil {
		return
	}
	e.worker = nil
	_ = w.stdin.Close()
	if w.cmd.Process != nil {
		_ = w.cmd.Process.Kill()
	}
	<-w.done
	_ = os.Remove(w.scriptPath)
}

func (e *windowsOCREngine) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.resetWorkerLocked()
	return nil
}

func (e *windowsOCREngine) runBatchLocked(ctx context.Context, dir string) (map[string]string, bool, error) {
	if e.worker == nil {
		if _, err := e.startWorkerLocked(); err != nil {
			return nil, false, err
		}
	}
	w := e.worker
	if _, err := io.WriteString(w.stdin, dir+"\n"); err != nil {
		e.resetWorkerLocked()
		return nil, true, fmt.Errorf("write to windows ocr worker: %w", err)
	}

	type readResult struct {
		line string
		err  error
	}
	ch := make(chan readResult, 1)
	go func() {
		line, err := w.stdout.ReadString('\n')
		ch <- readResult{line: line, err: err}
	}()

	select {
	case <-ctx.Done():
		e.resetWorkerLocked()
		<-ch
		return nil, false, ctx.Err()
	case res := <-ch:
		if res.err != nil {
			e.resetWorkerLocked()
			return nil, true, fmt.Errorf("read from windows ocr worker: %w", res.err)
		}
		raw := strings.TrimSpace(res.line)
		if raw == "" {
			e.resetWorkerLocked()
			return nil, true, errors.New("windows ocr worker returned empty output")
		}
		var out ocrWorkerResponse
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			e.resetWorkerLocked()
			return nil, true, fmt.Errorf("decode windows ocr output %q: %w", raw, err)
		}
		if !out.OK {
			return nil, false, fmt.Errorf("windows ocr: %s", out.Error)
		}
		if out.Results == nil {
			return map[string]string{}, false, nil
		}
		return out.Results, false, nil
	}
}

func (e *windowsOCREngine) RecognizeBatch(ctx context.Context, images map[string]image.Image) (map[string]string, error) {
	if len(images) == 0 {
		return map[string]string{}, nil
	}
	dir, err := os.MkdirTemp("", "stream-cab-ocr-*")
	if err != nil {
		return nil, fmt.Errorf("create ocr temp dir: %w", err)
	}
	defer os.RemoveAll(dir)

	for key, img := range images {
		if img == nil {
			continue
		}
		p := filepath.Join(dir, key+".png")
		f, err := os.Create(p)
		if err != nil {
			return nil, fmt.Errorf("create ocr crop %s: %w", key, err)
		}
		encErr := png.Encode(f, img)
		closeErr := f.Close()
		if encErr != nil {
			return nil, fmt.Errorf("encode ocr crop %s: %w", key, encErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close ocr crop %s: %w", key, closeErr)
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	results, retry, err := e.runBatchLocked(ctx, dir)
	if err != nil && retry && ctx.Err() == nil {
		results, _, err = e.runBatchLocked(ctx, dir)
	}
	return results, err
}
