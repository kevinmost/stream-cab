package media

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// HLSSegmentDurationSec is the target duration of each fMP4/HLS segment.
	HLSSegmentDurationSec = 4
	hlsTailPollInterval   = 200 * time.Millisecond
	hlsWatchPollInterval  = 1500 * time.Millisecond
	hlsMinProbeBytes      = 16 << 10
)

// HLSSegment describes one immutable fMP4 media segment stored under HLSDir.
type HLSSegment struct {
	ID            string    `json:"id"`
	Generation    string    `json:"generation"`
	InitFile      string    `json:"init_file"`
	MediaFile     string    `json:"media_file"`
	StartTime     time.Time `json:"start_time"`
	DurationSec   float64   `json:"duration_sec"`
	Discontinuity bool      `json:"discontinuity,omitempty"`
}

// HLSManager maintains a rolling 6-hour set of fMP4/HLS segments on local SSD,
// produced both by tailing the active OBS .mkv recording in real time and by
// backfilling finalized .mkv chunks on startup.
type HLSManager struct {
	dvr *DVRManager

	mu               sync.Mutex
	segments         []HLSSegment
	backfilledChunks map[string]bool
	liveGen          string
	liveStartTime    time.Time
	livePath         string
}

type hlsPersistedState struct {
	Segments         []HLSSegment `json:"segments"`
	BackfilledChunks []string     `json:"backfilled_chunks,omitempty"`
}

// NewHLSManager creates an HLSManager backed by dvr.HLSDir() and loads any persisted state.
func NewHLSManager(dvr *DVRManager) *HLSManager {
	h := &HLSManager{
		dvr:              dvr,
		backfilledChunks: make(map[string]bool),
	}
	h.loadState()
	return h
}

func (h *HLSManager) statePath() string {
	dir := h.dvr.HLSDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "hls-state.json")
}

func backfillGenID(chunkID string) string {
	gen := "bf" + safeClipID(chunkID)
	if len(gen) > 20 {
		gen = gen[:20]
	}
	return gen
}

func (h *HLSManager) loadState() {
	p := h.statePath()
	if p == "" {
		return
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return
	}
	var st hlsPersistedState
	if err := json.Unmarshal(raw, &st); err != nil {
		return
	}
	dir := h.dvr.HLSDir()
	cutoff := time.Now().UTC().Add(-h.dvr.Retention())
	kept := make([]HLSSegment, 0, len(st.Segments))
	keptGens := make(map[string]bool)
	for _, seg := range st.Segments {
		if seg.StartTime.Add(time.Duration(seg.DurationSec * float64(time.Second))).Before(cutoff) {
			continue
		}
		if !fileNonEmpty(filepath.Join(dir, seg.InitFile)) || !fileNonEmpty(filepath.Join(dir, seg.MediaFile)) {
			continue
		}
		kept = append(kept, seg)
		keptGens[seg.Generation] = true
	}
	kept, deduped := dedupeOverlappingBackfillSegments(kept)
	sort.Slice(kept, func(i, j int) bool {
		if !kept[i].StartTime.Equal(kept[j].StartTime) {
			return kept[i].StartTime.Before(kept[j].StartTime)
		}
		return kept[i].ID < kept[j].ID
	})
	for i := range kept {
		kept[i].Discontinuity = i > 0 && kept[i].Generation != kept[i-1].Generation
	}
	keptGens = make(map[string]bool, len(kept))
	for _, seg := range kept {
		keptGens[seg.Generation] = true
	}
	h.segments = kept
	for _, cid := range st.BackfilledChunks {
		if cid != "" && keptGens[backfillGenID(cid)] {
			h.backfilledChunks[cid] = true
		}
	}
	if deduped {
		h.saveStateLocked()
	}
}

