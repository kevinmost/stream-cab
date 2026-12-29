//go:build windows

package media

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows/registry"
)

// WingetAvailable reports whether winget.exe can be run on this Windows machine.
func WingetAvailable() bool {
	_, err := exec.LookPath("winget")
	return err == nil
}

// ResolveFFmpegPaths locates ffmpeg and ffprobe using configured names/paths, refreshed
// User/Machine registry PATH entries, and common winget install locations.
func ResolveFFmpegPaths(configuredFFmpeg, configuredFFprobe string) (ffmpegBin, ffprobeBin string, ok bool) {
	if configuredFFmpeg == "" {
		configuredFFmpeg = "ffmpeg"
	}
	if configuredFFprobe == "" {
		configuredFFprobe = "ffprobe"
	}
	ffmpegBin, _ = exec.LookPath(configuredFFmpeg)
	ffprobeBin, _ = exec.LookPath(configuredFFprobe)
	if ffmpegBin != "" {
		return ffmpegBin, ffprobeBin, true
	}

	dirs := windowsFFmpegCandidateDirs()
	if ff := findExeInDirs("ffmpeg.exe", dirs); ff != "" {
		ffmpegBin = ff
		if fp := findExeInDirs("ffprobe.exe", dirs); fp != "" {
			ffprobeBin = fp
		} else if fp, err := exec.LookPath(configuredFFprobe); err == nil {
			ffprobeBin = fp
		}
		return ffmpegBin, ffprobeBin, true
	}
	return "", ffprobeBin, false
}

func windowsFFmpegCandidateDirs() []string {
	var dirs []string
	appendPath := func(raw string) {
		for _, part := range strings.Split(raw, ";") {
			p := strings.TrimSpace(part)
			if p != "" {
				dirs = append(dirs, p)
			}
		}
	}

	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`, registry.QUERY_VALUE); err == nil {
		if v, _, err := k.GetStringValue("Path"); err == nil {
			appendPath(v)
		}
		_ = k.Close()
	}
	if k, err := registry.OpenKey(registry.CURRENT_USER, `Environment`, registry.QUERY_VALUE); err == nil {
		if v, _, err := k.GetStringValue("Path"); err == nil {
			appendPath(v)
		}
		_ = k.Close()
	}

	if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
		dirs = append(dirs, filepath.Join(local, "Microsoft", "WinGet", "Links"))
		matches, _ := filepath.Glob(filepath.Join(local, "Microsoft", "WinGet", "Packages", "Gyan.FFmpeg*", "*", "bin"))
		dirs = append(dirs, matches...)
	}
	return dirs
}

func findExeInDirs(name string, dirs []string) string {
	for _, dir := range dirs {
		cand := filepath.Join(dir, name)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
	}
	return ""
}
