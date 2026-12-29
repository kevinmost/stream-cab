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
	hlsTailPollInterval         = 200 * time.Millisecond
	hlsWatchPollInterval        = 1500 * time.Millisecond
	hlsMinProbeBytes            = 16 << 10
	hlsBackfillFailCooldown     = 5 * time.Minute
	defaultHLSStateSaveInterval = 45 * time.Second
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
	lastPublishedIDs  []string
	lastPublishedGens []string
	liveGen           string
	liveStartTime     time.Time
	livePath          string
	stateDirty        bool
	lastStateSave     time.Time
	stateSaveInterval time.Duration
	nowFunc           func() time.Time
}

type hlsPersistedState struct {
	Segments          []HLSSegment         `json:"segments"`
	BackfilledChunks  []string             `json:"backfilled_chunks,omitempty"`
	BackfilledGens    map[string]string    `json:"backfilled_gens,omitempty"`
	LiveAnchors       map[string]time.Time `json:"live_anchors,omitempty"`
	MediaSeqBase      int64                `json:"media_seq_base,omitempty"`
	DiscSeqBase       int64                `json:"disc_seq_base,omitempty"`
	PlaylistEpoch     int64                `json:"playlist_epoch,omitempty"`
	PublishedHead     time.Time            `json:"published_head,omitempty"`
	LastPublishedIDs  []string             `json:"last_published_ids,omitempty"`
	LastPublishedGens []string             `json:"last_published_gens,omitempty"`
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
		playlistEpoch:     time.Now().UTC().Unix(),
		stateSaveInterval: defaultHLSStateSaveInterval,
	}
	h.loadState()
	return h
}

