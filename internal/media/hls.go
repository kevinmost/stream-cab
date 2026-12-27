package media

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// HLSSegmentDurationSec is the target duration of each fMP4/HLS segment.
	HLSSegmentDurationSec   = 4
	hlsTailPollInterval     = 200 * time.Millisecond
	hlsWatchPollInterval    = 1500 * time.Millisecond
	hlsMinProbeBytes        = 16 << 10
	hlsBackfillFailCooldown = 5 * time.Minute
)

var obsFilenameTimeRe = regexp.MustCompile(`(\d{4}-\d{2}-\d{2})[ _](\d{2}-\d{2}-\d{2})(?:\.[^.]+)?$`)

// HLSSegment describes one immutable fMP4 media segment stored under HLSDir.
type HLSSegment struct {
	ID            string    `json:"id"`
	Generation    string    `json:"generation"`
	SourcePath    string    `json:"source_path,omitempty"`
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

	mu                sync.Mutex
	segments          []HLSSegment
	backfilledChunks  map[string]bool
	backfilledGens    map[string]string
	backfillFailUntil map[string]time.Time
	liveAnchors       map[string]time.Time
	liveAnchorPaths   map[string]string
	mediaSeqBase      int64
	discSeqBase       int64
	playlistEpoch     int64
	publishedHead     time.Time
	liveGen           string
	liveStartTime     time.Time
	livePath          string
}

type hlsPersistedState struct {
	Segments         []HLSSegment         `json:"segments"`
	BackfilledChunks []string             `json:"backfilled_chunks,omitempty"`
	BackfilledGens   map[string]string    `json:"backfilled_gens,omitempty"`
	LiveAnchors      map[string]time.Time `json:"live_anchors,omitempty"`
	MediaSeqBase     int64                `json:"media_seq_base,omitempty"`
	DiscSeqBase      int64                `json:"disc_seq_base,omitempty"`
	PlaylistEpoch    int64                `json:"playlist_epoch,omitempty"`
	PublishedHead    time.Time            `json:"published_head,omitempty"`
}

