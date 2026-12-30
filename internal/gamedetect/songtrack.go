package gamedetect

import (
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/events"
)

// Tunable song range offsets.
const (
	// songLeadIn is how far before the first STAGE NN sighting a song range starts,
	// so it also covers the end of Song Select.
	songLeadIn = 10 * time.Second
	// songTail is how far past the last Stage Result or fail screen sighting a range ends.
	songTail = 5 * time.Second
)

const (
	// stageConfirmWindow is how close together two STAGE sightings must be to start a song,
	// so one misread frame does not.
	stageConfirmWindow = 5 * time.Second
	// stageResumeGrace is how long STAGE can be missing and still be the same song.
	stageResumeGrace = 5 * time.Second
	// stageBlindGrace replaces stageResumeGrace and songOutcomeWait when no frames were
	// sampled for a while, such as during a daemon restart.
	stageBlindGrace = 60 * time.Second
	// stageAbsentBeforeEnd ignores result and fail reads right after a STAGE sighting.
	stageAbsentBeforeEnd = 2 * time.Second
	// songOutcomeWait is how long after STAGE disappears to wait for a result or fail screen.
	songOutcomeWait = 30 * time.Second
	// demoGrace is how long after a DEMO PLAY sighting everything is still part of the demo,
	// because arrows and white flashes in the song's video can hide the words.
	// Starting a real song takes longer than this.
	demoGrace = 10 * time.Second
	// basicConfirmSightings is how many screens in a row without player names mean Basic Mode.
	basicConfirmSightings = 3
	// basicConfirmGap is how far apart those sightings can be.
	basicConfirmGap = 5 * time.Second
	// basicModeTimeout ends Basic Mode if its screens have not been seen for this long. It is
	// longer than any song.
	basicModeTimeout = 10 * time.Minute
	// basicSpanInterval limits how often a Basic Mode span is extended and saved.
	basicSpanInterval = 5 * time.Second
	// minEndedEarlyPlay drops songs that were cut off after less play time than this.
	minEndedEarlyPlay = 15 * time.Second
	// preSongInfoWindow is how recent Song Select data and AMPass tags must be when STAGE appears.
	preSongInfoWindow = 60 * time.Second
	// noPlateWait is how long a final score must show without a plate to count as a fail. The
	// plate normally appears about half a second after the score.
	noPlateWait = 2 * time.Second
	// SetSongGap is the longest time between two songs of a set.
	SetSongGap = 5 * time.Minute
	// openSongSaveInterval limits how often an in-progress song is written to disk.
	openSongSaveInterval = 5 * time.Second
)

// openSong is a song being played, from its first STAGE sighting until its outcome is known.
type openSong struct {
	FirstStage time.Time                  `json:"first_stage"`
	LastStage  time.Time                  `json:"last_stage"`
	Title      string                     `json:"title,omitempty"`
	Players    []cloudstore.DVRSongPlayer `json:"players,omitempty"`

	// SinglesFrames and DoublesFrames count the frames seen with each layout.
	SinglesFrames int `json:"singles_frames,omitempty"`
	DoublesFrames int `json:"doubles_frames,omitempty"`

	// blind is set when sampling stopped for a while since LastStage.
	blind bool
}

// RecordScreen advances song tracking with the screen seen at now. It returns true if the
// published song list changed.
func (t *AnnotationTracker) RecordScreen(now time.Time, screen Screen) bool {
	now = now.UTC()
	t.mu.Lock()
	defer t.mu.Unlock()
	changed := t.recordScreenLocked(now, screen)
	if changed {
		t.saveLocked()
	}
	return changed
}

// RecordSelection records the song that was selected on Song Select at the given time.
// Reading it takes a while, so the song may already have started.
func (t *AnnotationTracker) RecordSelection(at time.Time, sel DetectedSongResult) {
	at = at.UTC()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.selection = &sel
	t.selectionAt = at
	if t.open != nil && at.Before(t.open.FirstStage) {
		t.open.Title, t.open.Players = t.preSongInfoLocked(t.open.FirstStage)
		t.logOpenSongLocked(events.SongUpdated)
		t.saveLocked()
	}
}

// RecordStageLayout records which layout a STAGE frame had, after RecordScreen.
func (t *AnnotationTracker) RecordStageLayout(doubles bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case t.open == nil:
	case doubles:
		t.open.DoublesFrames++
	default:
		t.open.SinglesFrames++
	}
}

