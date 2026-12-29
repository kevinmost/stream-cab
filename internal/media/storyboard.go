package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	// SpriteTileWidth is the pixel width of each compact filmstrip sprite tile.
	SpriteTileWidth = 240
	// SpriteTileHeight is the pixel height of each compact filmstrip sprite tile (even for yuv420p).
	SpriteTileHeight = 136
	// SpriteCols is the fixed number of thumbnail columns per sprite sheet.
	SpriteCols = 10
	// SpriteIntervalSec is the sampling interval in seconds between consecutive tiles.
	SpriteIntervalSec = 5
	// SpriteMaxFrames caps the number of tiles generated for a single chunk.
	SpriteMaxFrames = 180
)

// StoryboardResult describes a cached 240x136 filmstrip JPEG sprite sheet under SpritesDir.
type StoryboardResult struct {
	Path        string `json:"path"`
	Filename    string `json:"filename"`
	Cols        int    `json:"cols"`
	Rows        int    `json:"rows"`
	TileW       int    `json:"tile_w"`
	TileH       int    `json:"tile_h"`
	IntervalSec int    `json:"interval_sec"`
	Frames      int    `json:"frames"`
}

type spriteSidecarMeta struct {
	Cols        int `json:"cols"`
	Rows        int `json:"rows"`
	TileW       int `json:"tile_w"`
	TileH       int `json:"tile_h"`
	IntervalSec int `json:"interval_sec"`
	Frames      int `json:"frames"`
}

// ComputeStoryboardGrid returns the frame count, column count (always SpriteCols), and row count
// for a chunk of durationSec seconds sampled every SpriteIntervalSec seconds.
func ComputeStoryboardGrid(durationSec float64) (frames, cols, rows int) {
	frames = int(math.Ceil(durationSec / float64(SpriteIntervalSec)))
	if frames < 1 {
		frames = 1
	}
	if frames > SpriteMaxFrames {
		frames = SpriteMaxFrames
	}
	cols = SpriteCols
	rows = int(math.Ceil(float64(frames) / float64(cols)))
	if rows < 1 {
		rows = 1
	}
	return frames, cols, rows
}

func readCachedSprite(spritePath, metaPath string, fallbackFrames, fallbackCols, fallbackRows int) (StoryboardResult, bool) {
	info, err := os.Stat(spritePath)
	if err != nil || info.Size() <= 0 {
		return StoryboardResult{}, false
	}
	res := StoryboardResult{
		Path:        spritePath,
		Filename:    filepath.Base(spritePath),
		Cols:        fallbackCols,
		Rows:        fallbackRows,
		TileW:       SpriteTileWidth,
		TileH:       SpriteTileHeight,
		IntervalSec: SpriteIntervalSec,
		Frames:      fallbackFrames,
	}
	if raw, err := os.ReadFile(metaPath); err == nil {
		var meta spriteSidecarMeta
		if json.Unmarshal(raw, &meta) == nil && meta.Cols > 0 && meta.Rows > 0 && meta.Frames > 0 {
			res.Cols = meta.Cols
			res.Rows = meta.Rows
			res.TileW = meta.TileW
			res.TileH = meta.TileH
			res.IntervalSec = meta.IntervalSec
			res.Frames = meta.Frames
		}
	}
	return res, true
}

// EnsureStoryboard generates and caches a compact 240x136 filmstrip JPEG under SpritesDir.
// It tries fast keyframe-only decoding (-skip_frame nokey) first and falls back once to full
// decoding if the first attempt fails or produces an empty sheet.
func (m *DVRManager) EnsureStoryboard(ctx context.Context, chunk DVRChunk) (StoryboardResult, error) {
	safeID := safeClipID(chunk.ID)
	if safeID == "" {
		return StoryboardResult{}, errors.New("invalid chunk ID")
	}

	dur := chunk.DurationSec
	if dur <= 0 {
		dur = 300
	}
	frames, cols, rows := ComputeStoryboardGrid(dur)
	spritePath := filepath.Join(m.spritesDir, safeID+".jpg")
	metaPath := filepath.Join(m.spritesDir, safeID+".jpg.json")

	if cached, ok := readCachedSprite(spritePath, metaPath, frames, cols, rows); ok {
		return cached, nil
	}

	unlock := m.lockKey("sprite:" + safeID)
	defer unlock()

	if cached, ok := readCachedSprite(spritePath, metaPath, frames, cols, rows); ok {
		return cached, nil
	}

	return m.renderStoryboard(ctx, safeID, chunk.Path, dur, spritePath, metaPath)
}