// dedupeOverlappingBackfillSegments removes redundant overlapping bf* generations (e.g., if an
// unfinalized file was previously backfilled multiple times as its ID changed), keeping the
// generation with more segments on overlap.
func dedupeOverlappingBackfillSegments(segs []HLSSegment) ([]HLSSegment, bool) {
	type genSpan struct {
		id    string
		start time.Time
		end   time.Time
		count int
	}
	byGen := make(map[string]*genSpan)
	for _, s := range segs {
		if !strings.HasPrefix(s.Generation, "bf") {
			continue
		}
		end := s.StartTime.Add(time.Duration(s.DurationSec * float64(time.Second)))
		gs, ok := byGen[s.Generation]
		if !ok {
			byGen[s.Generation] = &genSpan{id: s.Generation, start: s.StartTime, end: end, count: 1}
		} else {
			if s.StartTime.Before(gs.start) {
				gs.start = s.StartTime
			}
			if end.After(gs.end) {
				gs.end = end
			}
			gs.count++
		}
	}
	if len(byGen) <= 1 {
		return segs, false
	}
	spans := make([]*genSpan, 0, len(byGen))
	for _, gs := range byGen {
		spans = append(spans, gs)
	}
	// Prefer generations with more segments (then later end time, then lexicographical ID).
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].count != spans[j].count {
			return spans[i].count > spans[j].count
		}
		if !spans[i].end.Equal(spans[j].end) {
			return spans[i].end.After(spans[j].end)
		}
		return spans[i].id > spans[j].id
	})
	var accepted []*genSpan
	dropped := make(map[string]bool)
	for _, cand := range spans {
		candDur := cand.end.Sub(cand.start).Seconds()
		conflict := false
		for _, acc := range accepted {
			ovStart := cand.start
			if acc.start.After(ovStart) {
				ovStart = acc.start
			}
			ovEnd := cand.end
			if acc.end.Before(ovEnd) {
				ovEnd = acc.end
			}
			overlap := ovEnd.Sub(ovStart).Seconds()
			if overlap > 0 {
				minDur := candDur
				if accDur := acc.end.Sub(acc.start).Seconds(); accDur < minDur {
					minDur = accDur
				}
				if minDur <= 0 || overlap >= minDur*0.5 {
					conflict = true
					break
				}
			}
		}
		if conflict {
			dropped[cand.id] = true
		} else {
			accepted = append(accepted, cand)
		}
	}
	if len(dropped) == 0 {
		return segs, false
	}
	out := make([]HLSSegment, 0, len(segs))
	for _, s := range segs {
		if !dropped[s.Generation] {
			out = append(out, s)
		}
	}
	return out, true
}

func (h *HLSManager) saveStateLocked() {
	p := h.statePath()
	if p == "" {
		return
	}
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	chunkIDs := make([]string, 0, len(h.backfilledChunks))
	for cid := range h.backfilledChunks {
		chunkIDs = append(chunkIDs, cid)
	}
	sort.Strings(chunkIDs)
	raw, err := json.Marshal(hlsPersistedState{
		Segments:         h.segments,
		BackfilledChunks: chunkIDs,
	})
	if err != nil {
		return
	}
	tmp := p + ".tmp"
	if os.WriteFile(tmp, raw, 0o644) == nil {
		if os.Rename(tmp, p) != nil {
			_ = os.Remove(tmp)
		}
	}
}

// Segments returns a snapshot of all live HLS segments within retention, sorted oldest to newest.
func (h *HLSManager) Segments() []HLSSegment {
	h.mu.Lock()
	defer h.mu.Unlock()
	cutoff := time.Now().UTC().Add(-h.dvr.Retention())
	out := make([]HLSSegment, 0, len(h.segments))
	for _, seg := range h.segments {
		end := seg.StartTime.Add(time.Duration(seg.DurationSec * float64(time.Second)))
		if !end.Before(cutoff) {
			out = append(out, seg)
		}
	}
	return out
}

// LiveRecordingInfo returns the currently tailed active recording path and its observed start time.
func (h *HLSManager) LiveRecordingInfo() (string, time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.livePath, h.liveStartTime
}

