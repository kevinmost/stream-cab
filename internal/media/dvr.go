package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	stdpath "path"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// DVRChunk describes a finalized recording chunk in the local OBS DVR folder.
type DVRChunk struct {
	ID          string    `json:"id"`
	Path        string    `json:"-"`
	Filename    string    `json:"filename"`
	SizeBytes   int64     `json:"size_bytes"`
	DurationSec float64   `json:"duration_sec"`
	StartTime   time.Time `json:"start_time"`
	EndTime     time.Time `json:"end_time"`
}

// DVRStats summarizes the finalized chunks currently available on local SSD.
type DVRStats struct {
	ChunkCount   int     `json:"chunk_count"`
	TotalSpanSec float64 `json:"total_span_sec"`
	TotalBytes   int64   `json:"total_bytes"`
}

// DVRExtractResult describes an extracted MP4 clip written to ClipsDir.
type DVRExtractResult struct {
	Path        string  `json:"path"`
	Filename    string  `json:"filename"`
	ChunkCount  int     `json:"chunk_count"`
	DurationSec float64 `json:"duration_sec"`
	SizeBytes   int64   `json:"size_bytes"`
	// Slices is the footage that the clip was cut from. It is also set if cutting failed.
	Slices []ChunkSlice `json:"-"`
}

// DVRManager discovers continuous OBS recording chunks, extracts lossless multi-chunk MP4 clips,
// generates timeline sprite sheets, and safely prunes expired chunks and caches.
type DVRManager struct {
	configuredDir string
	dedicatedDir  bool
	clipsDir      string
	spritesDir    string
	hlsDir        string
	tempDir       string
	trackFile     string
	ffmpegPath    string
	ffprobePath   string
	logger        *slog.Logger

	// OnFileIgnored, if set before use, hears about each recent video in the recording folder that is not
	// part of the recording.
	OnFileIgnored func(replay bool, modTime time.Time, sizeBytes int64)

	mu          sync.RWMutex
	retention   time.Duration // what was asked for
	limit       time.Duration // a shorter time while disk space is low, or zero
	detectedDir string
	durCache    map[string]float64
	tracked     map[string]bool
	ignored     map[string]bool // file names that OnFileIgnored does not need to hear about again

	workMu    sync.Mutex
	workLocks map[string]*workLockEntry
}

type workLockEntry struct {
	mu   sync.Mutex
	refs int
}

// NewDVRManager constructs a DVRManager. If configuredDir is non-empty, it is treated as a
// dedicated DVR directory and takes precedence over OBS auto-detection.
func NewDVRManager(configuredDir string, retention time.Duration, clipsDir, spritesDir, tempDir, trackFile, ffmpegPath, ffprobePath string, logger *slog.Logger) *DVRManager {
	configuredDir = strings.TrimSpace(configuredDir)
	if retention <= 0 {
		retention = 6 * time.Hour
	}
	if logger == nil {
		logger = slog.Default()
	}
	hlsDir := ""
	if spritesDir != "" {
		hlsDir = filepath.Join(filepath.Dir(spritesDir), "hls")
	}
	m := &DVRManager{
		configuredDir: configuredDir,
		dedicatedDir:  configuredDir != "",
		retention:     retention,
		clipsDir:      clipsDir,
		spritesDir:    spritesDir,
		hlsDir:        hlsDir,
		tempDir:       tempDir,
		trackFile:     trackFile,
		ffmpegPath:    ffmpegPath,
		ffprobePath:   ffprobePath,
		logger:        logger,
		durCache:      make(map[string]float64),
		tracked:       make(map[string]bool),
		workLocks:     make(map[string]*workLockEntry),
	}
	m.loadTracked()
	return m
}

// SetFFmpegPaths updates the ffmpeg and ffprobe executable paths safely at runtime.
func (m *DVRManager) SetFFmpegPaths(ffmpeg, ffprobe string) {
	m.mu.Lock()
	if strings.TrimSpace(ffmpeg) != "" {
		m.ffmpegPath = strings.TrimSpace(ffmpeg)
	}
	if strings.TrimSpace(ffprobe) != "" {
		m.ffprobePath = strings.TrimSpace(ffprobe)
	}
	m.mu.Unlock()
}

func (m *DVRManager) ffmpegPaths() (string, string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.ffmpegPath, m.ffprobePath
}

// SetDetectedDir updates the OBS-reported recording directory (used when no explicit directory is configured).
func (m *DVRManager) SetDetectedDir(dir string) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return
	}
	m.mu.Lock()
	m.detectedDir = dir
	m.mu.Unlock()
}

