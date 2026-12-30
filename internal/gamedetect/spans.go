package gamedetect

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/events"
)

// DefaultBridgeWindow merges consecutive sightings of the same player(s) up to 8 minutes
// apart so 6+ minute Full Songs between Song Select and Play Result form one contiguous span.
// No trailing tail is needed because PIU Phoenix 2 shows the AMPass bar on Play Result.
const DefaultBridgeWindow = 8 * time.Minute

// defaultStageResultBridge merges consecutive samples of the same Stage Result or fail screen.
const defaultStageResultBridge = 45 * time.Second

// fallbackSongDuration is used when a Stage Result appears without a recent Song Select sighting.
const fallbackSongDuration = 2 * time.Minute

type persistedTrackerState struct {
	Spans []cloudstore.DVRAnnotation     `json:"spans,omitempty"`
	Songs []cloudstore.DVRSongAnnotation `json:"songs,omitempty"`
	Open  *openSong                      `json:"open_song,omitempty"`
}

// AnnotationTracker merges periodic raw tag sightings into contiguous DVRAnnotation spans
// and per-song Stage Result detections into DVRSongAnnotation spans, optionally persisting
// them to disk so restarts keep recent timeline metadata intact.
type AnnotationTracker struct {
	mu            sync.Mutex
	path          string
	bridgeWindow  time.Duration
	spans         []cloudstore.DVRAnnotation
	songs         []cloudstore.DVRSongAnnotation
	lastPreSongAt time.Time

	// Warn, if set before use, logs unexpected tracking conditions.
	Warn func(msg string, args ...any)
	// Events, if set before use, is the diagnostic log.
	Events *events.Recorder

	// STAGE-based song tracking; see songtrack.go.
	open           *openSong
	openSavedAt    time.Time
	pendingStageAt time.Time
	lastObservedAt time.Time
	lastDemoAt     time.Time
	// basicSightings counts Basic Mode screens in a row. basicAt is the latest one, and
	// basicSince is where a new span would start.
	basicSightings int
	basicSince     time.Time
	basicAt        time.Time
	// basicStageSince and basicStageAt are the first and latest STAGE sightings of the current
	// Basic Mode song.
	basicStageSince time.Time
	basicStageAt    time.Time
	selection       *DetectedSongResult
	selectionAt     time.Time
	// noPlateSince is when each side's final score was first seen without a plate, for the
	// song starting at noPlateSong.
	noPlateSince [3]time.Time
	noPlateSong  time.Time
	// plateLogged is what the log already says about each side's plate in that song.
	plateLogged [3]string
}

// NewAnnotationTracker creates a tracker optionally backed by path.
func NewAnnotationTracker(path string) *AnnotationTracker {
	t := &AnnotationTracker{
		path:         strings.TrimSpace(path),
		bridgeWindow: DefaultBridgeWindow,
	}
	t.loadLocked()
	return t
}

func (t *AnnotationTracker) loadLocked() {
	if t.path == "" {
		return
	}
	raw, err := os.ReadFile(t.path)
	if err != nil {
		return
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return
	}
	// Backwards-compatible load of legacy []DVRAnnotation JSON arrays.
	if strings.HasPrefix(trimmed, "[") {
		var loaded []cloudstore.DVRAnnotation
		if err := json.Unmarshal([]byte(trimmed), &loaded); err == nil {
			t.spans = loaded
		}
		return
	}
	var st persistedTrackerState
	if err := json.Unmarshal([]byte(trimmed), &st); err == nil {
		t.spans = st.Spans
		t.songs = st.Songs
		t.open = st.Open
	}
}

func (t *AnnotationTracker) saveLocked() {
	if t.path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(t.path), 0o755); err != nil {
		return
	}
	raw, err := json.Marshal(persistedTrackerState{
		Spans: t.spans,
		Songs: t.songs,
		Open:  t.open,
	})
	if err != nil {
		return
	}
	tmp := t.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, t.path)
}

// Record records a sighting of one or more raw tags at now. Returns true if the span
// list changed (new span added or an existing span's end time extended).
func (t *AnnotationTracker) Record(now time.Time, tags []string) bool {
	now = now.UTC()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.recordTagsLocked(now, tags) {
		t.saveLocked()
		return true
	}
	return false
}

