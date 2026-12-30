package cloudserver

import (
	"slices"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/gamedetect"
)

// anonymousPlayerLabel stands in for someone who plays without a game account, such as an
// AMPass, so the game shows no tag for them. Keep it in sync with ANONYMOUS_PLAYER in
// web/src/components/timelinePlayerStyle.ts.
const anonymousPlayerLabel = "Anonymous player"

// tagSeen reports whether a tag was read on this side of the cab at some point from start to
// end. Older cabs do not say which side a tag is on, so those count for both.
func tagSeen(annotations []cloudstore.DVRAnnotation, side int, start, end time.Time) bool {
	return slices.ContainsFunc(annotations, func(ann cloudstore.DVRAnnotation) bool {
		return len(ann.RawTags) > 0 && (ann.Side == side || ann.Side == 0) &&
			!ann.StartTime.After(end) && !ann.EndTime.Before(start)
	})
}

// anonymousSets returns the sets of players without a game tag. The cab only tracks sets by
// tag, so these come from the songs: each lasts from its first song to its last.
//
// A missing tag alone is not enough, because it may not have been read yet. At least one song
// must have a score: it is on the result screen, which also shows the player's tag.
func anonymousSets(annotations []cloudstore.DVRAnnotation, songs []cloudstore.DVRSongAnnotation) []dvrAnnotationView {
	type set struct {
		timeSpan
		scored bool
	}
	var out []dvrAnnotationView
	for _, side := range []int{1, 2} {
		var played []set
		for _, song := range songs {
			i := slices.IndexFunc(song.Players, func(p cloudstore.DVRSongPlayer) bool { return p.Side == side })
			if i < 0 || gamedetect.NormalizeGameTag(song.Players[i].RawTag) != "" ||
				tagSeen(annotations, side, song.StartTime.Add(-missedTagWindow), song.EndTime) {
				continue
			}
			played = append(played, set{timeSpan{song.StartTime.UTC(), song.EndTime.UTC()}, song.Players[i].Score > 0})
		}
		slices.SortFunc(played, func(a, b set) int { return a.start.Compare(b.start) })

		var sets []set
		for _, song := range played {
			if n := len(sets); n > 0 && song.start.Sub(sets[n-1].end) <= gamedetect.SetSongGap &&
				!tagSeen(annotations, side, sets[n-1].end, song.start) {
				last := &sets[n-1]
				last.scored = last.scored || song.scored
				if song.end.After(last.end) {
					last.end = song.end
				}
				continue
			}
			sets = append(sets, song)
		}
		for _, set := range sets {
			if set.scored {
				out = append(out, dvrAnnotationView{
					StartTime: set.start,
					EndTime:   set.end,
					Side:      side,
					Players:   []dvrAnnotationPlayerView{{Label: anonymousPlayerLabel}},
				})
			}
		}
	}
	return out
}

// inAnonymousSet reports whether a song is part of one of the anonymousSets on this side.
func inAnonymousSet(sets []dvrAnnotationView, side int, song cloudstore.DVRSongAnnotation) bool {
	return slices.ContainsFunc(sets, func(set dvrAnnotationView) bool {
		return set.Side == side && !song.StartTime.Before(set.StartTime) && !song.EndTime.After(set.EndTime)
	})
}
