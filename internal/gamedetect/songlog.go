package gamedetect

import (
	"fmt"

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