// Dir returns the active DVR directory (configuredDir if set, else detectedDir).
func (m *DVRManager) Dir() string {
	if m.configuredDir != "" {
		return m.configuredDir
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.detectedDir
}

// Retention returns how much live view footage is kept now: the configured time, or less while disk
// space is low.
func (m *DVRManager) Retention() time.Duration {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.limit > 0 && m.limit < m.retention {
		return m.limit
	}
	return m.retention
}

// ConfiguredRetention returns the retention that was asked for, whatever the disk allows.
func (m *DVRManager) ConfiguredRetention() time.Duration {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.retention
}

// SetRetention changes the configured retention.
func (m *DVRManager) SetRetention(d time.Duration) {
	if d <= 0 {
		return
	}
	m.mu.Lock()
	m.retention = d
	m.mu.Unlock()
}

// LimitRetention shortens the retention for as long as disk space is low. Zero removes the limit.
func (m *DVRManager) LimitRetention(d time.Duration) {
	m.mu.Lock()
	m.limit = d
	m.mu.Unlock()
}

// ClipsDir returns the local directory where extracted MP4 clips are stored.
func (m *DVRManager) ClipsDir() string {
	return m.clipsDir
}

// SpritesDir returns the local directory where cached JPEG storyboard sprite sheets are stored.
func (m *DVRManager) SpritesDir() string {
	return m.spritesDir
}

// HLSDir returns the local directory where fMP4/HLS segments and init files are stored.
func (m *DVRManager) HLSDir() string {
	return m.hlsDir
}

// SetHLSDir overrides the local HLS segment directory.
func (m *DVRManager) SetHLSDir(dir string) {
	m.hlsDir = strings.TrimSpace(dir)
}

// ActiveChunk inspects the actively recording OBS file (if present and non-empty) and returns a
// snapshot DVRChunk for live-edge filmstrip/waveform updates.
func (m *DVRManager) ActiveChunk(activePath string, startTime time.Time) (DVRChunk, bool) {
	activePath = strings.TrimSpace(activePath)
	if activePath == "" {
		return DVRChunk{}, false
	}
	info, err := os.Stat(activePath)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return DVRChunk{}, false
	}
	endTime := info.ModTime().UTC()
	if endTime.IsZero() {
		endTime = time.Now().UTC()
	}
	if startTime.IsZero() || startTime.After(endTime) {
		startTime = endTime
	}
	dur := endTime.Sub(startTime).Seconds()
	if dur < 1 {
		dur = 1
	}
	name := filepath.Base(activePath)
	return DVRChunk{
		ID:          "live-" + chunkID(name, 0, startTime.Truncate(time.Second)),
		Path:        activePath,
		Filename:    name,
		SizeBytes:   info.Size(),
		DurationSec: dur,
		StartTime:   startTime.UTC(),
		EndTime:     endTime,
	}, true
}

// ChunkSlice describes the sub-range [InSec, OutSec] (in seconds from Chunk's start) to take from Chunk.
type ChunkSlice struct {
	Chunk  DVRChunk
	InSec  float64
	OutSec float64
}

const defaultChunkPlanTolerance = 2 * time.Second

// GuessActiveRecording infers the actively written recording file in Dir() when OBS reports
// RecordingActive=true but has not yet emitted a RecordFileChanged event with CurrentRecordPath
// (e.g., immediately after daemon restart mid-recording).
func (m *DVRManager) GuessActiveRecording(ctx context.Context) string {
	dir := m.Dir()
	if dir == "" {
		return ""
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	tracked := m.trackedSnapshot()
	var newestPath string
	var newestMod time.Time
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !isVideoExt(filepath.Ext(name)) {
			continue
		}
		fullPath := filepath.Join(dir, name)
		if !m.isManagedChunk(name, fullPath, tracked) {
			continue
		}
		f, err := os.Open(fullPath)
		if err != nil {
			continue
		}
		info, statErr := f.Stat()
		_ = f.Close()
		if statErr != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
			continue
		}
		if newestPath == "" || info.ModTime().After(newestMod) {
			newestPath = fullPath
			newestMod = info.ModTime()
		}
	}
	if newestPath == "" || time.Since(newestMod) > 2*time.Minute {
		return ""
	}
	_, ffprobePath := m.ffmpegPaths()
	if ffprobePath == "" {
		return ""
	}
	ffprobeBin, err := exec.LookPath(ffprobePath)
	if err != nil {
		return ""
	}
	pCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	dur, pErr := probeDuration(pCtx, ffprobeBin, newestPath)
	cancel()
	if pErr == nil && dur > 0 {
		// Finalized Matroska file with a written duration header; not actively recording.
		return ""
	}
	return newestPath
}

