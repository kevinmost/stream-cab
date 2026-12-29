//go:build !windows

package media

import "os/exec"

// WingetAvailable reports whether winget can be run (always false outside Windows).
func WingetAvailable() bool {
	return false
}

// ResolveFFmpegPaths locates ffmpeg and ffprobe using exec.LookPath.
func ResolveFFmpegPaths(configuredFFmpeg, configuredFFprobe string) (ffmpegBin, ffprobeBin string, ok bool) {
	if configuredFFmpeg == "" {
		configuredFFmpeg = "ffmpeg"
	}
	if configuredFFprobe == "" {
		configuredFFprobe = "ffprobe"
	}
	ffmpegBin, _ = exec.LookPath(configuredFFmpeg)
	ffprobeBin, _ = exec.LookPath(configuredFFprobe)
	return ffmpegBin, ffprobeBin, ffmpegBin != ""
}