// Prune removes expired HLS segments and unreferenced init/m4s/m3u8 files from HLSDir.
func (h *HLSManager) Prune() int {
	dir := h.dvr.HLSDir()
	if dir == "" {
		return 0
	}
	h.mu.Lock()
	cutoff := time.Now().UTC().Add(-h.dvr.Retention())
	kept := make([]HLSSegment, 0, len(h.segments))
	refFiles := make(map[string]bool)
	liveGen := h.liveGen
	for _, seg := range h.segments {
		end := seg.StartTime.Add(time.Duration(seg.DurationSec * float64(time.Second)))
		if end.Before(cutoff) {
			continue
		}
		kept = append(kept, seg)
		refFiles[seg.InitFile] = true
		refFiles[seg.MediaFile] = true
	}
	if len(kept) != len(h.segments) {
		h.segments = kept
		h.saveStateLocked()
	}
	h.mu.Unlock()

	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	minAge := time.Now().Add(-2 * time.Minute)
	deleted := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if name == "hls-state.json" || name == "hls-state.json.tmp" || refFiles[name] {
			continue
		}
		if liveGen != "" && strings.Contains(name, liveGen) {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(minAge) {
			continue
		}
		lower := strings.ToLower(name)
		if strings.HasSuffix(lower, ".m4s") || strings.HasSuffix(lower, ".mp4") || strings.HasSuffix(lower, ".m3u8") || strings.HasSuffix(lower, ".tmp") {
			if os.Remove(filepath.Join(dir, name)) == nil {
				deleted++
			}
		}
	}
	return deleted
}

// BackfillChunks generates HLS segments for finalized DVR chunks not yet covered by segments
// (e.g., on daemon startup or upgrade). Chunks are processed newest-first so recent footage is
// playable immediately. If maxChunks > 0, at most maxChunks unbackfilled chunks are processed in
// this call and remaining is true when more unbackfilled chunks still need processing.
func (h *HLSManager) BackfillChunks(ctx context.Context, chunks []DVRChunk, lowBitrate bool, maxChunks int) (added int, remaining bool) {
	dir := h.dvr.HLSDir()
	if dir == "" || len(chunks) == 0 {
		return 0, false
	}
	ffmpegBin, err := exec.LookPath(h.dvr.ffmpegPath)
	if err != nil {
		return 0, false
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, false
	}

	attempted := 0
	for i := len(chunks) - 1; i >= 0; i-- {
		ch := chunks[i]
		if ctx.Err() != nil {
			break
		}
		// Never backfill an unfinalized recording whose duration header has not been written yet.
		if ch.DurationSec <= 0 || ch.StartTime.IsZero() || !ch.EndTime.After(ch.StartTime) {
			continue
		}
		h.mu.Lock()
		already := h.backfilledChunks[ch.ID] || h.rangeCoveredLocked(ch.StartTime, ch.EndTime)
		h.mu.Unlock()
		if already {
			continue
		}
		if maxChunks > 0 && attempted >= maxChunks {
			remaining = true
			break
		}
		attempted++

		gen := backfillGenID(ch.ID)
		inputPath := ch.Path
		if abs, absErr := filepath.Abs(ch.Path); absErr == nil {
			inputPath = abs
		}
		audioCodec := h.probeAudioCodec(ctx, inputPath)
		initFile := fmt.Sprintf("init-%s.mp4", gen)
		segPattern := fmt.Sprintf("seg-%s-%%06d.m4s", gen)
		m3u8Name := fmt.Sprintf("gen-%s.m3u8", gen)
		m3u8Path := filepath.Join(dir, m3u8Name)

		args := buildHLSFFmpegArgs(inputPath, false, lowBitrate, audioCodec, initFile, segPattern, m3u8Name)
		cmd := exec.CommandContext(ctx, ffmpegBin, args...)
		cmd.Dir = dir
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			h.dvr.logger.Warn("HLS backfill failed for chunk", "chunk_id", ch.ID, "err", err, "stderr", strings.TrimSpace(stderr.String()))
			_ = os.Remove(m3u8Path)
			continue
		}

		entries, parseErr := ParseHLSPlaylist(m3u8Path)
		_ = os.Remove(m3u8Path)
		if parseErr != nil || len(entries) == 0 {
			continue
		}
		if !fileNonEmpty(filepath.Join(dir, initFile)) {
			h.dvr.logger.Warn("HLS backfill missing init segment", "chunk_id", ch.ID, "init_file", initFile)
			continue
		}
		ready := make([]parsedPlaylistEntry, 0, len(entries))
		for _, e := range entries {
			if fileNonEmpty(filepath.Join(dir, e.MediaFile)) {
				ready = append(ready, e)
			}
		}
		if len(ready) == 0 {
			continue
		}

		baseStart := ch.StartTime.UTC()
		if baseStart.IsZero() {
			var totalDur float64
			for _, e := range ready {
				totalDur += e.DurationSec
			}
			baseStart = ch.EndTime.UTC().Add(-time.Duration(totalDur * float64(time.Second)))
		}
		newSegs := entriesToSegments(gen, initFile, baseStart, ready)
		if len(newSegs) == 0 {
			continue
		}

		h.mu.Lock()
		h.backfilledChunks[ch.ID] = true
		h.mergeSegmentsLocked(newSegs)
		h.saveStateLocked()
		h.mu.Unlock()
		added++
	}
	return added, remaining
}