// TrackChunk records path as a daemon-observed recording chunk eligible for retention pruning
// when operating in an auto-detected (non-dedicated) OBS recording directory.
func (m *DVRManager) TrackChunk(path string) {
	key := normalizeTrackKey(path)
	if key == "" {
		return
	}
	m.mu.Lock()
	already := m.tracked[key]
	m.tracked[key] = true
	if !already {
		m.saveTrackedLocked()
	}
	m.mu.Unlock()
}

// ListChunks returns finalized video chunks in Dir() sorted oldest to newest by EndTime,
// excluding activePath, directories, dotfiles, empty files, and non-video extensions.
func (m *DVRManager) ListChunks(ctx context.Context, activePath string) ([]DVRChunk, error) {
	dir := m.Dir()
	if dir == "" {
		return []DVRChunk{}, nil
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []DVRChunk{}, nil
		}
		return nil, fmt.Errorf("read DVR dir %q: %w", dir, err)
	}

	activeKey := normalizeTrackKey(activePath)
	tracked := m.trackedSnapshot()
	var cutoff time.Time
	if retention := m.Retention(); retention > 0 {
		cutoff = time.Now().Add(-retention)
	}
	chunks := make([]DVRChunk, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !isVideoExt(filepath.Ext(name)) {
			continue
		}
		fullPath := filepath.Join(dir, name)
		if !m.isManagedChunk(name, fullPath, tracked) {
			m.noteIgnored(name, fullPath)
			continue
		}
		if activeKey != "" && normalizeTrackKey(fullPath) == activeKey {
			continue
		}
		// Use os.Stat instead of entry.Info() because Windows directory entries can report stale size/mtime right after close.
		info, err := os.Stat(fullPath)
		if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
			continue
		}
		if !cutoff.IsZero() && info.ModTime().Before(cutoff) {
			continue
		}
		endTime := info.ModTime().UTC()
		chunks = append(chunks, DVRChunk{
			ID:        chunkID(name, info.Size(), endTime),
			Path:      fullPath,
			Filename:  name,
			SizeBytes: info.Size(),
			EndTime:   endTime,
		})
	}

	sort.Slice(chunks, func(i, j int) bool {
		if !chunks[i].EndTime.Equal(chunks[j].EndTime) {
			return chunks[i].EndTime.Before(chunks[j].EndTime)
		}
		return chunks[i].Filename < chunks[j].Filename
	})

	var ffprobeBin string
	if _, ffprobePath := m.ffmpegPaths(); ffprobePath != "" {
		ffprobeBin, _ = exec.LookPath(ffprobePath)
	}
	for i := range chunks {
		if ffprobeBin != "" {
			chunks[i].DurationSec = m.cachedDuration(ctx, ffprobeBin, chunks[i])
		}
		if chunks[i].DurationSec > 0 {
			chunks[i].StartTime = chunks[i].EndTime.Add(-time.Duration(chunks[i].DurationSec * float64(time.Second)))
		} else {
			chunks[i].StartTime = chunks[i].EndTime
		}
	}
	return chunks, nil
}

// Stats returns aggregate statistics over finalized chunks currently in Dir().
func (m *DVRManager) Stats(ctx context.Context, activePath string) DVRStats {
	chunks, err := m.ListChunks(ctx, activePath)
	if err != nil || len(chunks) == 0 {
		return DVRStats{}
	}
	var stats DVRStats
	stats.ChunkCount = len(chunks)
	var earliest time.Time
	var latest time.Time
	for i, c := range chunks {
		stats.TotalBytes += c.SizeBytes
		start := c.StartTime
		if start.IsZero() {
			start = c.EndTime
		}
		if i == 0 || start.Before(earliest) {
			earliest = start
		}
		if i == 0 || c.EndTime.After(latest) {
			latest = c.EndTime
		}
	}
	if span := latest.Sub(earliest).Seconds(); span > 0 {
		stats.TotalSpanSec = span
	}
	return stats
}