// RecordFrame records what OCR read from the frame captured at now: player tag sightings and
// optional Stage Result song details. It may be called after RecordScreen has moved past now.
// When P1Tag/P2Tag are populated, P1 and P2 spans are tracked independently so one player
// joining or leaving does not split the other player's span.
// Returns true if either player spans or song spans changed.
func (t *AnnotationTracker) RecordFrame(now time.Time, res DetectionResult) bool {
	now = now.UTC()
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.inDemoLocked(now) || t.inBasicModeLocked(now) {
		return false
	}
	changed := false
	hasSideTags := res.P1Tag != "" || res.P2Tag != ""
	if hasSideTags {
		if t.recordSideTagLocked(now, 1, res.P1Tag) {
			changed = true
		}
		if t.recordSideTagLocked(now, 2, res.P2Tag) {
			changed = true
		}
	} else if len(res.Tags) > 0 && t.recordTagsLocked(now, res.Tags) {
		changed = true
	}

	hasAnyTag := hasSideTags || len(res.Tags) > 0
	if res.IsStageResult {
		if t.recordOutcomeLocked(now, cloudstore.SongOutcomeFinished, res.Song) {
			t.markPlayersWithoutPlateLocked(now, res.Song)
			t.logPlatesLocked(res)
			changed = true
		}
	} else if hasAnyTag {
		t.lastPreSongAt = now
	}

	if changed {
		t.saveLocked()
	}
	return changed
}

func (t *AnnotationTracker) recordSideTagLocked(now time.Time, side int, rawTag string) bool {
	tag := NormalizeGameTag(rawTag)
	if tag == "" {
		return false
	}
	for i := len(t.spans) - 1; i >= 0; i-- {
		sp := &t.spans[i]
		if sp.BasicMode {
			// Someone else played in between.
			break
		}
		if sp.Side != side {
			continue
		}
		if len(sp.RawTags) == 1 && sp.RawTags[0] == tag && now.Sub(sp.EndTime) <= t.bridgeWindow {
			if now.After(sp.EndTime) {
				sp.EndTime = now
				return true
			}
			return false
		}
		// Only check the most recent span on this side so a player returning after someone else starts a new span.
		break
	}
	t.spans = append(t.spans, cloudstore.DVRAnnotation{
		StartTime: now,
		EndTime:   now,
		Side:      side,
		RawTags:   []string{tag},
	})
	if len(t.spans) > 500 {
		t.spans = t.spans[len(t.spans)-500:]
	}
	return true
}

func (t *AnnotationTracker) recordTagsLocked(now time.Time, tags []string) bool {
	if len(tags) == 0 {
		return false
	}
	seen := make(map[string]struct{}, len(tags))
	norm := make([]string, 0, len(tags))
	for _, raw := range tags {
		tag := NormalizeGameTag(raw)
		if tag == "" {
			continue
		}
		if _, dup := seen[tag]; dup {
			continue
		}
		seen[tag] = struct{}{}
		norm = append(norm, tag)
	}
	if len(norm) == 0 {
		return false
	}
	sort.Strings(norm)

	if n := len(t.spans); n > 0 {
		last := &t.spans[n-1]
		if last.Side == 0 && slices.Equal(last.RawTags, norm) && now.Sub(last.EndTime) <= t.bridgeWindow {
			if now.After(last.EndTime) {
				last.EndTime = now
				return true
			}
			return false
		}
	}

	t.spans = append(t.spans, cloudstore.DVRAnnotation{
		StartTime: now,
		EndTime:   now,
		RawTags:   norm,
	})
	if len(t.spans) > 500 {
		t.spans = t.spans[len(t.spans)-500:]
	}
	return true
}

// guessSongStartLocked estimates when the song whose result is on screen at now started.
func (t *AnnotationTracker) guessSongStartLocked(now time.Time) time.Time {
	start := now.Add(-fallbackSongDuration)
	if !t.lastPreSongAt.IsZero() {
		dur := now.Sub(t.lastPreSongAt)
		if dur >= 20*time.Second && dur <= t.bridgeWindow {
			start = t.lastPreSongAt
		}
	}
	if n := len(t.songs); n > 0 && start.Before(t.songs[n-1].EndTime) {
		start = t.songs[n-1].EndTime
		if start.After(now) {
			start = now
		}
	}
	return start
}

func normalizeSongPlayers(in []DetectedSongPlayer) []cloudstore.DVRSongPlayer {
	players := make([]cloudstore.DVRSongPlayer, 0, len(in))
	for _, p := range in {
		rawTag := NormalizeGameTag(p.RawTag)
		chart := strings.ToUpper(strings.TrimSpace(p.Chart))
		score := p.Score
		if score < 0 || score > 1_000_000 {
			score = 0
		}
		if rawTag == "" && chart == "" && score <= 0 {
			continue
		}
		result := ""
		if p.HasPlate {
			result = cloudstore.PlayerPassed
		}
		players = append(players, cloudstore.DVRSongPlayer{
			RawTag: rawTag,
			Side:   p.Side,
			Chart:  chart,
			Score:  score,
			Result: result,
			Plate:  p.Plate,
		})
	}
	sort.Slice(players, func(i, j int) bool {
		return players[i].Side < players[j].Side
	})
	return players
}