// chosenPlayers returns the players with the charts chosen on Song Select, leaving out charts
// that do not fit the layout that was played.
func (o *openSong) chosenPlayers() []cloudstore.DVRSongPlayer {
	players := slices.Clone(o.Players)
	for i := range players {
		if o.SinglesFrames+o.DoublesFrames > 0 && players[i].Chart != "" {
			single := strings.HasPrefix(players[i].Chart, "S")
			if single != (o.SinglesFrames > o.DoublesFrames) {
				players[i].Chart = ""
			}
		}
	}
	return players
}

// RecordPlayResult corrects the charts of the set that just ended with the ones listed on Play
// Result, oldest first for each side. It returns true if any song changed.
func (t *AnnotationTracker) RecordPlayResult(now time.Time, charts [2][]string) bool {
	now = now.UTC()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.open != nil || t.inDemoLocked(now) || t.inBasicModeLocked(now) {
		return false
	}
	changed := false
	for i, played := range charts {
		changed = t.correctChartsLocked(now, i+1, played) || changed
	}
	if changed {
		t.saveLocked()
	}
	return changed
}

func (t *AnnotationTracker) correctChartsLocked(now time.Time, side int, charts []string) bool {
	if len(charts) == 0 || len(charts) > len(t.songs) {
		return false
	}
	songs := t.songs[len(t.songs)-len(charts):]
	players := make([]*cloudstore.DVRSongPlayer, len(songs))
	next, maxGap := now, defaultStageResultBridge
	for i := len(songs) - 1; i >= 0; i-- {
		if next.Sub(songs[i].EndTime) > maxGap {
			return false
		}
		next, maxGap = songs[i].StartTime, SetSongGap
		for j := range songs[i].Players {
			if songs[i].Players[j].Side == side {
				players[i] = &songs[i].Players[j]
			}
		}
		// Charts read from Stage Result are right, so a different one means that these are
		// not the listed songs.
		if p := players[i]; p == nil || (p.Score > 0 && p.Chart != "" && p.Chart != charts[i]) {
			return false
		}
	}
	changed := false
	for i, p := range players {
		if p.Chart != charts[i] {
			p.Chart = charts[i]
			changed = true
			t.logSongLocked(events.SongUpdated, songs[i], nil)
		}
	}
	return changed
}

func (t *AnnotationTracker) recordScreenLocked(now time.Time, screen Screen) bool {
	if t.open != nil && (t.lastObservedAt.IsZero() || now.Sub(t.lastObservedAt) > stageResumeGrace) {
		t.open.blind = true
	}
	t.lastObservedAt = now

	if screen == ScreenDemo {
		t.lastDemoAt = now
		return t.dropDemoSongLocked(now)
	}
	if t.inDemoLocked(now) {
		return false
	}
	switch screen {
	case ScreenBasicSelect, ScreenBasicResult:
		return t.recordBasicLocked(now, screen)
	case ScreenSongSelect, ScreenResult:
		// A player's name is showing.
		t.basicSightings = 0
	}
	if t.inBasicModeLocked(now) {
		return t.recordBasicPlayLocked(now, screen)
	}

	changed := false
	if t.open != nil {
		wait := songOutcomeWait
		if t.open.blind {
			wait = stageBlindGrace
		}
		if now.Sub(t.open.LastStage) > wait {
			changed = t.endOpenSongEarlyLocked()
		}
	}

	switch screen {
	case ScreenStage:
		return t.recordStageLocked(now) || changed
	case ScreenFail:
		return t.recordOutcomeLocked(now, cloudstore.SongOutcomeFailed, nil) || changed
	case ScreenResult:
		return t.recordOutcomeLocked(now, cloudstore.SongOutcomeFinished, nil) || changed
	case ScreenSongSelect:
		if t.open != nil && now.Sub(t.open.LastStage) > stageResumeGrace {
			changed = t.endOpenSongEarlyLocked() || changed
		}
	}
	return changed
}

// inDemoLocked reports whether now is during or just after a demo.
func (t *AnnotationTracker) inDemoLocked(now time.Time) bool {
	return !t.lastDemoAt.IsZero() && !now.Before(t.lastDemoAt) && now.Sub(t.lastDemoAt) <= demoGrace
}