// PlanChunksForRange builds a monotonic, gap-checked sequence of chunk slices covering [startTime, endTime].
// Leading and trailing gaps up to edgeTolerance and internal gaps up to maxGap are permitted.
func PlanChunksForRange(chunks []DVRChunk, startTime, endTime time.Time, edgeTolerance, maxGap time.Duration) ([]ChunkSlice, error) {
	if !endTime.After(startTime) {
		return nil, errors.New("end time must be after start time")
	}
	if len(chunks) == 0 {
		return nil, errors.New("no DVR chunks available")
	}

	sorted := make([]DVRChunk, len(chunks))
	copy(sorted, chunks)
	sort.Slice(sorted, func(i, j int) bool {
		if !sorted[i].EndTime.Equal(sorted[j].EndTime) {
			return sorted[i].EndTime.Before(sorted[j].EndTime)
		}
		return sorted[i].Filename < sorted[j].Filename
	})

	type chunkSpan struct {
		chunk DVRChunk
		start time.Time
		end   time.Time
		dur   float64
	}
	spans := make([]chunkSpan, 0, len(sorted))
	for i, c := range sorted {
		cs := effectiveChunkStart(sorted, i)
		ce := c.EndTime
		if !ce.After(cs) {
			continue
		}
		spans = append(spans, chunkSpan{
			chunk: c,
			start: cs,
			end:   ce,
			dur:   ce.Sub(cs).Seconds(),
		})
	}
	if len(spans) == 0 {
		return nil, errors.New("no valid DVR chunks available")
	}

	var slices []ChunkSlice
	cursor := startTime
	for cursor.Before(endTime) {
		if len(slices) > 0 && endTime.Sub(cursor) <= edgeTolerance {
			break
		}
		gapLimit := maxGap
		if len(slices) == 0 {
			gapLimit = edgeTolerance
		}

		bestIdx := -1
		bestNoGap := false
		for i, sp := range spans {
			if !sp.end.After(cursor) || sp.start.After(cursor.Add(gapLimit)) {
				continue
			}
			noGap := !sp.start.After(cursor)
			if bestIdx == -1 {
				bestIdx = i
				bestNoGap = noGap
				continue
			}
			best := spans[bestIdx]
			if noGap != bestNoGap {
				if noGap {
					bestIdx = i
					bestNoGap = noGap
				}
				continue
			}
			if !noGap && !sp.start.Equal(best.start) {
				if sp.start.Before(best.start) {
					bestIdx = i
				}
				continue
			}
			if !sp.end.Equal(best.end) {
				if sp.end.After(best.end) {
					bestIdx = i
				}
				continue
			}
			if sp.dur != best.dur {
				if sp.dur < best.dur {
					bestIdx = i
				}
				continue
			}
			if sp.chunk.Filename < best.chunk.Filename {
				bestIdx = i
			}
		}

		if bestIdx == -1 {
			if len(slices) == 0 {
				return nil, fmt.Errorf("no DVR chunks cover requested start %s", startTime.UTC().Format(time.RFC3339))
			}
			return nil, fmt.Errorf("DVR chunks have a gap starting at %s (clip ends at %s)", cursor.UTC().Format(time.RFC3339), endTime.UTC().Format(time.RFC3339))
		}

		sp := spans[bestIdx]
		inTime := cursor
		if sp.start.After(inTime) {
			inTime = sp.start
		}
		outTime := endTime
		if sp.end.Before(outTime) {
			outTime = sp.end
		}
		if !outTime.After(inTime) {
			break
		}
		inSec := max(0, inTime.Sub(sp.start).Seconds())
		outSec := outTime.Sub(sp.start).Seconds()
		if sp.chunk.DurationSec > 0 && outSec > sp.chunk.DurationSec {
			outSec = sp.chunk.DurationSec
		}
		if outSec <= inSec {
			return nil, fmt.Errorf("invalid DVR chunk slice for %s", sp.chunk.Filename)
		}
		slices = append(slices, ChunkSlice{
			Chunk:  sp.chunk,
			InSec:  inSec,
			OutSec: outSec,
		})
		cursor = outTime
	}

	if len(slices) == 0 {
		return nil, errors.New("no overlapping DVR footage in requested range")
	}
	return slices, nil
}