func (h *HLSManager) now() time.Time {
	if h.nowFunc != nil {
		return h.nowFunc()
	}
	return time.Now()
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

func countDiscontinuities(gens []string) int64 {
	var n int64
	for i := 1; i < len(gens); i++ {
		if gens[i] != gens[i-1] {
			n++
		}
	}
	return n
}

func (h *HLSManager) pruneExpiredLocked(cutoff time.Time) (changed bool, refFiles map[string]bool) {
	sortHLSSegments(h.segments)
	kept := make([]HLSSegment, 0, len(h.segments))
	keptGens := make(map[string]bool, len(h.segments))
	refFiles = make(map[string]bool, len(h.segments)*2)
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
	if len(kept) != len(h.segments) {
		recomputeDiscontinuities(kept)
		h.segments = kept
		for cid, gen := range h.backfilledGens {
			if !keptGens[gen] {
				delete(h.backfilledGens, cid)
				delete(h.backfilledChunks, cid)
			}
		}
		changed = true
	}
	return changed, refFiles
}

// reconcilePublishedLocked reconciles the candidate visible playlist slice against the
// last published ID/generation sequence. Valid drop-from-front + append-at-end transitions
// advance mediaSeqBase and discSeqBase monotonically; any other edit bumps playlistEpoch
// while keeping sequence numbers strictly increasing across epochs.
func (h *HLSManager) reconcilePublishedLocked(cand []HLSSegment) (changed bool) {
	candIDs := make([]string, len(cand))
	candGens := make([]string, len(cand))
	for i, seg := range cand {
		candIDs[i] = seg.ID
		candGens[i] = seg.Generation
	}

	if len(h.lastPublishedIDs) == 0 {
		if h.playlistEpoch <= 0 {
			h.playlistEpoch = time.Now().UTC().Unix()
			changed = true
		}
		if len(candIDs) > 0 {
			h.publishedHead = cand[0].StartTime
			h.lastPublishedIDs = candIDs
			h.lastPublishedGens = candGens
			changed = true
		}
		return changed
	}

	prevIDs := h.lastPublishedIDs
	prevGens := h.lastPublishedGens

	valid := false
	dropped := 0
	if len(candIDs) == 0 {
		valid = true
		dropped = len(prevIDs)
	} else {
		for d := 0; d < len(prevIDs); d++ {
			if prevIDs[d] != candIDs[0] {
				continue
			}
			rem := len(prevIDs) - d
			if rem <= len(candIDs) {
				match := true
				for k := 0; k < rem; k++ {
					if prevIDs[d+k] != candIDs[k] {
						match = false
						break
					}
				}
				if match {
					valid = true
					dropped = d
				}
			}
			break
		}
	}

	if valid {
		if dropped > 0 {
			h.mediaSeqBase += int64(dropped)
			maxIdx := dropped
			if len(prevGens)-1 < maxIdx {
				maxIdx = len(prevGens) - 1
			}
			for k := 1; k <= maxIdx; k++ {
				if prevGens[k] != prevGens[k-1] {
					h.discSeqBase++
				}
			}
			if dropped == len(prevGens) && len(prevGens) > 0 && len(candGens) > 0 && candGens[0] != prevGens[len(prevGens)-1] {
				h.discSeqBase++
			}
		}
		if len(cand) > 0 {
			h.publishedHead = cand[0].StartTime
		}
		if dropped > 0 || len(candIDs) != len(prevIDs) {
			changed = true
		}
		h.lastPublishedIDs = candIDs
		h.lastPublishedGens = candGens
		return changed
	}

	if h.playlistEpoch <= 0 {
		h.playlistEpoch = time.Now().UTC().Unix()
	} else {
		h.playlistEpoch++
	}
	h.mediaSeqBase += int64(len(prevIDs)) + 1
	h.discSeqBase += countDiscontinuities(prevGens) + 1
	if len(cand) > 0 {
		h.publishedHead = cand[0].StartTime
	}
	h.lastPublishedIDs = candIDs
	h.lastPublishedGens = candGens
	return true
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
		h.playlistEpoch = time.Now().UTC().Unix()
	}
	h.publishedHead = st.PublishedHead.UTC()
	if st.PublishedHead.IsZero() {
		h.publishedHead = time.Time{}
	}
	h.lastPublishedIDs = append([]string(nil), st.LastPublishedIDs...)
	h.lastPublishedGens = append([]string(nil), st.LastPublishedGens...)
	for k, v := range st.LiveAnchors {
		norm := normalizeTrackKey(k)
		if norm != "" && !v.IsZero() {
			h.liveAnchors[norm] = v.UTC()
		}
	}

	sortHLSSegments(st.Segments)

	dir := h.dvr.HLSDir()
	cutoff := time.Now().UTC().Add(-h.dvr.Retention())
	recordedFiles := make(map[string]bool, len(st.Segments))
	kept := make([]HLSSegment, 0, len(st.Segments))
	for _, seg := range st.Segments {
		if seg.MediaFile != "" {
			recordedFiles[seg.MediaFile] = true
		}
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

	kept, stateChanged := dedupeOverlappingSegments(kept)
	sortHLSSegments(kept)
	recomputeDiscontinuities(kept)

	// If the daemon crashed after emitting segments that were not yet flushed to hls-state.json,
	// advance playlistEpoch and sequence bases so segment numbers are never reused.
	// Compare mtimes so expired files kept briefly on disk by Prune's minAge grace window do not trigger a bump.
	if len(st.LastPublishedIDs) > 0 {
		if stateInfo, statErr := os.Stat(p); statErr == nil {
			stateMod := stateInfo.ModTime()
			if entries, err := os.ReadDir(dir); err == nil {
				for _, e := range entries {
					if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".m4s") {
						continue
					}
					if recordedFiles[e.Name()] {
						continue
					}
					if info, infoErr := e.Info(); infoErr == nil && info.Size() > 0 && !info.ModTime().Before(stateMod) {
						h.playlistEpoch = max(h.playlistEpoch+1, time.Now().UTC().Unix())
						h.mediaSeqBase += int64(len(st.LastPublishedIDs)) + 64
						h.discSeqBase += countDiscontinuities(st.LastPublishedGens) + 1
						stateChanged = true
						break
					}
				}
			}
		}
	}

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
	if stateChanged || h.stateDirty {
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
				sameSource := SamePath(cand.sourcePath, acc.sourcePath)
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
		epoch = time.Now().UTC().Unix()
		h.playlistEpoch = epoch
	}
	var lastIDs, lastGens []string
	if len(h.lastPublishedIDs) > 0 {
		lastIDs = append([]string(nil), h.lastPublishedIDs...)
	}
	if len(h.lastPublishedGens) > 0 {
		lastGens = append([]string(nil), h.lastPublishedGens...)
	}
	raw, err := json.Marshal(hlsPersistedState{
		Segments:          h.segments,
		BackfilledChunks:  chunkIDs,
		BackfilledGens:    bfGens,
		LiveAnchors:       anchors,
		MediaSeqBase:      h.mediaSeqBase,
		DiscSeqBase:       h.discSeqBase,
		PlaylistEpoch:     epoch,
		PublishedHead:     h.publishedHead,
		LastPublishedIDs:  lastIDs,
		LastPublishedGens: lastGens,
	})
	if err != nil {
		return
	}
	tmp := p + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return
	}
	if os.Rename(tmp, p) != nil {
		_ = os.Remove(tmp)
		return
	}
	h.stateDirty = false
	h.lastStateSave = h.now()
}

