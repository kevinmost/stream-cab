package media

import (
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"os"
	"path/filepath"
	"time"
)

const (
	songPreviewMaxWidth  = 640
	songPreviewMaxHeight = 360
	songPreviewQuality   = 80
)

// SongPreviewFilename returns the deterministic spritesDir filename for a song's Stage Result preview still.
func SongPreviewFilename(songStart time.Time) string {
	return fmt.Sprintf("song-preview-%d.jpg", songStart.UTC().Unix())
}

// SaveSongPreview downscales img to fit inside 640x360 (preserving aspect ratio) and writes it
// atomically as a JPEG inside spritesDir under SongPreviewFilename(songStart).
func (m *DVRManager) SaveSongPreview(songStart time.Time, img image.Image) (string, error) {
	if m.spritesDir == "" || img == nil || songStart.IsZero() {
		return "", nil
	}
	name := SongPreviewFilename(songStart)
	outPath := filepath.Join(m.spritesDir, name)
	toEncode := downscaleBox(img, songPreviewMaxWidth, songPreviewMaxHeight)

	// Serialize writes per target filename so concurrent saves do not collide on Windows rename.
	unlock := m.lockKey("preview:" + name)
	defer unlock()

	if err := os.MkdirAll(m.spritesDir, 0o755); err != nil {
		return "", fmt.Errorf("create sprites dir: %w", err)
	}

	f, err := os.CreateTemp(m.spritesDir, name+".*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp song preview: %w", err)
	}
	tmpPath := f.Name()
	if err := jpeg.Encode(f, toEncode, &jpeg.Options{Quality: songPreviewQuality}); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("encode song preview jpeg: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("close temp song preview: %w", err)
	}
	_ = os.Chmod(tmpPath, 0o644)
	if err := os.Rename(tmpPath, outPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("finalize song preview: %w", err)
	}
	return outPath, nil
}

func downscaleBox(src image.Image, maxW, maxH int) image.Image {
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if srcW <= 0 || srcH <= 0 || (srcW <= maxW && srcH <= maxH) {
		return src
	}
	scale := min(float64(maxW)/float64(srcW), float64(maxH)/float64(srcH))
	dstW := max(1, int(math.Round(float64(srcW)*scale)))
	dstH := max(1, int(math.Round(float64(srcH)*scale)))
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	for dy := range dstH {
		sy0 := b.Min.Y + (dy*srcH)/dstH
		sy1 := b.Min.Y + ((dy+1)*srcH)/dstH
		if sy1 <= sy0 {
			sy1 = sy0 + 1
		}
		if sy1 > b.Max.Y {
			sy1 = b.Max.Y
		}
		for dx := range dstW {
			sx0 := b.Min.X + (dx*srcW)/dstW
			sx1 := b.Min.X + ((dx+1)*srcW)/dstW
			if sx1 <= sx0 {
				sx1 = sx0 + 1
			}
			if sx1 > b.Max.X {
				sx1 = b.Max.X
			}
			var rSum, gSum, bSum, count uint64
			for y := sy0; y < sy1; y++ {
				for x := sx0; x < sx1; x++ {
					r, g, bl, _ := src.At(x, y).RGBA()
					rSum += uint64(r)
					gSum += uint64(g)
					bSum += uint64(bl)
					count++
				}
			}
			dst.SetRGBA(dx, dy, color.RGBA{
				R: uint8((rSum / count) >> 8),
				G: uint8((gSum / count) >> 8),
				B: uint8((bSum / count) >> 8),
				A: 255,
			})
		}
	}
	return dst
}