// SelectChunksForRange finds chunks overlapping [startTime, endTime], clamps the requested
// window to the covered span, and returns the planned chunks, trim offset from the start of
// selected[0], and total planned duration.
func (m *DVRManager) SelectChunksForRange(chunks []DVRChunk, startTime, endTime time.Time) (selected []DVRChunk, trimStartSec float64, durationSec float64, err error) {
	if !endTime.After(startTime) {
		return nil, 0, 0, errors.New("end time must be after start time")
	}
	if len(chunks) == 0 {
		return nil, 0, 0, errors.New("no DVR chunks available")
	}

	sorted := make([]DVRChunk, len(chunks))
	copy(sorted, chunks)
	sort.Slice(sorted, func(i, j int) bool {
		if !sorted[i].EndTime.Equal(sorted[j].EndTime) {
			return sorted[i].EndTime.Before(sorted[j].EndTime)
		}
		return sorted[i].Filename < sorted[j].Filename
	})

	var (
		coveredStart time.Time
		coveredEnd   time.Time
		hasOverlap   bool
	)
	for i, c := range sorted {
		cs := effectiveChunkStart(sorted, i)
		ce := c.EndTime
		if !ce.After(startTime) || !cs.Before(endTime) {
			continue
		}
		if !hasOverlap {
			coveredStart = cs
			coveredEnd = ce
			hasOverlap = true
		} else {
			if cs.Before(coveredStart) {
				coveredStart = cs
			}
			if ce.After(coveredEnd) {
				coveredEnd = ce
			}
		}
	}
	if !hasOverlap {
		return nil, 0, 0, errors.New("no DVR chunks overlap requested time range")
	}

	clampedStart := startTime
	if clampedStart.Before(coveredStart) {
		clampedStart = coveredStart
	}
	clampedEnd := endTime
	if clampedEnd.After(coveredEnd) {
		clampedEnd = coveredEnd
	}
	slices, err := PlanChunksForRange(sorted, clampedStart, clampedEnd, defaultChunkPlanTolerance, defaultChunkPlanTolerance)
	if err != nil {
		return nil, 0, 0, err
	}
	selected = make([]DVRChunk, len(slices))
	for i, s := range slices {
		selected[i] = s.Chunk
		durationSec += s.OutSec - s.InSec
	}
	trimStartSec = slices[0].InSec
	if durationSec <= 0 {
		return nil, 0, 0, errors.New("requested clip duration must be positive")
	}
	return selected, trimStartSec, durationSec, nil
}

// ExtractRange losslessly extracts [startTime, endTime] across one or more DVR chunks into
// <clipsDir>/<clipID>.mp4 using stream copy (falling back once to AAC audio if needed).
func (m *DVRManager) ExtractRange(ctx context.Context, activePath string, startTime, endTime time.Time, clipID string) (DVRExtractResult, error) {
	safeID := safeClipID(clipID)
	if safeID == "" {
		return DVRExtractResult{}, errors.New("invalid clip ID")
	}

	ffmpegPath, ffprobePath := m.ffmpegPaths()
	ffmpegBin, err := exec.LookPath(ffmpegPath)
	if err != nil {
		return DVRExtractResult{}, fmt.Errorf("ffmpeg not available for clip extraction: %w", err)
	}

	chunks, err := m.ListChunks(ctx, activePath)
	if err != nil {
		return DVRExtractResult{}, err
	}
	slices, err := PlanChunksForRange(chunks, startTime, endTime, defaultChunkPlanTolerance, defaultChunkPlanTolerance)
	if err != nil {
		return DVRExtractResult{}, err
	}
	failed := DVRExtractResult{Slices: slices}
	var durationSec float64
	sliceDesc := make([]string, len(slices))
	for i, s := range slices {
		durationSec += s.OutSec - s.InSec
		sliceDesc[i] = fmt.Sprintf("%s[%.3f..%.3f]", s.Chunk.Filename, s.InSec, s.OutSec)
	}
	m.logger.Info("Extracting clip from DVR chunks", "clip_id", safeID, "slices", sliceDesc)

	if err := os.MkdirAll(m.clipsDir, 0o755); err != nil {
		return DVRExtractResult{}, fmt.Errorf("create clips dir: %w", err)
	}
	if err := os.MkdirAll(m.tempDir, 0o755); err != nil {
		return DVRExtractResult{}, fmt.Errorf("create temp dir: %w", err)
	}

	outPath := filepath.Join(m.clipsDir, safeID+".mp4")
	tmpPath := outPath + ".tmp.mp4"
	_ = os.Remove(tmpPath)

	var baseArgs []string
	if len(slices) == 1 {
		s := slices[0]
		baseArgs = []string{"-y", "-hide_banner", "-loglevel", "error"}
		if s.InSec > 0.001 {
			baseArgs = append(baseArgs, "-ss", fmt.Sprintf("%.3f", s.InSec))
		}
		baseArgs = append(baseArgs, "-i", s.Chunk.Path)
		if dur := s.OutSec - s.InSec; dur > 0 {
			baseArgs = append(baseArgs, "-t", fmt.Sprintf("%.3f", dur))
		}
		baseArgs = append(baseArgs, "-map", "0:v:0", "-map", "0:a:0?")
	} else {
		listPath := filepath.Join(m.tempDir, "concat-"+safeID+".txt")
		if err := writeConcatSliceList(listPath, slices); err != nil {
			return DVRExtractResult{}, fmt.Errorf("write concat list: %w", err)
		}
		defer os.Remove(listPath)

		baseArgs = []string{"-y", "-hide_banner", "-loglevel", "error", "-f", "concat", "-safe", "0", "-i", listPath, "-map", "0:v:0", "-map", "0:a:0?"}
	}

	codecAttempts := [][]string{
		{"-c", "copy", "-avoid_negative_ts", "make_zero", "-movflags", "+faststart", tmpPath},
		{"-c:v", "copy", "-c:a", "aac", "-b:a", "192k", "-avoid_negative_ts", "make_zero", "-movflags", "+faststart", tmpPath},
	}

	var lastErr error
	var outSize int64
	for _, codecArgs := range codecAttempts {
		_ = os.Remove(tmpPath)
		args := append(append([]string(nil), baseArgs...), codecArgs...)
		cmd := exec.CommandContext(ctx, ffmpegBin, args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			lastErr = fmt.Errorf("ffmpeg extract: %w (%s)", err, strings.TrimSpace(stderr.String()))
			_ = os.Remove(tmpPath)
			continue
		}
		if info, statErr := os.Stat(tmpPath); statErr == nil && info.Size() > 0 {
			outSize = info.Size()
			lastErr = nil
			break
		}
		lastErr = errors.New("ffmpeg produced an empty clip")
	}
	if lastErr != nil {
		_ = os.Remove(tmpPath)
		return failed, lastErr
	}

	if err := os.Rename(tmpPath, outPath); err != nil {
		_ = os.Remove(tmpPath)
		return DVRExtractResult{}, fmt.Errorf("finalize clip file: %w", err)
	}

	outDur := durationSec
	if ffprobePath != "" {
		if ffprobeBin, err := exec.LookPath(ffprobePath); err == nil {
			probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			if probed, probeErr := probeDuration(probeCtx, ffprobeBin, outPath); probeErr == nil {
				outDur = probed
			}
			cancel()
		}
	}

	return DVRExtractResult{
		Path:        outPath,
		Filename:    filepath.Base(outPath),
		ChunkCount:  len(slices),
		DurationSec: outDur,
		SizeBytes:   outSize,
		Slices:      slices,
	}, nil
}

