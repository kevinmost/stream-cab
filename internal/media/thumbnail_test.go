package media

import (
	"context"
	"fmt"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestEnsureClipThumbnail(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed on PATH")
	}

	dir := t.TempDir()
	clipsDir := filepath.Join(dir, "clips")
	mgr := NewDVRManager(dir, 6*time.Hour, clipsDir, filepath.Join(dir, "sprites"), filepath.Join(dir, "tmp"), "", ffmpegBin, "ffprobe", nil)

	for _, tc := range []struct {
		name        string
		clipID      string
		durationSec float64
		atSec       float64
		size        string
	}{
		{"short clip uses midpoint", "short-clip", 2, 0, "1280x720"},
		{"long clip seeks before end", "long-clip", 8, 0, "1280x720"},
		{"chosen time", "chosen-clip", 8, 5, "1280x720"},
		{"chosen time without a frame falls back", "past-end-clip", 8, 60, "1280x720"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := filepath.Join(clipsDir, tc.clipID+".mp4")
			if err := os.MkdirAll(clipsDir, 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(ffmpegBin,
				"-y", "-hide_banner", "-loglevel", "error",
				"-f", "lavfi", "-i", fmt.Sprintf("testsrc=size=%s:rate=15:duration=%.0f", tc.size, tc.durationSec),
				"-pix_fmt", "yuv420p",
				src,
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("generate sample clip: %v (%s)", err, string(out))
			}
			thumbPath, err := mgr.EnsureClipThumbnail(context.Background(), tc.clipID, src, tc.durationSec, tc.atSec)
			if err != nil {
				t.Fatalf("EnsureClipThumbnail: %v", err)
			}
			wantPath := filepath.Join(clipsDir, tc.clipID+".jpg")
			if thumbPath != wantPath {
				t.Fatalf("thumbPath = %q, want %q", thumbPath, wantPath)
			}
			f, err := os.Open(thumbPath)
			if err != nil {
				t.Fatalf("open thumb: %v", err)
			}
			defer f.Close()
			cfg, err := jpeg.DecodeConfig(f)
			if err != nil {
				t.Fatalf("decode jpeg config: %v", err)
			}
			if cfg.Width != ClipThumbnailWidth || cfg.Height != 360 {
				t.Fatalf("thumbnail dimensions = %dx%d, want %dx360", cfg.Width, cfg.Height, ClipThumbnailWidth)
			}
		})
	}

	// Bad clip ID fails cleanly.
	if _, err := mgr.EnsureClipThumbnail(context.Background(), "../bad", "", 1, 0); err == nil {
		t.Fatal("expected error for invalid clip ID")
	}
	// Missing source fails cleanly and leaves no temp file.
	if _, err := mgr.EnsureClipThumbnail(context.Background(), "missing", filepath.Join(clipsDir, "nope.mp4"), 10, 0); err == nil {
		t.Fatal("expected error for missing source")
	}
	if _, err := os.Stat(filepath.Join(clipsDir, "missing.tmp.jpg")); !os.IsNotExist(err) {
		t.Fatalf("expected temp thumbnail cleaned up, err=%v", err)
	}
}
