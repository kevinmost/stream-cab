package media

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestComputeStoryboardGrid(t *testing.T) {
	tests := []struct {
		name       string
		duration   float64
		wantFrames int
		wantCols   int
		wantRows   int
	}{
		{"zero duration", 0, 1, SpriteCols, 1},
		{"negative duration", -30, 1, SpriteCols, 1},
		{"very short", 2.4, 1, SpriteCols, 1},
		{"partial second row", 51, 11, SpriteCols, 2},
		{"exact 5 minutes", 300, 60, SpriteCols, 6},
		{"exact 15 minutes", 900, 180, SpriteCols, 18},
		{"over 15 minutes capped", 1500, 180, SpriteCols, 18},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			frames, cols, rows := ComputeStoryboardGrid(tc.duration)
			if frames != tc.wantFrames || cols != tc.wantCols || rows != tc.wantRows {
				t.Fatalf("ComputeStoryboardGrid(%.1f) = (%d, %d, %d), want (%d, %d, %d)",
					tc.duration, frames, cols, rows, tc.wantFrames, tc.wantCols, tc.wantRows)
			}
		})
	}
}

func TestBuildFilmstripFilterAndEvenDims(t *testing.T) {
	if SpriteTileWidth%2 != 0 || SpriteTileHeight%2 != 0 {
		t.Fatalf("sprite tile dimensions must be even for yuv420p, got %dx%d", SpriteTileWidth, SpriteTileHeight)
	}
	filter := buildFilmstripFilter(10, 6)
	for _, want := range []string{
		"fps=1/5",
		"scale=w=240:h=136:force_original_aspect_ratio=decrease:force_divisible_by=2",
		"pad=w=240:h=136",
		"tile=10x6",
		"setsar=1",
	} {
		if !strings.Contains(filter, want) {
			t.Fatalf("buildFilmstripFilter(10, 6) missing %q in %q", want, filter)
		}
	}
}

func TestReadCachedSprite(t *testing.T) {
	dir := t.TempDir()
	spritePath := filepath.Join(dir, "chunk1.jpg")
	metaPath := spritePath + ".json"
	if err := os.WriteFile(spritePath, []byte("FAKE-JPEG"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metaPath, []byte(`{"cols":10,"rows":2,"tile_w":240,"tile_h":136,"interval_sec":5,"frames":12}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cached, ok := readCachedSprite(spritePath, metaPath, 1, 10, 1)
	if !ok {
		t.Fatal("readCachedSprite returned ok=false, want true")
	}
	if cached.Filename != "chunk1.jpg" || cached.Frames != 12 || cached.Rows != 2 {
		t.Fatalf("unexpected cached sprite: %+v", cached)
	}
}

func TestEnsureStoryboardYUV420P(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed on PATH")
	}

	dir := t.TempDir()
	samplePath := filepath.Join(dir, "sample.mp4")
	cmd := exec.Command(ffmpegBin,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=size=1920x1080:rate=30:duration=2",
		"-pix_fmt", "yuv420p",
		samplePath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate sample clip: %v (%s)", err, string(out))
	}

	spritesDir := filepath.Join(dir, "sprites")
	mgr := NewDVRManager(dir, 6*time.Hour, filepath.Join(dir, "clips"), spritesDir, filepath.Join(dir, "tmp"), "", ffmpegBin, "ffprobe", nil)
	res, err := mgr.EnsureStoryboard(context.Background(), DVRChunk{
		ID:          "sample1234",
		Path:        samplePath,
		Filename:    "sample.mp4",
		DurationSec: 2,
	})
	if err != nil {
		t.Fatalf("EnsureStoryboard failed: %v", err)
	}
	info, err := os.Stat(res.Path)
	if err != nil || info.Size() == 0 {
		t.Fatalf("storyboard output missing or empty: (%v, %v)", info, err)
	}
	if res.Filename != "sample1234.jpg" || res.TileW != SpriteTileWidth || res.TileH != SpriteTileHeight {
		t.Fatalf("unexpected storyboard result: %+v", res)
	}
}
