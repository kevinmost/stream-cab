package media

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// minRateSample is how much footage is needed to say how much space an hour takes.
	minRateSample = 10 * time.Minute
	// clipRateWindow is how far back saved clips count toward the daily average.
	clipRateWindow = 7 * 24 * time.Hour
	// minClipSample is how long clips must have been collected to say how much a day takes.
	minClipSample = 12 * time.Hour
	// minLiveRetention is kept however little disk space is left.
	minLiveRetention = time.Hour
)

// DiskUsage describes the drive that holds a folder.
type DiskUsage struct {
	Volume     string // identifies the drive
	FreeBytes  int64
	TotalBytes int64
}

// existingParent returns dir or its nearest parent that exists, since folders are made on first use.
func existingParent(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(abs); err == nil {
			return abs, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			return "", os.ErrNotExist
		}
		abs = parent
	}
}

// Usage is the space that a kind of footage takes.
type Usage struct {
	Bytes int64
	// Rate is in bytes per hour of footage, or zero if there is too little footage to tell.
	Rate int64
	Span time.Duration
}

func newUsage(bytes, sampleBytes int64, sample, span time.Duration) Usage {
	u := Usage{Bytes: bytes, Span: span}
	if sample >= minRateSample {
		u.Rate = int64(float64(sampleBytes) / sample.Hours())
	}
	return u
}

// RecordingUsage measures finished OBS recordings. Span is the age of the oldest footage.
func RecordingUsage(chunks []DVRChunk, now time.Time) Usage {
	var total, sampleBytes int64
	var sample, span time.Duration
	for _, c := range chunks {
		total += c.SizeBytes
		if c.DurationSec > 0 {
			sampleBytes += c.SizeBytes
			sample += time.Duration(c.DurationSec * float64(time.Second))
		}
		if !c.StartTime.IsZero() {
			span = max(span, now.Sub(c.StartTime))
		}
	}
	return newUsage(total, sampleBytes, sample, span)
}

// Usage measures the live view segments. Span is the age of the oldest footage.
func (h *HLSManager) Usage(now time.Time) Usage {
	segs := h.Segments()
	var sample, span time.Duration
	for _, s := range segs {
		sample += time.Duration(s.DurationSec * float64(time.Second))
		span = max(span, now.Sub(s.StartTime))
	}
	total := dirBytes(h.dvr.HLSDir())
	return newUsage(total, total, sample, span)
}

func dirBytes(dir string) (total int64) {
	if dir == "" {
		return 0
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
	}
	return total
}

// ClipUsage returns the space that saved clips take, and how much is saved per day on average. The
// average is zero until clips have been collected for long enough.
func (m *DVRManager) ClipUsage(now time.Time) (total, perDay int64) {
	entries, err := os.ReadDir(m.clipsDir)
	if err != nil {
		return 0, 0
	}
	var recent int64
	var oldest time.Duration
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		total += info.Size()
		if age := now.Sub(info.ModTime()); age <= clipRateWindow {
			recent += info.Size()
			oldest = max(oldest, age)
		}
	}
	if oldest < minClipSample {
		return total, 0
	}
	return total, int64(float64(recent) / max(1, oldest.Hours()/24))
}

// ClipIDs lists the clips in the clips folder that were last written before cutoff.
func (m *DVRManager) ClipIDs(cutoff time.Time) []string {
	entries, err := os.ReadDir(m.clipsDir)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var ids []string
	for _, e := range entries {
		ext := strings.ToLower(filepath.Ext(e.Name()))
		id := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
		if (ext != ".mp4" && ext != ".jpg") || seen[id] || safeClipID(id) != id {
			continue
		}
		if info, err := e.Info(); err != nil || !info.Mode().IsRegular() || info.ModTime().After(cutoff) {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids
}

// RemoveClip deletes a saved clip and its preview image.
func (m *DVRManager) RemoveClip(clipID string) error {
	path := m.ClipPath(clipID)
	if path == "" || safeClipID(clipID) != clipID {
		return errors.New("invalid clip ID")
	}
	var errs []error
	for _, p := range []string{path, strings.TrimSuffix(path, ".mp4") + ".jpg"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Drive is one drive that live view footage is written to.
type Drive struct {
	FreeBytes int64
	Rate      int64 // bytes per hour of footage written to this drive, or zero if unknown
}

// AffordableRetention returns how much live view fits if every drive must keep reserve bytes free.
// span is how much there is now. The result is between one hour and configured.
func AffordableRetention(configured, span time.Duration, reserve int64, drives ...Drive) time.Duration {
	allowed := configured
	for _, d := range drives {
		spare := d.FreeBytes - reserve
		if d.Rate <= 0 {
			if spare < 0 {
				allowed = min(allowed, minLiveRetention)
			}
			continue
		}
		hours := span.Hours() + float64(spare)/float64(d.Rate)
		if hours < allowed.Hours() {
			allowed = time.Duration(max(hours, 0) * float64(time.Hour))
		}
	}
	return min(configured, max(allowed, minLiveRetention))
}