func (h *HLSManager) rangeCoveredLocked(start, end time.Time) bool {
	if start.IsZero() || end.IsZero() || !end.After(start) {
		return false
	}
	// Consider a chunk covered if at least one existing segment overlaps its middle half.
	mid := start.Add(end.Sub(start) / 2)
	for _, seg := range h.segments {
		segEnd := seg.StartTime.Add(time.Duration(seg.DurationSec * float64(time.Second)))
		if !seg.StartTime.After(mid) && !segEnd.Before(mid) {
			return true
		}
	}
	return false
}

// TailActiveFile continuously tails activePath (an actively written OBS .mkv file) into ffmpeg,
// emitting ~4s fMP4/HLS segments into HLSDir until ctx is canceled or shouldStop returns true.
// It calls onNewSegments whenever one or more new segments become available on disk.
func (h *HLSManager) TailActiveFile(
	ctx context.Context,
	activePath string,
	lowBitrate bool,
	shouldStop func() bool,
	onNewSegments func(),
) error {
	dir := h.dvr.HLSDir()
	if dir == "" {
		return errors.New("HLS directory is not configured")
	}
	ffmpegBin, err := exec.LookPath(h.dvr.ffmpegPath)
	if err != nil {
		return fmt.Errorf("ffmpeg not available for live HLS: %w", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create HLS dir: %w", err)
	}

	// Wait briefly until OBS writes enough bytes for a valid Matroska header.
	startAnchor := time.Now().UTC()
	for {
		if ctx.Err() != nil || (shouldStop != nil && shouldStop()) {
			return nil
		}
		info, err := os.Stat(activePath)
		if err == nil && info.Mode().IsRegular() && info.Size() >= hlsMinProbeBytes {
			// If the file already existed before we started tailing, anchor to its mod time minus probed duration.
			if h.dvr.ffprobePath != "" {
				if ffprobeBin, lookErr := exec.LookPath(h.dvr.ffprobePath); lookErr == nil {
					pCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
					if dur, pErr := probeDuration(pCtx, ffprobeBin, activePath); pErr == nil && dur > 0 {
						startAnchor = info.ModTime().UTC().Add(-time.Duration(dur * float64(time.Second)))
					}
					cancel()
				}
			}
			break
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(hlsTailPollInterval):
		}
	}

	audioCodec := h.probeAudioCodec(ctx, activePath)
	gen := fmt.Sprintf("l%d", time.Now().UTC().UnixMilli())
	initFile := fmt.Sprintf("init-%s.mp4", gen)
	segPattern := fmt.Sprintf("seg-%s-%%06d.m4s", gen)
	m3u8Name := fmt.Sprintf("gen-%s.m3u8", gen)
	m3u8Path := filepath.Join(dir, m3u8Name)

	h.mu.Lock()
	h.liveGen = gen
	h.liveStartTime = startAnchor
	h.livePath = activePath
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		if h.liveGen == gen {
			h.liveGen = ""
			h.livePath = ""
		}
		h.mu.Unlock()
		_ = os.Remove(m3u8Path)
	}()

	args := buildHLSFFmpegArgs("pipe:0", true, lowBitrate, audioCodec, initFile, segPattern, m3u8Name)
	cmd := exec.CommandContext(ctx, ffmpegBin, args...)
	cmd.Dir = dir
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("open ffmpeg stdin pipe: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return fmt.Errorf("start live HLS ffmpeg: %w", err)
	}

	watchCtx, cancelWatch := context.WithCancel(ctx)
	watchDone := make(chan struct{})
	seenCount := 0
	ingestPlaylist := func() {
		entries, err := ParseHLSPlaylist(m3u8Path)
		if err != nil || len(entries) <= seenCount {
			return
		}
		if !fileNonEmpty(filepath.Join(dir, initFile)) {
			return
		}
		// Only ingest entries whose .m4s file is present and non-empty.
		ready := entries
		for len(ready) > seenCount {
			last := ready[len(ready)-1]
			if fileNonEmpty(filepath.Join(dir, last.MediaFile)) {
				break
			}
			ready = ready[:len(ready)-1]
		}
		if len(ready) <= seenCount {
			return
		}
		allGenSegs := entriesToSegments(gen, initFile, startAnchor, ready)
		newSegs := allGenSegs[seenCount:]
		seenCount = len(allGenSegs)
		if len(newSegs) == 0 {
			return
		}
		h.mu.Lock()
		h.mergeSegmentsLocked(newSegs)
		h.saveStateLocked()
		h.mu.Unlock()
		if onNewSegments != nil {
			onNewSegments()
		}
	}

	go func() {
		defer close(watchDone)
		ticker := time.NewTicker(hlsWatchPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-watchCtx.Done():
				return
			case <-ticker.C:
				ingestPlaylist()
			}
		}
	}()

	// Tail activePath into ffmpeg stdin until stopped or canceled.
	tailErr := tailFileToWriter(ctx, activePath, stdin, shouldStop)
	_ = stdin.Close()
	waitErr := cmd.Wait()
	// Stop watcher goroutine cleanly before the final ingest pass so seenCount is race-free.
	cancelWatch()
	<-watchDone
	ingestPlaylist()

	if ctx.Err() != nil {
		return nil
	}
	if tailErr != nil && waitErr != nil {
		return fmt.Errorf("live HLS tail (%v) / ffmpeg (%w: %s)", tailErr, waitErr, strings.TrimSpace(stderr.String()))
	}
	if waitErr != nil && (shouldStop == nil || !shouldStop()) {
		return fmt.Errorf("live HLS ffmpeg exited: %w (%s)", waitErr, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// tailFileToWriter streams bytes from path to dst, polling for appended bytes on EOF until
// ctx is canceled or shouldStop returns true (after draining any final bytes).
func tailFileToWriter(ctx context.Context, path string, dst io.Writer, shouldStop func() bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	buf := make([]byte, 64<<10)
	for {
		n, readErr := f.Read(buf)
		if n > 0 {
			if _, wErr := dst.Write(buf[:n]); wErr != nil {
				return wErr
			}
		}
		if readErr == io.EOF {
			if ctx.Err() != nil {
				return nil
			}
			if shouldStop != nil && shouldStop() {
				// One last drain pass in case OBS flushed final bytes right before switching files.
				for {
					dn, derr := f.Read(buf)
					if dn > 0 {
						if _, wErr := dst.Write(buf[:dn]); wErr != nil {
							return wErr
						}
					}
					if derr != nil {
						return nil
					}
				}
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(hlsTailPollInterval):
			}
			continue
		}
		if readErr != nil {
			return readErr
		}
	}
}

func (h *HLSManager) mergeSegmentsLocked(newSegs []HLSSegment) {
	if len(newSegs) == 0 {
		return
	}
	existing := make(map[string]struct{}, len(h.segments))
	for _, s := range h.segments {
		existing[s.ID] = struct{}{}
	}
	for _, s := range newSegs {
		if _, dup := existing[s.ID]; dup {
			continue
		}
		h.segments = append(h.segments, s)
		existing[s.ID] = struct{}{}
	}
	sort.Slice(h.segments, func(i, j int) bool {
		if !h.segments[i].StartTime.Equal(h.segments[j].StartTime) {
			return h.segments[i].StartTime.Before(h.segments[j].StartTime)
		}
		return h.segments[i].ID < h.segments[j].ID
	})
	// Recompute Discontinuity flags cleanly based on Generation transitions.
	for i := range h.segments {
		h.segments[i].Discontinuity = i > 0 && h.segments[i].Generation != h.segments[i-1].Generation
	}
}

func (h *HLSManager) probeAudioCodec(ctx context.Context, path string) string {
	if h.dvr.ffprobePath == "" {
		return ""
	}
	ffprobeBin, err := exec.LookPath(h.dvr.ffprobePath)
	if err != nil {
		return ""
	}
	pCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(pCtx, ffprobeBin,
		"-v", "error",
		"-select_streams", "a:0",
		"-show_entries", "stream=codec_name",
		"-of", "default=noprint_wrappers=1:nokey=1",
		path,
	)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(string(out)))
}

func buildHLSFFmpegArgs(input string, isPipe, lowBitrate bool, audioCodec, initFile, segPattern, m3u8Path string) []string {
	args := []string{"-y", "-hide_banner", "-loglevel", "error"}
	if isPipe {
		args = append(args, "-f", "matroska")
	}
	args = append(args, "-i", input, "-map", "0:v:0", "-map", "0:a:0?")
	if lowBitrate {
		args = append(args,
			"-vf", "scale=-2:min(720\\,ih)",
			"-r", "30",
			"-c:v", "libx264", "-preset", "veryfast",
			"-b:v", "2000k", "-maxrate", "2400k", "-bufsize", "4000k",
			"-g", "60", "-keyint_min", "60",
			"-c:a", "aac", "-b:a", "128k",
		)
	} else {
		args = append(args, "-c:v", "copy")
		if audioCodec == "aac" {
			args = append(args, "-c:a", "copy")
		} else {
			// Transcode non-AAC audio (Opus/PCM/FLAC) to AAC for iOS Safari fMP4/HLS compatibility.
			args = append(args, "-c:a", "aac", "-b:a", "160k")
		}
	}
	args = append(args,
		"-f", "hls",
		"-hls_time", strconv.Itoa(HLSSegmentDurationSec),
		"-hls_list_size", "0",
		"-hls_segment_type", "fmp4",
		"-hls_flags", "independent_segments+temp_file",
		"-hls_fmp4_init_filename", initFile,
		"-hls_segment_filename", segPattern,
		m3u8Path,
	)
	return args
}

type parsedPlaylistEntry struct {
	DurationSec float64
	MediaFile   string
}

// ParseHLSPlaylist reads an ffmpeg-generated HLS media playlist and returns its segment entries.
func ParseHLSPlaylist(path string) ([]parsedPlaylistEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var (
		out     []parsedPlaylistEntry
		nextDur float64
		hasDur  bool
	)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXTINF:") {
			val := strings.TrimPrefix(line, "#EXTINF:")
			if idx := strings.IndexByte(val, ','); idx >= 0 {
				val = val[:idx]
			}
			if d, err := strconv.ParseFloat(strings.TrimSpace(val), 64); err == nil && d > 0 {
				nextDur = d
				hasDur = true
			}
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		if hasDur {
			out = append(out, parsedPlaylistEntry{
				DurationSec: nextDur,
				MediaFile:   filepath.Base(line),
			})
			hasDur = false
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func entriesToSegments(gen, initFile string, baseStart time.Time, entries []parsedPlaylistEntry) []HLSSegment {
	out := make([]HLSSegment, 0, len(entries))
	offsetSec := 0.0
	for i, e := range entries {
		segStart := baseStart.Add(time.Duration(offsetSec * float64(time.Second))).UTC()
		out = append(out, HLSSegment{
			ID:          fmt.Sprintf("%s-%06d", gen, i),
			Generation:  gen,
			InitFile:    initFile,
			MediaFile:   e.MediaFile,
			StartTime:   segStart,
			DurationSec: e.DurationSec,
		})
		offsetSec += e.DurationSec
	}
	return out
}

func fileNonEmpty(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

// ExtractFromHLS extracts [startTime, endTime] into <clipsDir>/<clipID>.mp4 by concatenating
// the covering fMP4/HLS segments. Used as a fallback when OBS cannot split the active .mkv.
func (m *DVRManager) ExtractFromHLS(ctx context.Context, segments []HLSSegment, startTime, endTime time.Time, clipID string) (DVRExtractResult, error) {
	safeID := safeClipID(clipID)
	if safeID == "" {
		return DVRExtractResult{}, errors.New("invalid clip ID")
	}
	if !endTime.After(startTime) {
		return DVRExtractResult{}, errors.New("end time must be after start time")
	}
	ffmpegBin, err := exec.LookPath(m.ffmpegPath)
	if err != nil {
		return DVRExtractResult{}, fmt.Errorf("ffmpeg not available for clip extraction: %w", err)
	}
	hlsDir := m.HLSDir()
	if hlsDir == "" {
		return DVRExtractResult{}, errors.New("HLS directory is not configured")
	}

	var selected []HLSSegment
	for _, seg := range segments {
		segEnd := seg.StartTime.Add(time.Duration(seg.DurationSec * float64(time.Second)))
		if !segEnd.After(startTime) || !seg.StartTime.Before(endTime) {
			continue
		}
		if fileNonEmpty(filepath.Join(hlsDir, seg.InitFile)) && fileNonEmpty(filepath.Join(hlsDir, seg.MediaFile)) {
			selected = append(selected, seg)
		}
	}
	if len(selected) == 0 {
		return DVRExtractResult{}, errors.New("no HLS segments overlap requested time range")
	}

	if err := os.MkdirAll(m.clipsDir, 0o755); err != nil {
		return DVRExtractResult{}, fmt.Errorf("create clips dir: %w", err)
	}
	if err := os.MkdirAll(m.tempDir, 0o755); err != nil {
		return DVRExtractResult{}, fmt.Errorf("create temp dir: %w", err)
	}

	// Build one temporary fMP4 per contiguous generation (init + m4s bytes), then concat with ffmpeg.
	var genFiles []string
	defer func() {
		for _, p := range genFiles {
			_ = os.Remove(p)
		}
	}()

	var coveredStart time.Time
	var coveredEnd time.Time
	for i := 0; i < len(selected); {
		gen := selected[i].Generation
		initPath := filepath.Join(hlsDir, selected[i].InitFile)
		partPath := filepath.Join(m.tempDir, fmt.Sprintf("hls-part-%s-%d.mp4", safeID, len(genFiles)))
		outF, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return DVRExtractResult{}, fmt.Errorf("create temp HLS part: %w", err)
		}
		genFiles = append(genFiles, partPath)
		if _, err := copyFileToWriter(outF, initPath); err != nil {
			_ = outF.Close()
			return DVRExtractResult{}, fmt.Errorf("copy HLS init: %w", err)
		}
		for i < len(selected) && selected[i].Generation == gen {
			seg := selected[i]
			if coveredStart.IsZero() {
				coveredStart = seg.StartTime
			}
			coveredEnd = seg.StartTime.Add(time.Duration(seg.DurationSec * float64(time.Second)))
			if _, err := copyFileToWriter(outF, filepath.Join(hlsDir, seg.MediaFile)); err != nil {
				_ = outF.Close()
				return DVRExtractResult{}, fmt.Errorf("copy HLS segment %s: %w", seg.MediaFile, err)
			}
			i++
		}
		if err := outF.Close(); err != nil {
			return DVRExtractResult{}, fmt.Errorf("close temp HLS part: %w", err)
		}
	}

	clampedStart := startTime
	if clampedStart.Before(coveredStart) {
		clampedStart = coveredStart
	}
	clampedEnd := endTime
	if clampedEnd.After(coveredEnd) {
		clampedEnd = coveredEnd
	}
	trimStartSec := clampedStart.Sub(coveredStart).Seconds()
	if trimStartSec < 0 {
		trimStartSec = 0
	}
	durationSec := clampedEnd.Sub(clampedStart).Seconds()
	if durationSec <= 0 {
		return DVRExtractResult{}, errors.New("requested clip duration must be positive")
	}

	outPath := filepath.Join(m.clipsDir, safeID+".mp4")
	tmpPath := outPath + ".tmp.mp4"
	_ = os.Remove(tmpPath)

	var baseArgs []string
	if len(genFiles) == 1 {
		baseArgs = []string{"-y", "-hide_banner", "-loglevel", "error"}
		if trimStartSec > 0.001 {
			baseArgs = append(baseArgs, "-ss", fmt.Sprintf("%.3f", trimStartSec))
		}
		baseArgs = append(baseArgs, "-i", genFiles[0], "-t", fmt.Sprintf("%.3f", durationSec), "-map", "0:v:0", "-map", "0:a:0?")
	} else {
		listPath := filepath.Join(m.tempDir, "concat-hls-"+safeID+".txt")
		var b strings.Builder
		for _, p := range genFiles {
			escaped := strings.ReplaceAll(filepath.ToSlash(p), "'", "'\\''")
			b.WriteString("file '" + escaped + "'\n")
		}
		if err := os.WriteFile(listPath, []byte(b.String()), 0o644); err != nil {
			return DVRExtractResult{}, fmt.Errorf("write HLS concat list: %w", err)
		}
		defer os.Remove(listPath)
		baseArgs = []string{"-y", "-hide_banner", "-loglevel", "error", "-f", "concat", "-safe", "0", "-i", listPath}
		if trimStartSec > 0.001 {
			baseArgs = append(baseArgs, "-ss", fmt.Sprintf("%.3f", trimStartSec))
		}
		baseArgs = append(baseArgs, "-t", fmt.Sprintf("%.3f", durationSec), "-map", "0:v:0", "-map", "0:a:0?")
	}

	args := append(baseArgs, "-c", "copy", "-avoid_negative_ts", "make_zero", "-movflags", "+faststart", tmpPath)
	cmd := exec.CommandContext(ctx, ffmpegBin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		_ = os.Remove(tmpPath)
		return DVRExtractResult{}, fmt.Errorf("ffmpeg HLS extract: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	info, err := os.Stat(tmpPath)
	if err != nil || info.Size() <= 0 {
		_ = os.Remove(tmpPath)
		return DVRExtractResult{}, errors.New("ffmpeg produced an empty HLS clip")
	}
	if err := os.Rename(tmpPath, outPath); err != nil {
		_ = os.Remove(tmpPath)
		return DVRExtractResult{}, fmt.Errorf("finalize HLS clip: %w", err)
	}

	return DVRExtractResult{
		Path:        outPath,
		Filename:    filepath.Base(outPath),
		ChunkCount:  len(selected),
		DurationSec: durationSec,
		SizeBytes:   info.Size(),
	}, nil
}

func copyFileToWriter(dst io.Writer, srcPath string) (int64, error) {
	f, err := os.Open(srcPath)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return io.Copy(dst, f)
}
