package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	// ClipThumbnailWidth is the pixel width of generated clip preview JPEGs.
	ClipThumbnailWidth = 640
	// Song clips are padded 5s past the last result-screen sighting (songTail in gamedetect),
	// so seeking 6s before the end usually captures the score screen when its time is unknown.
	clipThumbnailEndOffset = 6 * time.Second
	clipThumbnailTimeout   = 15 * time.Second
)

// ClipThumbnailPath returns the safe absolute path for a clip's JPEG thumbnail inside clipsDir.
func (m *DVRManager) ClipThumbnailPath(clipID string) string {
	safeID := safeClipID(clipID)
	if safeID == "" || m.clipsDir == "" {
		return ""
	}
	return filepath.Join(m.clipsDir, safeID+".jpg")
}

// EnsureClipThumbnail extracts a 640px-wide JPEG thumbnail at <ClipsDir>/<clipID>.jpg from mp4Path.
// It uses the frame at atSec. If atSec is 0 or has no frame, it seeks ~6s before the clip end (or
// mid-clip for shorter clips), and falls back to mid-clip.
func (m *DVRManager) EnsureClipThumbnail(ctx context.Context, clipID, mp4Path string, durationSec, atSec float64) (string, error) {
	safeID := safeClipID(clipID)
	if safeID == "" {
		return "", errors.New("invalid clip ID")
	}
	ffmpegPath, _ := m.ffmpegPaths()
	ffmpegBin, err := exec.LookPath(ffmpegPath)
	if err != nil {
		return "", fmt.Errorf("ffmpeg not available for clip thumbnail: %w", err)
	}
	if err := os.MkdirAll(m.clipsDir, 0o755); err != nil {
		return "", fmt.Errorf("create clips dir: %w", err)
	}

	thumbCtx, cancel := context.WithTimeout(ctx, clipThumbnailTimeout)
	defer cancel()

	var seeks []float64
	if durationSec > clipThumbnailEndOffset.Seconds() {
		seeks = []float64{durationSec - clipThumbnailEndOffset.Seconds(), durationSec / 2}
	} else if durationSec > 0 {
		seeks = []float64{durationSec / 2, 0}
	} else {
		seeks = []float64{0}
	}
	if atSec > 0 {
		seeks = append([]float64{atSec}, seeks...)
	}

	thumbPath := filepath.Join(m.clipsDir, safeID+".jpg")
	tmpPath := filepath.Join(m.clipsDir, safeID+".tmp.jpg")

	var lastErr error
	for _, seek := range seeks {
		_ = os.Remove(tmpPath)
		cmd := exec.CommandContext(thumbCtx, ffmpegBin,
			"-y", "-hide_banner", "-loglevel", "error",
			"-ss", fmt.Sprintf("%.3f", seek),
			"-i", mp4Path,
			"-frames:v", "1",
			"-vf", fmt.Sprintf("scale=%d:-2", ClipThumbnailWidth),
			"-q:v", "5",
			tmpPath,
		)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			lastErr = fmt.Errorf("ffmpeg clip thumbnail: %w (%s)", err, strings.TrimSpace(stderr.String()))
			_ = os.Remove(tmpPath)
			continue
		}
		info, statErr := os.Stat(tmpPath)
		if statErr != nil || info.Size() <= 0 {
			lastErr = errors.New("ffmpeg produced an empty clip thumbnail")
			_ = os.Remove(tmpPath)
			continue
		}
		if err := os.Rename(tmpPath, thumbPath); err != nil {
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("finalize clip thumbnail: %w", err)
		}
		return thumbPath, nil
	}
	return "", lastErr
}