// dropDemoSongLocked discards STAGE sightings that turned out to be a demo. A song whose STAGE
// was gone before the demo began was real, so it is closed instead. It returns true if a song
// was published.
func (t *AnnotationTracker) dropDemoSongLocked(now time.Time) bool {
	t.pendingStageAt = time.Time{}
	if t.open == nil {
		return false
	}
	if now.Sub(t.open.LastStage) > stageResumeGrace {
		return t.endOpenSongEarlyLocked()
	}
	t.logDroppedLocked("demo_play")
	t.open = nil
	t.saveLocked()
	return false
}

// recordBasicLocked handles a Song Select or Stage Result sighting without player names. It
// returns true if a song was published or the Basic Mode span changed.
func (t *AnnotationTracker) recordBasicLocked(now time.Time, screen Screen) bool {
	if !t.inBasicModeLocked(now) && now.Sub(t.basicAt) > basicConfirmGap {
		t.basicSightings = 0
	}
	if t.basicSightings == 0 || t.basicSightings >= basicConfirmSightings {
		// Once Basic Mode is confirmed, a new span starts right away.
		t.basicSince = now
	}
	t.basicSightings++
	t.basicAt = now
	if t.basicSightings < basicConfirmSightings {
		return false
	}
	t.pendingStageAt = time.Time{}
	if t.open == nil {
		return t.extendBasicSpanLocked(t.basicSince, now)
	}
	if screen == ScreenBasicSelect {
		// An earlier player's song was cut off before this Basic Mode session.
		published := t.endOpenSongEarlyLocked()
		return t.extendBasicSpanLocked(t.basicSince, now) || published
	}
	// The result belongs to the open song, so that was played in Basic Mode.
	start := t.open.FirstStage
	t.logDroppedLocked("basic_mode")
	t.open = nil
	t.saveLocked()
	return t.extendBasicSpanLocked(start, now)
}

// recordBasicPlayLocked handles screens that look the same in Basic Mode as with players. It
// returns true if the Basic Mode span changed.
func (t *AnnotationTracker) recordBasicPlayLocked(now time.Time, screen Screen) bool {
	switch screen {
	case ScreenStage:
		if now.Sub(t.basicStageAt) > stageResumeGrace {
			t.basicStageSince = now
		}
		t.basicStageAt = now
		// The idle cab's demo can show STAGE for a moment before the words DEMO PLAY.
		if now.Sub(t.basicStageSince) < demoGrace {
			return false
		}
	case ScreenFail:
	default:
		return false
	}
	return t.extendBasicSpanLocked(now, now)
}

// extendBasicSpanLocked extends the current Basic Mode span to now, or adds one from start if
// the cab was idle or someone else played since the last one. It returns true if the span
// changed, which is at most once per basicSpanInterval.
func (t *AnnotationTracker) extendBasicSpanLocked(start, now time.Time) bool {
	if n := len(t.spans); n > 0 && t.spans[n-1].BasicMode {
		last := &t.spans[n-1]
		if now.Sub(last.EndTime) <= t.bridgeWindow && !t.lastDemoAt.After(last.EndTime) {
			if now.Sub(last.EndTime) < basicSpanInterval {
				return false
			}
			last.EndTime = now
			return true
		}
	}
	t.spans = append(t.spans, cloudstore.DVRAnnotation{StartTime: start, EndTime: now, BasicMode: true})
	if len(t.spans) > 500 {
		t.spans = t.spans[len(t.spans)-500:]
	}
	return true
}

func (t *AnnotationTracker) inBasicModeLocked(now time.Time) bool {
	return t.basicSightings >= basicConfirmSightings && now.Sub(t.basicAt) <= basicModeTimeout
}

// InBasicMode reports whether the cab is being played in Basic Mode, which has no player
// accounts, so only the time it was played is tracked.
func (t *AnnotationTracker) InBasicMode(now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.inBasicModeLocked(now.UTC())
}