// ClipPath returns the expected local path for clipID inside ClipsDir, or "" if clipID is invalid.
func (m *DVRManager) ClipPath(clipID string) string {
	safeID := safeClipID(clipID)
	if safeID == "" {
		return ""
	}
	return filepath.Join(m.clipsDir, safeID+".mp4")
}

// PruneOldChunks removes finalized video chunks older than Retention().
// It never removes activePath or any file modified within the last 2 minutes.
// When operating in an auto-detected (non-dedicated) directory, only files registered via
// TrackChunk are eligible for deletion.
func (m *DVRManager) PruneOldChunks(activePath string) int {
	dir := m.Dir()
	if dir == "" {
		return 0
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}

	now := time.Now()
	cutoff := now.Add(-m.Retention())
	minSafeMod := now.Add(-2 * time.Minute)
	activeKey := normalizeTrackKey(activePath)

	tracked := m.trackedSnapshot()

	deleted := 0
	var removedKeys []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !isVideoExt(filepath.Ext(name)) {
			continue
		}
		fullPath := filepath.Join(dir, name)
		key := normalizeTrackKey(fullPath)
		if activeKey != "" && key == activeKey {
			continue
		}
		if !m.isManagedChunk(name, fullPath, tracked) {
			continue
		}
		info, err := os.Stat(fullPath)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		modTime := info.ModTime()
		if modTime.After(minSafeMod) || !modTime.Before(cutoff) {
			continue
		}
		if err := os.Remove(fullPath); err == nil {
			deleted++
			removedKeys = append(removedKeys, key)
		}
	}

	if len(removedKeys) > 0 {
		m.mu.Lock()
		changed := false
		for _, k := range removedKeys {
			if m.tracked[k] {
				delete(m.tracked, k)
				changed = true
			}
		}
		if changed {
			m.saveTrackedLocked()
		}
		m.mu.Unlock()
	}
	return deleted
}