// GenerateLiveStoryboard writes a fresh 240x136 filmstrip JPEG for an actively growing recording
// or live-edge source without using a stale cached file.
func (m *DVRManager) GenerateLiveStoryboard(ctx context.Context, spriteID, srcPath string, durationSec float64) (StoryboardResult, error) {
	safeID := safeClipID(spriteID)
	if safeID == "" {
		return StoryboardResult{}, errors.New("invalid live sprite ID")
	}
	unlock := m.lockKey("sprite:" + safeID)
	defer unlock()

	spritePath := filepath.Join(m.spritesDir, safeID+".jpg")
	metaPath := filepath.Join(m.spritesDir, safeID+".jpg.json")
	return m.renderStoryboard(ctx, safeID, srcPath, durationSec, spritePath, metaPath)
}

func (m *DVRManager) renderStoryboard(ctx context.Context, safeID, srcPath string, dur float64, spritePath, metaPath string) (StoryboardResult, error) {
	if dur <= 0 {
		dur = 5
	}
	frames, cols, rows := ComputeStoryboardGrid(dur)

	ffmpegPath, _ := m.ffmpegPaths()
	ffmpegBin, err := exec.LookPath(ffmpegPath)
	if err != nil {
		return StoryboardResult{}, fmt.Errorf("ffmpeg not available for storyboards: %w", err)
	}
	if err := os.MkdirAll(m.spritesDir, 0o755); err != nil {
		return StoryboardResult{}, fmt.Errorf("create sprites dir: %w", err)
	}

	tmpPath := filepath.Join(m.spritesDir, safeID+".tmp.jpg")
	filter := buildFilmstripFilter(cols, rows)

	attempts := [][]string{
		{
			"-y", "-hide_banner", "-loglevel", "error", "-threads", "2",
			"-skip_frame", "nokey", "-i", srcPath,
			"-vf", filter,
			"-fps_mode", "vfr", "-threads", "1", "-strict", "unofficial", "-update", "1", "-frames:v", "1", "-q:v", "7", tmpPath,
		},
		{
			"-y", "-hide_banner", "-loglevel", "error", "-threads", "2",
			"-i", srcPath,
			"-vf", filter,
			"-fps_mode", "vfr", "-threads", "1", "-strict", "unofficial", "-update", "1", "-frames:v", "1", "-q:v", "7", tmpPath,
		},
	}

	var lastErr error
	for _, args := range attempts {
		_ = os.Remove(tmpPath)
		cmd := exec.CommandContext(ctx, ffmpegBin, args...)
		setLowPriority(cmd)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			lastErr = fmt.Errorf("ffmpeg storyboard: %w (%s)", err, strings.TrimSpace(stderr.String()))
			_ = os.Remove(tmpPath)
			continue
		}
		info, statErr := os.Stat(tmpPath)
		if statErr != nil || info.Size() <= 0 {
			if msg := strings.TrimSpace(stderr.String()); msg != "" {
				lastErr = fmt.Errorf("ffmpeg produced an empty filmstrip sheet (stat=%v, stderr=%s)", statErr, msg)
			} else if statErr != nil {
				lastErr = fmt.Errorf("ffmpeg produced an empty filmstrip sheet (stat=%v)", statErr)
			} else {
				lastErr = errors.New("ffmpeg produced an empty filmstrip sheet")
			}
			_ = os.Remove(tmpPath)
			continue
		}
		if err := os.Rename(tmpPath, spritePath); err != nil {
			_ = os.Remove(tmpPath)
			return StoryboardResult{}, fmt.Errorf("finalize sprite sheet: %w", err)
		}
		meta := spriteSidecarMeta{
			Cols:        cols,
			Rows:        rows,
			TileW:       SpriteTileWidth,
			TileH:       SpriteTileHeight,
			IntervalSec: SpriteIntervalSec,
			Frames:      frames,
		}
		if rawMeta, err := json.Marshal(meta); err == nil {
			tmpMeta := metaPath + ".tmp"
			if os.WriteFile(tmpMeta, rawMeta, 0o644) == nil {
				if os.Rename(tmpMeta, metaPath) != nil {
					_ = os.Remove(tmpMeta)
				}
			}
		}
		return StoryboardResult{
			Path:        spritePath,
			Filename:    filepath.Base(spritePath),
			Cols:        cols,
			Rows:        rows,
			TileW:       SpriteTileWidth,
			TileH:       SpriteTileHeight,
			IntervalSec: SpriteIntervalSec,
			Frames:      frames,
		}, nil
	}

	return StoryboardResult{}, lastErr
}

func buildFilmstripFilter(cols, rows int) string {
	return fmt.Sprintf(
		"fps=1/%d:eof_action=pass,scale=w=%d:h=%d:force_original_aspect_ratio=decrease:force_divisible_by=2,setsar=1,pad=w=%d:h=%d:x=(ow-iw)/2:y=(oh-ih)/2:color=black,tile=%dx%d,scale=out_range=pc",
		SpriteIntervalSec,
		SpriteTileWidth, SpriteTileHeight,
		SpriteTileWidth, SpriteTileHeight,
		cols, rows,
	)
}