func (t *AnnotationTracker) recordStageLocked(now time.Time) bool {
	changed := false
	if t.open != nil {
		grace := stageResumeGrace
		if t.open.blind {
			grace = stageBlindGrace
		}
		if now.Sub(t.open.LastStage) <= grace {
			t.open.LastStage = now
			t.open.blind = false
			if now.Sub(t.openSavedAt) >= openSongSaveInterval {
				t.openSavedAt = now
				t.saveLocked()
			}
			return false
		}
		changed = t.endOpenSongEarlyLocked()
	}
	if t.pendingStageAt.IsZero() || now.Sub(t.pendingStageAt) > stageConfirmWindow {
		t.pendingStageAt = now
		return changed
	}
	first := t.pendingStageAt
	t.pendingStageAt = time.Time{}
	title, players := t.preSongInfoLocked(first)
	t.open = &openSong{FirstStage: first, LastStage: now, Title: title, Players: players}
	t.logOpenSongLocked(events.SongStarted)
	t.openSavedAt = now
	t.saveLocked()
	return changed
}

// preSongInfoLocked returns the title and players last seen on Song Select before stageAt.
// Tags missing from the selection come from the AMPass spans.
func (t *AnnotationTracker) preSongInfoLocked(stageAt time.Time) (string, []cloudstore.DVRSongPlayer) {
	oldest := stageAt.Add(-preSongInfoWindow)
	var title string
	var players []cloudstore.DVRSongPlayer
	onlyChart := ""
	if t.selection != nil && !t.selectionAt.Before(oldest) && t.selectionAt.Before(stageAt) {
		title = strings.TrimSpace(t.selection.Title)
		players = normalizeSongPlayers(t.selection.Players)
		onlyChart = t.selection.OnlyChart
		for i := range players {
			// Song Select can only show an earlier best score, not one for this play.
			players[i].Score = 0
		}
	}
	for side := 1; side <= 2; side++ {
		tag := ""
		for i := len(t.spans) - 1; i >= 0; i-- {
			if sp := t.spans[i]; sp.Side == side {
				if !sp.EndTime.Before(oldest) && len(sp.RawTags) > 0 {
					tag = sp.RawTags[0]
				}
				break
			}
		}
		if tag == "" {
			continue
		}
		found := false
		for i := range players {
			if players[i].Side == side {
				found = true
				if players[i].RawTag == "" {
					players[i].RawTag = tag
				}
			}
		}
		if !found {
			players = append(players, cloudstore.DVRSongPlayer{RawTag: tag, Side: side})
		}
	}
	for i := range players {
		if players[i].Chart == "" {
			players[i].Chart = onlyChart
		}
	}
	sort.Slice(players, func(i, j int) bool { return players[i].Side < players[j].Side })
	return title, players
}

// recordOutcomeLocked handles a Stage Result or fail screen sighting.
func (t *AnnotationTracker) recordOutcomeLocked(now time.Time, outcome string, song *DetectedSongResult) bool {
	t.pendingStageAt = time.Time{}
	var title string
	var players []cloudstore.DVRSongPlayer
	if song != nil {
		title = strings.TrimSpace(song.Title)
		players = normalizeSongPlayers(song.Players)
	}
	next := cloudstore.DVRSongAnnotation{
		EndTime: now.Add(songTail),
		TailSec: songTail.Seconds(),
		Outcome: outcome,
		Title:   title,
		Players: players,
	}
	if hasScore(players) {
		next.ResultAt = now
	}

	if t.open != nil {
		if now.Sub(t.open.LastStage) < stageAbsentBeforeEnd {
			return false
		}
		if outcome == cloudstore.SongOutcomeFailed {
			next.Title, next.Players = t.open.Title, t.open.chosenPlayers()
		}
		next.StartTime = t.songStartLocked(t.open.FirstStage)
		t.logSongLocked(events.SongEnded, next, t.open)
		t.open = nil
		t.appendSongLocked(next)
		return true
	}

	// Later sightings of the same screen extend the song that just ended.
	if n := len(t.songs); n > 0 {
		last := &t.songs[n-1]
		if now.Sub(last.SightedEnd()) <= defaultStageResultBridge {
			switch {
			case last.Outcome == cloudstore.SongOutcomeEndedEarly:
				// The outcome screen appeared after the wait ran out.
				next.StartTime = last.StartTime
				if outcome == cloudstore.SongOutcomeFailed {
					next.Title, next.Players = last.Title, last.Players
				}
				*last = next
				t.logSongLocked(events.SongUpdated, next, nil)
				return true
			case last.Outcome == cloudstore.SongOutcomeFinished && outcome == cloudstore.SongOutcomeFailed:
				// The first outcome screen decides how the song ended.
				return false
			}
			// A Stage Result after a fail screen still has the scores of the failed song.
			if next.EndTime.After(last.EndTime) {
				last.EndTime = next.EndTime
				last.TailSec = next.TailSec
			}
			longerTitle := len(title) > len(last.Title)
			if longerTitle {
				last.Title = title
			}
			merged := mergeSongPlayers(last, players)
			if merged && hasScore(players) {
				last.ResultAt = now
			}
			if merged || longerTitle {
				t.logSongLocked(events.ResultRead, *last, nil)
			}
			return true
		}
	}

	if outcome == cloudstore.SongOutcomeFinished && title == "" && len(players) == 0 {
		return false
	}
	if t.Warn != nil {
		t.Warn("Song ended without a STAGE sighting; guessing its start time", "outcome", outcome, "song", title)
	}
	next.StartTime = t.guessSongStartLocked(now)
	if outcome == cloudstore.SongOutcomeFailed {
		next.Title, next.Players = t.preSongInfoLocked(next.StartTime)
	}
	t.logSongLocked(events.SongEnded, next, nil)
	t.appendSongLocked(next)
	return true
}