func (h *HLSManager) markDirtyLocked() {
	h.stateDirty = true
	interval := h.stateSaveInterval
	if interval <= 0 {
		interval = defaultHLSStateSaveInterval
	}
	if h.lastStateSave.IsZero() || h.now().Sub(h.lastStateSave) >= interval {
		h.saveStateLocked()
	}
}

// FlushState persists hls-state.json immediately if there are unsaved changes.
func (h *HLSManager) FlushState() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stateDirty {
		h.saveStateLocked()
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
	pruned, _ := h.pruneExpiredLocked(time.Now().UTC().Add(-h.dvr.Retention()))
	var cand []HLSSegment
	if h.publishedHead.IsZero() {
		cand = append([]HLSSegment(nil), h.segments...)
	} else {
		cand = publishedSlice(h.segments, h.publishedHead)
	}
	reconciled := h.reconcilePublishedLocked(cand)
	recomputeDiscontinuities(cand)
	if pruned || reconciled {
		h.markDirtyLocked()
	}
	return cand, h.mediaSeqBase, h.discSeqBase, h.playlistEpoch
}

// UnlockBackfillWindow reveals older retained segments that completed background backfill before
// the current publishedHead by advancing playlistEpoch while keeping sequence numbers strictly increasing.
func (h *HLSManager) UnlockBackfillWindow() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	pruned, _ := h.pruneExpiredLocked(time.Now().UTC().Add(-h.dvr.Retention()))
	if len(h.segments) > 0 && !h.publishedHead.IsZero() && h.segments[0].StartTime.Before(h.publishedHead) {
		h.publishedHead = h.segments[0].StartTime
		h.reconcilePublishedLocked(h.segments)
		h.saveStateLocked()
		return true
	}
	if pruned {
		h.saveStateLocked()
	}
	return false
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
	stateChanged, refFiles := h.pruneExpiredLocked(time.Now().UTC().Add(-h.dvr.Retention()))
	liveGen := h.liveGen
	activeNorm := normalizeTrackKey(h.livePath)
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
	if stateChanged || h.stateDirty {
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
	ffmpegPath, _ := h.dvr.ffmpegPaths()
	ffmpegBin, err := exec.LookPath(ffmpegPath)
	if err != nil {
		return 0, false
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, false
	}

	now := time.Now()
	cutoff := now.UTC().Add(-h.dvr.Retention())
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
		if ch.StartTime.Before(cutoff) || ch.EndTime.Before(cutoff) {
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
		setLowPriority(cmd)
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

		chunkEnd := ch.EndTime.UTC()
		if !chunkEnd.After(baseStart) {
			chunkEnd = baseStart.Add(time.Duration(ch.DurationSec * float64(time.Second)))
		}
		h.mu.Lock()
		delete(h.backfillFailUntil, ch.ID)
		h.backfilledChunks[ch.ID] = true
		h.backfilledGens[ch.ID] = gen
		h.replaceLiveSegmentsForChunkLocked(inputPath, baseStart, chunkEnd)
		h.mergeSegmentsLocked(newSegs)
		h.saveStateLocked()
		h.mu.Unlock()
		added++
	}
	return added, remaining
}