// PruneCaches removes extracted clips older than maxClipAge, cached storyboard sprite sheets, stale concat lists, and stale HLS temp parts.
func (m *DVRManager) PruneCaches(maxClipAge time.Duration) {
	if maxClipAge <= 0 {
		maxClipAge = 26 * time.Hour
	}
	now := time.Now()
	pruneMatchingFiles(m.clipsDir, now.Add(-maxClipAge), func(name string) bool {
		lower := strings.ToLower(name)
		return strings.HasSuffix(lower, ".mp4") || strings.HasSuffix(lower, ".jpg")
	})
	pruneMatchingFiles(m.clipsDir, now.Add(-26*time.Hour), func(name string) bool {
		return strings.HasSuffix(strings.ToLower(name), ".tmp")
	})
	pruneMatchingFiles(m.spritesDir, now.Add(-(m.Retention() + 2*time.Hour)), func(name string) bool {
		lower := strings.ToLower(name)
		return strings.HasSuffix(lower, ".jpg") ||
			strings.HasSuffix(lower, ".jpg.json") ||
			strings.HasSuffix(lower, ".tmp") ||
			strings.HasSuffix(lower, ".wave") ||
			strings.HasSuffix(lower, ".pack") ||
			strings.HasSuffix(lower, ".pack.json")
	})
	pruneMatchingFiles(m.tempDir, now.Add(-1*time.Hour), func(name string) bool {
		lower := strings.ToLower(name)
		return (strings.HasPrefix(lower, "concat-") && strings.HasSuffix(lower, ".txt")) ||
			(strings.HasPrefix(lower, "hls-part-") && strings.HasSuffix(lower, ".mp4"))
	})
}

func pruneMatchingFiles(dir string, cutoff time.Time, match func(name string) bool) {
	if dir == "" {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !match(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

func (m *DVRManager) cachedDuration(ctx context.Context, ffprobeBin string, c DVRChunk) float64 {
	m.mu.RLock()
	dur, ok := m.durCache[c.ID]
	m.mu.RUnlock()
	if ok {
		return dur
	}

	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	probed, err := probeDuration(probeCtx, ffprobeBin, c.Path)
	if err != nil {
		return 0
	}

	m.mu.Lock()
	if len(m.durCache) > 2048 {
		m.durCache = make(map[string]float64)
	}
	m.durCache[c.ID] = probed
	m.mu.Unlock()
	return probed
}

func (m *DVRManager) lockKey(key string) func() {
	m.workMu.Lock()
	ent, ok := m.workLocks[key]
	if !ok {
		ent = &workLockEntry{}
		m.workLocks[key] = ent
	}
	ent.refs++
	m.workMu.Unlock()

	ent.mu.Lock()
	return func() {
		ent.mu.Unlock()
		m.workMu.Lock()
		ent.refs--
		if ent.refs == 0 {
			delete(m.workLocks, key)
		}
		m.workMu.Unlock()
	}
}

func (m *DVRManager) loadTracked() {
	if m.trackFile == "" {
		return
	}
	data, err := os.ReadFile(m.trackFile)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			m.logger.Warn("Failed to read DVR track file", "path", m.trackFile, "err", err)
		}
		return
	}
	var keys []string
	if err := json.Unmarshal(data, &keys); err != nil {
		m.logger.Warn("Failed to parse DVR track file", "path", m.trackFile, "err", err)
		return
	}
	for _, k := range keys {
		if norm := strings.ToLower(strings.TrimSpace(k)); norm != "" {
			m.tracked[norm] = true
		}
	}
}

func (m *DVRManager) saveTrackedLocked() {
	if m.trackFile == "" {
		return
	}
	keys := make([]string, 0, len(m.tracked))
	for k := range m.tracked {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	data, err := json.Marshal(keys)
	if err != nil {
		m.logger.Warn("Failed to encode DVR track file", "path", m.trackFile, "err", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(m.trackFile), 0o755); err != nil {
		m.logger.Warn("Failed to create DVR track file directory", "path", m.trackFile, "err", err)
		return
	}
	tmpPath := m.trackFile + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		m.logger.Warn("Failed to write DVR track file", "path", m.trackFile, "err", err)
		return
	}
	if err := os.Rename(tmpPath, m.trackFile); err != nil {
		_ = os.Remove(tmpPath)
		m.logger.Warn("Failed to replace DVR track file", "path", m.trackFile, "err", err)
	}
}

func effectiveChunkStart(chunks []DVRChunk, idx int) time.Time {
	c := chunks[idx]
	if c.DurationSec > 0 {
		if !c.StartTime.IsZero() && c.StartTime.Before(c.EndTime) {
			return c.StartTime
		}
		return c.EndTime.Add(-time.Duration(c.DurationSec * float64(time.Second)))
	}
	if idx > 0 && chunks[idx-1].EndTime.Before(c.EndTime) {
		return chunks[idx-1].EndTime
	}
	return c.EndTime.Add(-5 * time.Minute)
}

func writeConcatSliceList(listPath string, slices []ChunkSlice) error {
	var b strings.Builder
	for _, s := range slices {
		abs, err := filepath.Abs(s.Chunk.Path)
		if err != nil {
			abs = s.Chunk.Path
		}
		slashed := filepath.ToSlash(abs)
		escaped := strings.ReplaceAll(slashed, "'", `'\''`)
		fmt.Fprintf(&b, "file '%s'\n", escaped)
		if s.InSec > 0.001 {
			fmt.Fprintf(&b, "inpoint %.3f\n", s.InSec)
		}
		if s.OutSec > 0 {
			fmt.Fprintf(&b, "outpoint %.3f\n", s.OutSec)
		}
	}
	return os.WriteFile(listPath, []byte(b.String()), 0o644)
}

func writeConcatList(listPath string, chunks []DVRChunk) error {
	slices := make([]ChunkSlice, len(chunks))
	for i, c := range chunks {
		slices[i] = ChunkSlice{Chunk: c}
	}
	return writeConcatSliceList(listPath, slices)
}

func chunkID(name string, size int64, modTime time.Time) string {
	raw := fmt.Sprintf("%s|%d|%d", name, size, modTime.UnixNano())
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:8])
}

