package gamedetect

import (
	"fmt"
	"math"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/events"
)

var outcomeEvents = map[string]string{
	cloudstore.SongOutcomeFinished:   "result_screen",
	cloudstore.SongOutcomeFailed:     "fail_screen",
	cloudstore.SongOutcomeEndedEarly: "ended_early",
}

// logSongLocked logs a song without its scores or who played it. open is set if the song was being played.
func (t *AnnotationTracker) logSongLocked(kind string, song cloudstore.DVRSongAnnotation, open *openSong) {
	if t.Events == nil {
		return
	}
	f := t.songFieldsLocked(song.Title, song.Players)
	f["song_start"], f["song_end"], f["result_at"] = song.StartTime, song.EndTime, song.ResultAt
	f["outcome"] = outcomeEvents[song.Outcome]
	if open != nil {
		f["stage_first"], f["stage_last"] = open.FirstStage, open.LastStage
	} else if kind == events.SongEnded {
		f["start_guessed"] = true
	}
	t.Events.Record(kind, f)
}

func (t *AnnotationTracker) logOpenSongLocked(kind string) {
	if t.Events == nil {
		return
	}
	f := t.songFieldsLocked(t.open.Title, t.open.Players)
	f["stage_first"], f["stage_last"] = t.open.FirstStage, t.open.LastStage
	t.Events.Record(kind, f)
}

// logPlatesLocked logs whether the plates of the latest song's players could be read. A plate comes
// after the score, so nothing is logged before there is a score or a plate.
func (t *AnnotationTracker) logPlatesLocked(res DetectionResult) {
	if t.Events == nil || res.Song == nil || len(t.songs) == 0 {
		return
	}
	if start := t.songs[len(t.songs)-1].StartTime; !t.plateLoggedSong.Equal(start) {
		t.plateLoggedSong, t.plateLogged = start, [3]string{}
	}
	for _, p := range res.Song.Players {
		if p.Side < 1 || p.Side > 2 || (p.Score <= 0 && !p.HasPlate) {
			continue
		}
		plate := res.Plates[p.Side-1]
		if plate.State == t.plateLogged[p.Side] {
			continue
		}
		t.plateLogged[p.Side] = plate.State
		t.Events.Record(events.PlateChecked, events.F{
			"side": fmt.Sprintf("P%d", p.Side), "chart": p.Chart, "song_start": t.songs[len(t.songs)-1].StartTime,
			"plate": plate.State, "plate_match": math.Round(plate.Match * 100)})
	}
}

func (t *AnnotationTracker) logDroppedLocked(reason string) {
	t.Events.Record(events.SongDropped, events.F{
		"reason": reason, "stage_first": t.open.FirstStage, "stage_last": t.open.LastStage})
}

func (t *AnnotationTracker) songFieldsLocked(title string, players []cloudstore.DVRSongPlayer) events.F {
	f := events.F{"titled": title != ""}
	// The title is text from the screen, so it is left out if it could be the name of a player.
	var tags []string
	for _, p := range players {
		tags = append(tags, p.RawTag)
		if p.Side == 1 || p.Side == 2 {
			side := fmt.Sprintf("p%d_", p.Side)
			f[side+"chart"], f[side+"tagged"], f[side+"scored"] = p.Chart, p.RawTag != "", p.Score > 0
		}
	}
	for _, sp := range t.spans {
		tags = append(tags, sp.RawTags...)
	}
	f["song"] = events.SongTitle(title, tags...)
	return f
}