func mergeSongPlayers(dst *cloudstore.DVRSongAnnotation, incoming []cloudstore.DVRSongPlayer) bool {
	changed := false
	for _, in := range incoming {
		idx := -1
		for i := range dst.Players {
			if dst.Players[i].Side == in.Side {
				idx = i
				break
			}
		}
		if idx < 0 {
			dst.Players = append(dst.Players, in)
			changed = true
			continue
		}
		cur := &dst.Players[idx]
		if cur.RawTag == "" && in.RawTag != "" {
			cur.RawTag = in.RawTag
			changed = true
		}
		// The result screen animates in, so later frames are more complete.
		if in.Chart != "" && cur.Chart != in.Chart {
			cur.Chart = in.Chart
			changed = true
		}
		if in.Result == cloudstore.PlayerPassed && cur.Result != in.Result {
			cur.Result = in.Result
			changed = true
		}
		if in.Plate != "" && cur.Plate != in.Plate {
			cur.Plate = in.Plate
			changed = true
		}
		// The score ticks up to its final value.
		if in.Score > cur.Score {
			cur.Score = in.Score
			changed = true
		}
	}
	if changed {
		sort.Slice(dst.Players, func(i, j int) bool {
			return dst.Players[i].Side < dst.Players[j].Side
		})
	}
	return changed
}

// Prune removes player and song spans whose EndTime is strictly before cutoff.
func (t *AnnotationTracker) Prune(cutoff time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()

	changed := false
	keptSpans := t.spans[:0]
	for _, sp := range t.spans {
		if sp.EndTime.Before(cutoff) {
			changed = true
			continue
		}
		keptSpans = append(keptSpans, sp)
	}
	if len(keptSpans) != len(t.spans) {
		t.spans = append([]cloudstore.DVRAnnotation(nil), keptSpans...)
	}

	keptSongs := t.songs[:0]
	for _, s := range t.songs {
		if s.EndTime.Before(cutoff) {
			changed = true
			continue
		}
		keptSongs = append(keptSongs, s)
	}
	if len(keptSongs) != len(t.songs) {
		t.songs = append([]cloudstore.DVRSongAnnotation(nil), keptSongs...)
	}

	if changed {
		t.saveLocked()
	}
}

// Snapshot returns a copy of all tracked player spans.
func (t *AnnotationTracker) Snapshot() []cloudstore.DVRAnnotation {
	t.mu.Lock()
	defer t.mu.Unlock()

	if len(t.spans) == 0 {
		return nil
	}
	out := make([]cloudstore.DVRAnnotation, len(t.spans))
	for i, sp := range t.spans {
		out[i] = cloudstore.DVRAnnotation{
			StartTime: sp.StartTime,
			EndTime:   sp.EndTime,
			Side:      sp.Side,
			RawTags:   append([]string(nil), sp.RawTags...),
			BasicMode: sp.BasicMode,
		}
	}
	return out
}

// LatestSongSummary returns metadata for the most recently recorded song, if any.
func (t *AnnotationTracker) LatestSongSummary() (startTime, endTime time.Time, hasScore bool, outcome string, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.songs) == 0 {
		return time.Time{}, time.Time{}, false, "", false
	}
	last := t.songs[len(t.songs)-1]
	return last.StartTime, last.EndTime, !last.ResultAt.IsZero(), last.Outcome, true
}

// SnapshotSongs returns a copy of all tracked per-song Stage Result spans.
func (t *AnnotationTracker) SnapshotSongs() []cloudstore.DVRSongAnnotation {
	t.mu.Lock()
	defer t.mu.Unlock()

	if len(t.songs) == 0 {
		return nil
	}
	out := make([]cloudstore.DVRSongAnnotation, len(t.songs))
	for i, s := range t.songs {
		var players []cloudstore.DVRSongPlayer
		if len(s.Players) > 0 {
			players = append([]cloudstore.DVRSongPlayer(nil), s.Players...)
		}
		out[i] = cloudstore.DVRSongAnnotation{
			StartTime: s.StartTime,
			EndTime:   s.EndTime,
			TailSec:   s.TailSec,
			ResultAt:  s.ResultAt,
			Outcome:   s.Outcome,
			Title:     s.Title,
			Players:   players,
		}
	}
	return out
}