var (
	obsTimestampChunkRe = regexp.MustCompile(`(?i)^\d{4}-\d{2}-\d{2}[ _]\d{2}-\d{2}-\d{2}(?: \(\d+\))?\.(mkv|mp4|flv|mov|ts)$`)
	obsReplayNameRe     = regexp.MustCompile(`(?i)^replay[\s_-]`)
)

func isOBSRecordingChunkName(name string) bool {
	return obsTimestampChunkRe.MatchString(strings.TrimSpace(name))
}

func isOBSReplayName(name string) bool {
	return obsReplayNameRe.MatchString(strings.TrimSpace(name))
}

func (m *DVRManager) trackedSnapshot() map[string]bool {
	if m.dedicatedDir {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	snap := make(map[string]bool, len(m.tracked))
	for k, v := range m.tracked {
		snap[k] = v
	}
	return snap
}

func (m *DVRManager) isManagedChunk(name, fullPath string, tracked map[string]bool) bool {
	if isOBSReplayName(name) {
		return false
	}
	if m.dedicatedDir {
		return true
	}
	return tracked[normalizeTrackKey(fullPath)] || isOBSRecordingChunkName(name)
}

func (m *DVRManager) noteIgnored(name, fullPath string) {
	if m.OnFileIgnored == nil {
		return
	}
	m.mu.Lock()
	known := m.ignored[name]
	if !known {
		if m.ignored == nil {
			m.ignored = map[string]bool{}
		}
		m.ignored[name] = true
	}
	m.mu.Unlock()
	if known {
		return
	}
	if info, err := os.Stat(fullPath); err == nil && time.Since(info.ModTime()) < time.Hour {
		m.OnFileIgnored(isOBSReplayName(name), info.ModTime().UTC(), info.Size())
	}
}

// SamePath reports whether a and b refer to the same path after trimming whitespace,
// normalizing path separators, cleaning, and lowercasing. Returns false if either is empty.
func SamePath(a, b string) bool {
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return false
	}
	return normalizeTrackKey(a) == normalizeTrackKey(b)
}

func isWindowsAbsPath(p string) bool {
	if len(p) < 3 {
		return false
	}
	c := p[0]
	isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
	return isLetter && p[1] == ':' && (p[2] == '/' || p[2] == '\\')
}

func normalizeTrackKey(path string) string {
	p := strings.TrimSpace(path)
	if p == "" {
		return ""
	}
	if isWindowsAbsPath(p) {
		p = strings.ReplaceAll(p, `\`, `/`)
		if runtime.GOOS == "windows" {
			if abs, err := filepath.Abs(filepath.FromSlash(p)); err == nil {
				p = abs
			}
			p = filepath.Clean(p)
		} else {
			p = stdpath.Clean(p)
		}
		return strings.ToLower(p)
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	p = filepath.Clean(p)
	return strings.ToLower(p)
}

func safeClipID(clipID string) string {
	trimmed := strings.TrimSpace(clipID)
	if trimmed == "" || strings.ContainsAny(trimmed, `/\`) || strings.Contains(trimmed, "..") {
		return ""
	}
	return sanitizeFileStem(trimmed)
}

func sanitizeFileStem(stem string) string {
	var b strings.Builder
	b.Grow(len(stem))
	for _, r := range stem {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '-', r == '_':
			b.WriteRune(r)
		case r == '.', r == ' ':
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-_")
}