// NewHLSManager creates an HLSManager backed by dvr.HLSDir() and loads any persisted state.
func NewHLSManager(dvr *DVRManager) *HLSManager {
	h := &HLSManager{
		dvr:               dvr,
		backfilledChunks:  make(map[string]bool),
		backfilledGens:    make(map[string]string),
		backfillFailUntil: make(map[string]time.Time),
		liveAnchors:       make(map[string]time.Time),
		liveAnchorPaths:   make(map[string]string),
		playlistEpoch:     1,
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

func backfillGenID(chunkID string, lowBitrate bool) string {
	stem := safeClipID(chunkID)
	if len(stem) > 17 {
		stem = stem[:17]
	}
	q := "s"
	if lowBitrate {
		q = "l"
	}
	var rnd [2]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		t := time.Now().UnixNano()
		rnd[0] = byte(t)
		rnd[1] = byte(t >> 8)
	}
	return "bf" + stem + q + hex.EncodeToString(rnd[:])
}

func legacyBackfillGenID(chunkID string) string {
	gen := "bf" + safeClipID(chunkID)
	if len(gen) > 20 {
		gen = gen[:20]
	}
	return gen
}

func sortHLSSegments(segs []HLSSegment) {
	sort.Slice(segs, func(i, j int) bool {
		if !segs[i].StartTime.Equal(segs[j].StartTime) {
			return segs[i].StartTime.Before(segs[j].StartTime)
		}
		return segs[i].ID < segs[j].ID
	})
}

func recomputeDiscontinuities(segs []HLSSegment) {
	for i := range segs {
		segs[i].Discontinuity = i > 0 && segs[i].Generation != segs[i-1].Generation
	}
}

func publishedSlice(segs []HLSSegment, publishedHead time.Time) []HLSSegment {
	if publishedHead.IsZero() || len(segs) == 0 {
		return nil
	}
	out := make([]HLSSegment, 0, len(segs))
	for _, seg := range segs {
		if !seg.StartTime.Before(publishedHead) {
			out = append(out, seg)
		}
	}
	return out
}

// advancePlaylistSeq calculates how many published segments and discontinuity transitions
// rolled off the front when transitioning from prevPub to keptPub (both sorted oldest to newest).
func advancePlaylistSeq(prevPub, keptPub []HLSSegment) (droppedSegs, droppedDisc int64) {
	if len(prevPub) == 0 || len(keptPub) == len(prevPub) {
		return 0, 0
	}
	droppedSegs = int64(len(prevPub) - len(keptPub))
	if len(keptPub) == 0 {
		for i := 1; i < len(prevPub); i++ {
			if prevPub[i].Generation != prevPub[i-1].Generation {
				droppedDisc++
			}
		}
		return droppedSegs, droppedDisc
	}
	keptIDs := make(map[string]struct{}, len(keptPub))
	for _, s := range keptPub {
		keptIDs[s.ID] = struct{}{}
	}
	firstKeptIdx := len(prevPub)
	for i, s := range prevPub {
		if _, ok := keptIDs[s.ID]; ok {
			firstKeptIdx = i
			break
		}
	}
	for i := 1; i <= firstKeptIdx && i < len(prevPub); i++ {
		if prevPub[i].Generation != prevPub[i-1].Generation {
			droppedDisc++
		}
	}
	return droppedSegs, droppedDisc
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
	h.mediaSeqBase = st.MediaSeqBase
	h.discSeqBase = st.DiscSeqBase
	if st.PlaylistEpoch > 0 {
		h.playlistEpoch = st.PlaylistEpoch
	} else {
		h.playlistEpoch = 1
	}
	h.publishedHead = st.PublishedHead.UTC()
	if st.PublishedHead.IsZero() {
		h.publishedHead = time.Time{}
	}
	for k, v := range st.LiveAnchors {
		norm := normalizeTrackKey(k)
		if norm != "" && !v.IsZero() {
			h.liveAnchors[norm] = v.UTC()
		}
	}

	sortHLSSegments(st.Segments)
	prevPub := publishedSlice(st.Segments, h.publishedHead)

	dir := h.dvr.HLSDir()
	cutoff := time.Now().UTC().Add(-h.dvr.Retention())
	kept := make([]HLSSegment, 0, len(st.Segments))
	for _, seg := range st.Segments {
		if seg.StartTime.Add(time.Duration(seg.DurationSec * float64(time.Second))).Before(cutoff) {
			continue
		}
		if !fileNonEmpty(filepath.Join(dir, seg.InitFile)) || !fileNonEmpty(filepath.Join(dir, seg.MediaFile)) {
			continue
		}
		if seg.SourcePath != "" {
			seg.SourcePath = normalizeTrackKey(seg.SourcePath)
		}
		kept = append(kept, seg)
	}

	stateChanged := false
	if !h.publishedHead.IsZero() {
		keptPub := publishedSlice(kept, h.publishedHead)
		droppedSegs, droppedDisc := advancePlaylistSeq(prevPub, keptPub)
		if droppedSegs > 0 || droppedDisc > 0 {
			h.mediaSeqBase += droppedSegs
			h.discSeqBase += droppedDisc
			stateChanged = true
		}
		if len(keptPub) > 0 && keptPub[0].StartTime.After(h.publishedHead) {
			h.publishedHead = keptPub[0].StartTime
			stateChanged = true
		}
	}

	kept, deduped := dedupeOverlappingSegments(kept)
	if deduped {
		stateChanged = true
	}
	sortHLSSegments(kept)
	recomputeDiscontinuities(kept)

	keptGens := make(map[string]bool, len(kept))
	for _, seg := range kept {
		keptGens[seg.Generation] = true
	}
	h.segments = kept
	for cid, gen := range st.BackfilledGens {
		if cid != "" && gen != "" && keptGens[gen] {
			h.backfilledChunks[cid] = true
			h.backfilledGens[cid] = gen
		}
	}
	for _, cid := range st.BackfilledChunks {
		if cid == "" || h.backfilledChunks[cid] {
			continue
		}
		legGen := legacyBackfillGenID(cid)
		if keptGens[legGen] {
			h.backfilledChunks[cid] = true
			h.backfilledGens[cid] = legGen
		}
	}
	if stateChanged {
		h.saveStateLocked()
	}
}

// dedupeOverlappingSegments removes redundant overlapping generations (bf* vs bf*, l* vs l*,
// or l* vs bf*) for the same time span or source path, preferring the generation with more
// segments and preferring finalized bf* over partial/tied l*.
func dedupeOverlappingSegments(segs []HLSSegment) ([]HLSSegment, bool) {
	type genSpan struct {
		id         string
		isBackfill bool
		sourcePath string
		start      time.Time
		end        time.Time
		count      int
	}
	byGen := make(map[string]*genSpan)
	for _, s := range segs {
		end := s.StartTime.Add(time.Duration(s.DurationSec * float64(time.Second)))
		gs, ok := byGen[s.Generation]
		if !ok {
			byGen[s.Generation] = &genSpan{
				id:         s.Generation,
				isBackfill: strings.HasPrefix(s.Generation, "bf"),
				sourcePath: normalizeTrackKey(s.SourcePath),
				start:      s.StartTime,
				end:        end,
				count:      1,
			}
		} else {
			if s.StartTime.Before(gs.start) {
				gs.start = s.StartTime
			}
			if end.After(gs.end) {
				gs.end = end
			}
			if gs.sourcePath == "" && s.SourcePath != "" {
				gs.sourcePath = normalizeTrackKey(s.SourcePath)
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
	// Prefer generations with more segments, then finalized bf* over l*, then later end time, then ID.
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].count != spans[j].count {
			return spans[i].count > spans[j].count
		}
		if spans[i].isBackfill != spans[j].isBackfill {
			return spans[i].isBackfill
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
				sameSource := cand.sourcePath != "" && acc.sourcePath != "" && cand.sourcePath == acc.sourcePath
				minDur := candDur
				if accDur := acc.end.Sub(acc.start).Seconds(); accDur < minDur {
					minDur = accDur
				}
				if sameSource || minDur <= 0 || overlap >= minDur*0.5 {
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
	var bfGens map[string]string
	if len(h.backfilledGens) > 0 {
		bfGens = make(map[string]string, len(h.backfilledGens))
		for k, v := range h.backfilledGens {
			bfGens[k] = v
		}
	}
	var anchors map[string]time.Time
	if len(h.liveAnchors) > 0 {
		anchors = make(map[string]time.Time, len(h.liveAnchors))
		for k, v := range h.liveAnchors {
			anchors[k] = v
		}
	}
	epoch := h.playlistEpoch
	if epoch <= 0 {
		epoch = 1
	}
	raw, err := json.Marshal(hlsPersistedState{
		Segments:         h.segments,
		BackfilledChunks: chunkIDs,
		BackfilledGens:   bfGens,
		LiveAnchors:      anchors,
		MediaSeqBase:     h.mediaSeqBase,
		DiscSeqBase:      h.discSeqBase,
		PlaylistEpoch:    epoch,
		PublishedHead:    h.publishedHead,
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

func (h *HLSManager) retainedSegmentsLocked() []HLSSegment {
	cutoff := time.Now().UTC().Add(-h.dvr.Retention())
	out := make([]HLSSegment, 0, len(h.segments))
	for _, seg := range h.segments {
		end := seg.StartTime.Add(time.Duration(seg.DurationSec * float64(time.Second)))
		if !end.Before(cutoff) {
			out = append(out, seg)
		}
	}
	sortHLSSegments(out)
	return out
}

// Segments returns a snapshot of all live HLS segments within retention, sorted oldest to newest.
func (h *HLSManager) Segments() []HLSSegment {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.retainedSegmentsLocked()
}

// PlaylistSnapshot returns the currently published HLS playlist window along with monotonic
// media sequence, discontinuity sequence, and playlist epoch counters. Older backfilled segments
// before publishedHead are held back until UnlockBackfillWindow is called.
func (h *HLSManager) PlaylistSnapshot() (segs []HLSSegment, mediaSeq int64, discSeq int64, epoch int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	retained := h.retainedSegmentsLocked()
	if h.playlistEpoch <= 0 {
		h.playlistEpoch = 1
	}
	if h.publishedHead.IsZero() && len(retained) > 0 {
		h.publishedHead = retained[0].StartTime
		h.saveStateLocked()
	}
	visible := publishedSlice(retained, h.publishedHead)
	recomputeDiscontinuities(visible)
	return visible, h.mediaSeqBase, h.discSeqBase, h.playlistEpoch
}

// UnlockBackfillWindow reveals older retained segments that completed background backfill before
// the current publishedHead by advancing playlistEpoch and resetting sequence bases to 0.
func (h *HLSManager) UnlockBackfillWindow() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	retained := h.retainedSegmentsLocked()
	if len(retained) == 0 || h.publishedHead.IsZero() {
		return false
	}
	if !retained[0].StartTime.Before(h.publishedHead) {
		return false
	}
	h.publishedHead = retained[0].StartTime
	if h.playlistEpoch <= 0 {
		h.playlistEpoch = 1
	} else {
		h.playlistEpoch++
	}
	h.mediaSeqBase = 0
	h.discSeqBase = 0
	h.saveStateLocked()
	return true
}

// LiveRecordingInfo returns the currently tailed active recording path and its observed start time.
func (h *HLSManager) LiveRecordingInfo() (string, time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.livePath, h.liveStartTime
}

// Prune removes expired HLS segments, stale live anchors, and unreferenced init/m4s/m3u8 files from HLSDir.
func (h *HLSManager) Prune() int {
	dir := h.dvr.HLSDir()
	if dir == "" {
		return 0
	}
	type anchorEntry struct {
		key        string
		actualPath string
		ts         time.Time
	}
	h.mu.Lock()
	cutoff := time.Now().UTC().Add(-h.dvr.Retention())
	sortHLSSegments(h.segments)
	prevPub := publishedSlice(h.segments, h.publishedHead)
	kept := make([]HLSSegment, 0, len(h.segments))
	keptGens := make(map[string]bool)
	refFiles := make(map[string]bool)
	liveGen := h.liveGen
	activeNorm := normalizeTrackKey(h.livePath)
	for _, seg := range h.segments {
		end := seg.StartTime.Add(time.Duration(seg.DurationSec * float64(time.Second)))
		if end.Before(cutoff) {
			continue
		}
		kept = append(kept, seg)
		keptGens[seg.Generation] = true
		refFiles[seg.InitFile] = true
		refFiles[seg.MediaFile] = true
	}
	stateChanged := false
	if len(kept) != len(h.segments) {
		if !h.publishedHead.IsZero() {
			keptPub := publishedSlice(kept, h.publishedHead)
			droppedSegs, droppedDisc := advancePlaylistSeq(prevPub, keptPub)
			h.mediaSeqBase += droppedSegs
			h.discSeqBase += droppedDisc
			if len(keptPub) > 0 && keptPub[0].StartTime.After(h.publishedHead) {
				h.publishedHead = keptPub[0].StartTime
			}
		}
		recomputeDiscontinuities(kept)
		h.segments = kept
		for cid, gen := range h.backfilledGens {
			if !keptGens[gen] {
				delete(h.backfilledGens, cid)
				delete(h.backfilledChunks, cid)
			}
		}
		stateChanged = true
	}
	anchorsToCheck := make([]anchorEntry, 0, len(h.liveAnchors))
	for k, ts := range h.liveAnchors {
		if k == activeNorm {
			continue
		}
		anchorsToCheck = append(anchorsToCheck, anchorEntry{
			key:        k,
			actualPath: h.liveAnchorPaths[k],
			ts:         ts,
		})
	}
	if stateChanged {
		h.saveStateLocked()
	}
	h.mu.Unlock()

	if len(anchorsToCheck) > 0 {
		dvrFiles := make(map[string]bool)
		if dvrDir := h.dvr.Dir(); dvrDir != "" {
			if dEntries, err := os.ReadDir(dvrDir); err == nil {
				for _, de := range dEntries {
					if !de.IsDir() {
						dvrFiles[normalizeTrackKey(filepath.Join(dvrDir, de.Name()))] = true
					}
				}
			}
		}
		var stale []anchorEntry
		for _, a := range anchorsToCheck {
			if dvrFiles[a.key] {
				continue
			}
			checkPath := a.actualPath
			if checkPath == "" {
				checkPath = a.key
			}
			if _, err := os.Stat(checkPath); errors.Is(err, os.ErrNotExist) {
				stale = append(stale, a)
			}
		}
		if len(stale) > 0 {
			h.mu.Lock()
			prunedAnchor := false
			curActiveNorm := normalizeTrackKey(h.livePath)
			for _, a := range stale {
				if a.key == curActiveNorm {
					continue
				}
				if cur, ok := h.liveAnchors[a.key]; ok && cur.Equal(a.ts) {
					delete(h.liveAnchors, a.key)
					delete(h.liveAnchorPaths, a.key)
					prunedAnchor = true
				}
			}
			if prunedAnchor {
				h.saveStateLocked()
			}
			h.mu.Unlock()
		}
	}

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

	now := time.Now()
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
		failUntil := h.backfillFailUntil[ch.ID]
		coolingDown := !failUntil.IsZero() && now.Before(failUntil)
		if !failUntil.IsZero() && !now.Before(failUntil) {
			delete(h.backfillFailUntil, ch.ID)
		}
		h.mu.Unlock()
		if already || coolingDown {
			continue
		}
		if maxChunks > 0 && attempted >= maxChunks {
			remaining = true
			break
		}
		attempted++

		recordFailure := func() {
			if ctx.Err() != nil {
				return
			}
			h.mu.Lock()
			h.backfillFailUntil[ch.ID] = time.Now().Add(hlsBackfillFailCooldown)
			h.mu.Unlock()
		}

		gen := backfillGenID(ch.ID, lowBitrate)
		inputPath := ch.Path
		if abs, absErr := filepath.Abs(ch.Path); absErr == nil {
			inputPath = abs
		}
		sourceNorm := normalizeTrackKey(inputPath)
		videoCodec, audioCodec := h.probeCodecs(ctx, inputPath)
		initFile := fmt.Sprintf("init-%s.mp4", gen)
		segPattern := fmt.Sprintf("seg-%s-%%06d.m4s", gen)
		m3u8Name := fmt.Sprintf("gen-%s.m3u8", gen)
		m3u8Path := filepath.Join(dir, m3u8Name)

		args := buildHLSFFmpegArgs(inputPath, false, lowBitrate, videoCodec, audioCodec, initFile, segPattern, m3u8Name)
		cmd := exec.CommandContext(ctx, ffmpegBin, args...)
		cmd.Dir = dir
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			h.dvr.logger.Warn("HLS backfill failed for chunk", "chunk_id", ch.ID, "err", err, "stderr", strings.TrimSpace(stderr.String()))
			_ = os.Remove(m3u8Path)
			recordFailure()
			continue
		}

		entries, parseErr := ParseHLSPlaylist(m3u8Path)
		_ = os.Remove(m3u8Path)
		if parseErr != nil || len(entries) == 0 {
			recordFailure()
			continue
		}
		if !fileNonEmpty(filepath.Join(dir, initFile)) {
			h.dvr.logger.Warn("HLS backfill missing init segment", "chunk_id", ch.ID, "init_file", initFile)
			recordFailure()
			continue
		}
		ready := make([]parsedPlaylistEntry, 0, len(entries))
		for _, e := range entries {
			if fileNonEmpty(filepath.Join(dir, e.MediaFile)) {
				ready = append(ready, e)
			}
		}
		if len(ready) == 0 {
			recordFailure()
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
			recordFailure()
			continue
		}
		for idx := range newSegs {
			newSegs[idx].SourcePath = sourceNorm
		}

		h.mu.Lock()
		delete(h.backfillFailUntil, ch.ID)
		h.backfilledChunks[ch.ID] = true
		h.backfilledGens[ch.ID] = gen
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
	totalDur := end.Sub(start).Seconds()
	if totalDur <= 0 {
		return false
	}
	type interval struct {
		s, e time.Time
	}
	var spans []interval
	for _, seg := range h.segments {
		segEnd := seg.StartTime.Add(time.Duration(seg.DurationSec * float64(time.Second)))
		if !segEnd.After(start) || !seg.StartTime.Before(end) {
			continue
		}
		cs := seg.StartTime
		if cs.Before(start) {
			cs = start
		}
		ce := segEnd
		if ce.After(end) {
			ce = end
		}
		if ce.After(cs) {
			spans = append(spans, interval{s: cs, e: ce})
		}
	}
	if len(spans) == 0 {
		return false
	}
	sort.Slice(spans, func(i, j int) bool {
		if !spans[i].s.Equal(spans[j].s) {
			return spans[i].s.Before(spans[j].s)
		}
		return spans[i].e.Before(spans[j].e)
	})
	covered := 0.0
	curS, curE := spans[0].s, spans[0].e
	for _, sp := range spans[1:] {
		if !sp.s.After(curE) {
			if sp.e.After(curE) {
				curE = sp.e
			}
		} else {
			covered += curE.Sub(curS).Seconds()
			curS, curE = sp.s, sp.e
		}
	}
	covered += curE.Sub(curS).Seconds()
	return covered >= totalDur*0.85
}

// parseOBSFilenameTime parses an OBS local recording timestamp (YYYY-MM-DD_HH-MM-SS or
// YYYY-MM-DD HH-MM-SS) in time.Local, returning UTC if it falls within [now-12h, now+2m].
func parseOBSFilenameTime(name string, now time.Time) (time.Time, bool) {
	base := filepath.Base(strings.TrimSpace(name))
	m := obsFilenameTimeRe.FindStringSubmatch(base)
	if len(m) != 3 {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation("2006-01-02_15-04-05", m[1]+"_"+m[2], time.Local)
	if err != nil {
		return time.Time{}, false
	}
	utc := t.UTC()
	nowUTC := now.UTC()
	if utc.Before(nowUTC.Add(-12*time.Hour)) || utc.After(nowUTC.Add(2*time.Minute)) {
		return time.Time{}, false
	}
	return utc, true
}

func (h *HLSManager) resolveLiveStartAnchor(ctx context.Context, activePath string, info os.FileInfo) time.Time {
	normPath := normalizeTrackKey(activePath)
	h.mu.Lock()
	existing, hasExisting := h.liveAnchors[normPath]
	h.mu.Unlock()
	if hasExisting && !existing.IsZero() {
		return existing
	}

	now := time.Now().UTC()
	var anchor time.Time
	if fnTime, ok := parseOBSFilenameTime(activePath, now); ok {
		anchor = fnTime
	} else {
		var probed float64
		if h.dvr.ffprobePath != "" {
			if ffprobeBin, lookErr := exec.LookPath(h.dvr.ffprobePath); lookErr == nil {
				pCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				if dur, pErr := probeDuration(pCtx, ffprobeBin, activePath); pErr == nil && dur > 0 {
					probed = dur
				}
				cancel()
			}
		}
		if probed > 0 {
			anchor = info.ModTime().UTC().Add(-time.Duration(probed * float64(time.Second)))
		} else if bt, ok := fileBirthTime(info); ok && bt.Year() >= 2000 && bt.Before(info.ModTime().UTC()) {
			anchor = bt.UTC()
		} else {
			anchor = now
		}
	}

	h.mu.Lock()
	if cur, ok := h.liveAnchors[normPath]; ok && !cur.IsZero() {
		anchor = cur
	} else {
		h.liveAnchors[normPath] = anchor
		h.liveAnchorPaths[normPath] = activePath
		h.saveStateLocked()
	}
	h.mu.Unlock()
	return anchor
}

func (h *HLSManager) removeLiveSegmentsForSourceLocked(normPath string) int {
	if normPath == "" {
		return 0
	}
	prevPub := publishedSlice(h.segments, h.publishedHead)
	kept := make([]HLSSegment, 0, len(h.segments))
	removed := 0
	for _, seg := range h.segments {
		if strings.HasPrefix(seg.Generation, "l") && normalizeTrackKey(seg.SourcePath) == normPath {
			removed++
			continue
		}
		kept = append(kept, seg)
	}
	if removed == 0 {
		return 0
	}
	if !h.publishedHead.IsZero() {
		keptPub := publishedSlice(kept, h.publishedHead)
		droppedSegs, droppedDisc := advancePlaylistSeq(prevPub, keptPub)
		h.mediaSeqBase += droppedSegs
		h.discSeqBase += droppedDisc
	}
	sortHLSSegments(kept)
	recomputeDiscontinuities(kept)
	h.segments = kept
	h.saveStateLocked()
	return removed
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

	absPath := activePath
	if abs, absErr := filepath.Abs(activePath); absErr == nil {
		absPath = abs
	}
	normPath := normalizeTrackKey(absPath)

	// Wait briefly until OBS writes enough bytes for a valid Matroska header.
	var startAnchor time.Time
	for {
		if ctx.Err() != nil || (shouldStop != nil && shouldStop()) {
			return nil
		}
		info, err := os.Stat(absPath)
		if err == nil && info.Mode().IsRegular() && info.Size() >= hlsMinProbeBytes {
			startAnchor = h.resolveLiveStartAnchor(ctx, absPath, info)
			break
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(hlsTailPollInterval):
		}
	}

	videoCodec, audioCodec := h.probeCodecs(ctx, absPath)
	gen := fmt.Sprintf("l%d", time.Now().UTC().UnixMilli())
	initFile := fmt.Sprintf("init-%s.mp4", gen)
	segPattern := fmt.Sprintf("seg-%s-%%06d.m4s", gen)
	m3u8Name := fmt.Sprintf("gen-%s.m3u8", gen)
	m3u8Path := filepath.Join(dir, m3u8Name)

	h.mu.Lock()
	h.removeLiveSegmentsForSourceLocked(normPath)
	h.liveGen = gen
	h.liveStartTime = startAnchor
	h.livePath = absPath
	h.liveAnchorPaths[normPath] = absPath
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

	args := buildHLSFFmpegArgs("pipe:0", true, lowBitrate, videoCodec, audioCodec, initFile, segPattern, m3u8Name)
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
		for idx := range newSegs {
			newSegs[idx].SourcePath = normPath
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
	tailErr := tailFileToWriter(ctx, absPath, stdin, shouldStop)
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
	sortHLSSegments(h.segments)
	recomputeDiscontinuities(h.segments)
}

func (h *HLSManager) probeCodecs(ctx context.Context, path string) (videoCodec, audioCodec string) {
	if h.dvr.ffprobePath == "" {
		return "", ""
	}
	ffprobeBin, err := exec.LookPath(h.dvr.ffprobePath)
	if err != nil {
		return "", ""
	}
	pCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(pCtx, ffprobeBin,
		"-v", "error",
		"-show_entries", "stream=codec_type,codec_name",
		"-of", "csv=p=0",
		path,
	)
	out, err := cmd.Output()
	if err != nil {
		return "", ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(strings.ToLower(line))
		if line == "" {
			continue
		}
		codecType, codecName, ok := strings.Cut(line, ",")
		if !ok {
			// Some ffprobe builds output "codec_name,codec_type" depending on version; handle both.
			continue
		}
		switch codecType {
		case "video":
			if videoCodec == "" {
				videoCodec = codecName
			}
		case "audio":
			if audioCodec == "" {
				audioCodec = codecName
			}
		default:
			if codecName == "video" && videoCodec == "" {
				videoCodec = codecType
			} else if codecName == "audio" && audioCodec == "" {
				audioCodec = codecType
			}
		}
	}
	return videoCodec, audioCodec
}

func buildHLSFFmpegArgs(input string, isPipe, lowBitrate bool, videoCodec, audioCodec, initFile, segPattern, m3u8Path string) []string {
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
		if vc := strings.ToLower(strings.TrimSpace(videoCodec)); vc == "hevc" || vc == "h265" {
			args = append(args, "-tag:v", "hvc1")
		}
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

// hlsConcatTrimWindow computes ffmpeg -ss and -t offsets across concatenated segments
// without letting wall-clock gaps between segments drift the trim window.
func hlsConcatTrimWindow(selected []HLSSegment, startTime, endTime time.Time) (trimStartSec, durationSec float64, err error) {
	if len(selected) == 0 {
		return 0, 0, errors.New("no HLS segments overlap requested time range")
	}
	for _, seg := range selected {
		segStart := seg.StartTime
		segEnd := seg.StartTime.Add(time.Duration(seg.DurationSec * float64(time.Second)))
		if startTime.After(segStart) {
			if !startTime.Before(segEnd) {
				trimStartSec += seg.DurationSec
			} else {
				trimStartSec += startTime.Sub(segStart).Seconds()
			}
		}
		ovStart := segStart
		if startTime.After(ovStart) {
			ovStart = startTime
		}
		ovEnd := segEnd
		if endTime.Before(ovEnd) {
			ovEnd = endTime
		}
		if ovEnd.After(ovStart) {
			durationSec += ovEnd.Sub(ovStart).Seconds()
		}
	}
	if trimStartSec < 0 {
		trimStartSec = 0
	}
	if durationSec <= 0 {
		return 0, 0, errors.New("requested clip duration must be positive")
	}
	return trimStartSec, durationSec, nil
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
	sortHLSSegments(selected)

	trimStartSec, durationSec, err := hlsConcatTrimWindow(selected, startTime, endTime)
	if err != nil {
		return DVRExtractResult{}, err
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