func (h *HLSManager) replaceLiveSegmentsForChunkLocked(inputPath string, start, end time.Time) int {
	kept := make([]HLSSegment, 0, len(h.segments))
	removed := 0
	for _, seg := range h.segments {
		if strings.HasPrefix(seg.Generation, "l") {
			sameSrc := SamePath(seg.SourcePath, inputPath)
			replaceLegacyOverlap := false
			if seg.SourcePath == "" && !start.IsZero() && end.After(start) && seg.DurationSec > 0 {
				segEnd := seg.StartTime.Add(time.Duration(seg.DurationSec * float64(time.Second)))
				ovStart := seg.StartTime
				if start.After(ovStart) {
					ovStart = start
				}
				ovEnd := segEnd
				if end.Before(ovEnd) {
					ovEnd = end
				}
				if ovEnd.After(ovStart) && ovEnd.Sub(ovStart).Seconds() >= seg.DurationSec*0.5 {
					replaceLegacyOverlap = true
				}
			}
			if sameSrc || replaceLegacyOverlap {
				removed++
				continue
			}
		}
		kept = append(kept, seg)
	}
	if removed > 0 {
		sortHLSSegments(kept)
		recomputeDiscontinuities(kept)
		h.segments = kept
	}
	return removed
}

func (h *HLSManager) rangeCoveredLocked(start, end time.Time) bool {
	if start.IsZero() || end.IsZero() || !end.After(start) {
		return false
	}
	cutoff := time.Now().UTC().Add(-h.dvr.Retention())
	if start.Before(cutoff) {
		start = cutoff
	}
	if !end.After(start) {
		return true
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
	missing := totalDur - covered
	return missing <= 1.5 && covered >= totalDur*0.95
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

func disambiguateOBSStartTime(parsed, birth time.Time) time.Time {
	if birth.IsZero() || birth.Year() < 2000 {
		return parsed
	}
	bUTC := birth.UTC()
	diff := parsed.Sub(bUTC)
	if diff < 0 {
		diff = -diff
	}
	if diff >= 55*time.Minute && diff <= 65*time.Minute {
		return bUTC
	}
	return parsed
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
		if bt, bOK := fileBirthTime(info); bOK {
			anchor = disambiguateOBSStartTime(anchor, bt)
		}
	} else {
		var probed float64
		if _, ffprobePath := h.dvr.ffmpegPaths(); ffprobePath != "" {
			if ffprobeBin, lookErr := exec.LookPath(ffprobePath); lookErr == nil {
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
	if strings.TrimSpace(normPath) == "" {
		return 0
	}
	kept := make([]HLSSegment, 0, len(h.segments))
	removed := 0
	for _, seg := range h.segments {
		if strings.HasPrefix(seg.Generation, "l") && SamePath(seg.SourcePath, normPath) {
			removed++
			continue
		}
		kept = append(kept, seg)
	}
	if removed == 0 {
		return 0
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
	ffmpegPath, _ := h.dvr.ffmpegPaths()
	ffmpegBin, err := exec.LookPath(ffmpegPath)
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
	setLowPriority(cmd)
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
		h.markDirtyLocked()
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
	h.FlushState()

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
	_, ffprobePath := h.dvr.ffmpegPaths()
	if ffprobePath == "" {
		return "", ""
	}
	ffprobeBin, err := exec.LookPath(ffprobePath)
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
	ffmpegPath, ffprobePath := m.ffmpegPaths()
	ffmpegBin, err := exec.LookPath(ffmpegPath)
	if err != nil {
		return DVRExtractResult{}, fmt.Errorf("ffmpeg not available for clip extraction: %w", err)
	}
	hlsDir := m.HLSDir()
	if hlsDir == "" {
		return DVRExtractResult{}, errors.New("HLS directory is not configured")
	}

	var overlapping []HLSSegment
	for _, seg := range segments {
		if seg.DurationSec <= 0 {
			continue
		}
		segEnd := seg.StartTime.Add(time.Duration(seg.DurationSec * float64(time.Second)))
		if !segEnd.After(startTime) || !seg.StartTime.Before(endTime) {
			continue
		}
		overlapping = append(overlapping, seg)
	}
	if len(overlapping) == 0 {
		return DVRExtractResult{}, errors.New("no HLS segments overlap requested time range")
	}
	selected, _ := dedupeOverlappingSegments(overlapping)
	sortHLSSegments(selected)
	deduped := make([]HLSSegment, 0, len(selected))
	var maxEnd time.Time
	for _, seg := range selected {
		segEnd := seg.StartTime.Add(time.Duration(seg.DurationSec * float64(time.Second)))
		if !maxEnd.IsZero() && !segEnd.After(maxEnd) {
			continue
		}
		deduped = append(deduped, seg)
		maxEnd = segEnd
	}
	selected = deduped
	for _, seg := range selected {
		if !fileNonEmpty(filepath.Join(hlsDir, seg.InitFile)) {
			return DVRExtractResult{}, fmt.Errorf("missing HLS init file %s for segment %s", seg.InitFile, seg.ID)
		}
		if !fileNonEmpty(filepath.Join(hlsDir, seg.MediaFile)) {
			return DVRExtractResult{}, fmt.Errorf("missing HLS media file %s for segment %s", seg.MediaFile, seg.ID)
		}
	}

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
	var genDurs []float64
	var slices []ChunkSlice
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
		var genDur float64
		genStart := selected[i].StartTime
		for i < len(selected) && selected[i].Generation == gen {
			seg := selected[i]
			if _, err := copyFileToWriter(outF, filepath.Join(hlsDir, seg.MediaFile)); err != nil {
				_ = outF.Close()
				return DVRExtractResult{}, fmt.Errorf("copy HLS segment %s: %w", seg.MediaFile, err)
			}
			genDur += seg.DurationSec
			i++
		}
		genDurs = append(genDurs, genDur)
		genEnd := genStart.Add(time.Duration(genDur * float64(time.Second)))
		slices = append(slices, ChunkSlice{
			Chunk:  DVRChunk{StartTime: genStart, EndTime: genEnd, DurationSec: genDur},
			InSec:  max(0, startTime.Sub(genStart).Seconds()),
			OutSec: min(genDur, endTime.Sub(genStart).Seconds()),
		})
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
		for idx, p := range genFiles {
			abs, err := filepath.Abs(p)
			if err != nil {
				abs = p
			}
			escaped := strings.ReplaceAll(filepath.ToSlash(abs), "'", "'\\''")
			fmt.Fprintf(&b, "file '%s'\n", escaped)
			if genDurs[idx] > 0 {
				fmt.Fprintf(&b, "duration %.6f\n", genDurs[idx])
			}
		}
		if err := os.WriteFile(listPath, []byte(b.String()), 0o644); err != nil {
			return DVRExtractResult{}, fmt.Errorf("write HLS concat list: %w", err)
		}
		defer os.Remove(listPath)
		// Place -ss before -f concat so ffmpeg seeks on declared durations without a blank video lead-in.
		baseArgs = []string{"-y", "-hide_banner", "-loglevel", "error"}
		if trimStartSec > 0.001 {
			baseArgs = append(baseArgs, "-ss", fmt.Sprintf("%.3f", trimStartSec))
		}
		baseArgs = append(baseArgs, "-f", "concat", "-safe", "0", "-i", listPath, "-t", fmt.Sprintf("%.3f", durationSec), "-map", "0:v:0", "-map", "0:a:0?")
	}

	args := append(baseArgs, "-c", "copy", "-avoid_negative_ts", "make_zero", "-movflags", "+faststart", tmpPath)
	cmd := exec.CommandContext(ctx, ffmpegBin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		_ = os.Remove(tmpPath)
		return DVRExtractResult{Slices: slices}, fmt.Errorf("ffmpeg HLS extract: %w (%s)", err, strings.TrimSpace(stderr.String()))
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
		ChunkCount:  len(selected),
		DurationSec: outDur,
		SizeBytes:   info.Size(),
		Slices:      slices,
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