func hasScore(players []cloudstore.DVRSongPlayer) bool {
	return slices.ContainsFunc(players, func(p cloudstore.DVRSongPlayer) bool { return p.Score > 0 })
}

// markPlayersWithoutPlateLocked marks players of the latest song as failed once their final
// score has been showing without a plate for a while.
func (t *AnnotationTracker) markPlayersWithoutPlateLocked(now time.Time, song *DetectedSongResult) {
	if song == nil || len(t.songs) == 0 {
		return
	}
	last := &t.songs[len(t.songs)-1]
	if !t.noPlateSong.Equal(last.StartTime) {
		t.noPlateSong = last.StartTime
		t.noPlateSince = [3]time.Time{}
		t.plateLogged = [3]string{}
	}
	for _, p := range song.Players {
		if p.Side < 1 || p.Side > 2 || p.HasPlate || p.Score <= 0 {
			continue
		}
		since := &t.noPlateSince[p.Side]
		if since.IsZero() {
			*since = now
		}
		if now.Sub(*since) < noPlateWait {
			continue
		}
		for i := range last.Players {
			if last.Players[i].Side == p.Side && last.Players[i].Result == "" {
				last.Players[i].Result = cloudstore.PlayerFailed
			}
		}
	}
}

// endOpenSongEarlyLocked closes the open song at its last STAGE sighting, dropping it if it
// was barely played. It returns true if a song was published.
func (t *AnnotationTracker) endOpenSongEarlyLocked() bool {
	o := t.open
	if o.LastStage.Sub(o.FirstStage) < minEndedEarlyPlay {
		t.logDroppedLocked("barely_played")
		t.open = nil
		t.saveLocked()
		return false
	}
	t.open = nil
	song := cloudstore.DVRSongAnnotation{
		StartTime: t.songStartLocked(o.FirstStage),
		EndTime:   o.LastStage,
		Outcome:   cloudstore.SongOutcomeEndedEarly,
		Title:     o.Title,
		Players:   o.chosenPlayers(),
	}
	t.logSongLocked(events.SongEnded, song, o)
	t.appendSongLocked(song)
	t.saveLocked()
	return true
}

// EndOpenSong closes any song in progress, for when recording stops. It returns true if the
// published song list changed.
func (t *AnnotationTracker) EndOpenSong() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pendingStageAt = time.Time{}
	if t.open == nil {
		return false
	}
	return t.endOpenSongEarlyLocked()
}

// songStartLocked applies the lead-in without overlapping the previous song.
func (t *AnnotationTracker) songStartLocked(firstStage time.Time) time.Time {
	start := firstStage.Add(-songLeadIn)
	if n := len(t.songs); n > 0 && start.Before(t.songs[n-1].EndTime) {
		start = t.songs[n-1].EndTime
		if start.After(firstStage) {
			start = firstStage
		}
	}
	return start
}

func (t *AnnotationTracker) appendSongLocked(song cloudstore.DVRSongAnnotation) {
	t.songs = append(t.songs, song)
	if len(t.songs) > 500 {
		t.songs = t.songs[len(t.songs)-500:]
	}
}
