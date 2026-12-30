package cloudserver

import (
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
)

func TestAnonymousSets(t *testing.T) {
	base := time.Date(2026, 5, 1, 18, 0, 0, 0, time.UTC)
	at := func(min float64) time.Time { return base.Add(time.Duration(min * float64(time.Minute))) }
	song := func(start, end float64, players ...cloudstore.DVRSongPlayer) cloudstore.DVRSongAnnotation {
		return cloudstore.DVRSongAnnotation{StartTime: at(start), EndTime: at(end), Title: "Song", Players: players}
	}
	noTag := func(side int) cloudstore.DVRSongPlayer {
		return cloudstore.DVRSongPlayer{Side: side, Chart: "S6", Score: 604_000}
	}
	// A fail screen shows neither a score nor a tag.
	failed := func(side int) cloudstore.DVRSongPlayer { return cloudstore.DVRSongPlayer{Side: side, Chart: "S6"} }
	tagged := func(side int, tag string) cloudstore.DVRSongPlayer {
		return cloudstore.DVRSongPlayer{Side: side, RawTag: tag, Chart: "S15", Score: 950_000}
	}
	named := func(side int, tag string, start, end float64) cloudstore.DVRAnnotation {
		return cloudstore.DVRAnnotation{Side: side, RawTags: []string{tag}, StartTime: at(start), EndTime: at(end)}
	}
	type set struct {
		side       int
		start, end float64
	}

	for _, tc := range []struct {
		name  string
		anns  []cloudstore.DVRAnnotation
		songs []cloudstore.DVRSongAnnotation
		want  []set
	}{
		{
			name: "someone without a tag next to a named player",
			anns: []cloudstore.DVRAnnotation{named(1, "ALICE#1234", 0, 9)},
			songs: []cloudstore.DVRSongAnnotation{
				song(1, 3, tagged(1, "ALICE#1234"), noTag(2)),
				song(3.5, 6, tagged(1, "ALICE#1234"), noTag(2)),
				song(7, 9, tagged(1, "ALICE#1234"), noTag(2)),
			},
			want: []set{{2, 1, 9}},
		},
		{
			name:  "one side played on without them",
			anns:  []cloudstore.DVRAnnotation{named(1, "ALICE#1234", 0, 6)},
			songs: []cloudstore.DVRSongAnnotation{song(1, 3, tagged(1, "ALICE#1234"), noTag(2)), song(4, 6, tagged(1, "ALICE#1234"))},
			want:  []set{{2, 1, 3}},
		},
		{
			name:  "a long break starts a new set",
			songs: []cloudstore.DVRSongAnnotation{song(1, 3, noTag(1)), song(20, 22, noTag(1))},
			want:  []set{{1, 1, 3}, {1, 20, 22}},
		},
		{
			name:  "a named player in between starts a new set",
			anns:  []cloudstore.DVRAnnotation{named(1, "ALICE#1234", 3.5, 4)},
			songs: []cloudstore.DVRSongAnnotation{song(1, 3, noTag(1)), song(5.5, 7, noTag(1))},
			want:  []set{{1, 1, 3}, {1, 5.5, 7}},
		},
		{
			name:  "a named player whose tag was missed on one result screen",
			anns:  []cloudstore.DVRAnnotation{named(1, "ALICE#1234", 0, 1)},
			songs: []cloudstore.DVRSongAnnotation{song(1.5, 3, noTag(1))},
		},
		{
			name:  "a named player who failed before their tag was read",
			anns:  []cloudstore.DVRAnnotation{named(1, "ALICE#1234", 2, 6)},
			songs: []cloudstore.DVRSongAnnotation{song(1, 1.5, failed(1), failed(2)), song(3, 6, tagged(1, "ALICE#1234"))},
		},
		{
			name:  "a failed song in a set",
			songs: []cloudstore.DVRSongAnnotation{song(1, 3, noTag(1)), song(4, 5, failed(1))},
			want:  []set{{1, 1, 5}},
		},
		{
			name:  "old cabs that do not say which side a tag is on",
			anns:  []cloudstore.DVRAnnotation{named(0, "ALICE#1234", 0, 4)},
			songs: []cloudstore.DVRSongAnnotation{song(1, 3, noTag(1), noTag(2))},
		},
		{
			name:  "a song without a side",
			songs: []cloudstore.DVRSongAnnotation{song(1, 3, noTag(0))},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []set
			for _, ann := range anonymousSets(tc.anns, tc.songs) {
				if len(ann.Players) != 1 || ann.Players[0].Label != anonymousPlayerLabel || ann.Players[0].Mapped || ann.Players[0].IsMe || ann.Players[0].RawTag != "" {
					t.Errorf("players = %+v, want one unlinked %q", ann.Players, anonymousPlayerLabel)
				}
				got = append(got, set{ann.Side, ann.StartTime.Sub(base).Minutes(), ann.EndTime.Sub(base).Minutes()})
			}
			if len(got) != len(tc.want) {
				t.Fatalf("sets = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("sets = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// Someone without a tag shows up everywhere that a named player does, and as nothing but an
// occupied side to viewers who may not see names.
func TestAnonymousPlayerOnTimelines(t *testing.T) {
	now := time.Date(2026, 5, 1, 18, 0, 0, 0, time.UTC)
	ago := func(min int) time.Time { return now.Add(-time.Duration(min) * time.Minute) }
	cab := cloudstore.Cab{ID: "piu-1", GameType: "piu_phoenix_2"}
	tl := cloudstore.CabTimeline{
		Annotations: []cloudstore.DVRAnnotation{{Side: 1, RawTags: []string{"ALICE#1234"}, StartTime: ago(20), EndTime: ago(10)}},
		Songs: []cloudstore.DVRSongAnnotation{
			{StartTime: ago(19), EndTime: ago(17), Title: "Song", Players: []cloudstore.DVRSongPlayer{
				{Side: 1, RawTag: "ALICE#1234", Chart: "S15"}, {Side: 2, Chart: "S6", Score: 604_000},
			}},
			// Alice's tag was missed on this one, so nobody else played it.
			{StartTime: ago(15), EndTime: ago(12), Title: "Song", Players: []cloudstore.DVRSongPlayer{
				{Side: 1, Chart: "S15", Score: 950_000}, {Side: 2, Chart: "S5"},
			}},
		},
	}

	p2 := func(pt *playTimelineView) playTimelineSpanView {
		t.Helper()
		if len(pt.Spans) != 2 || pt.Spans[1].Side != 2 {
			t.Fatalf("spans = %+v, want one for each side", pt.Spans)
		}
		return pt.Spans[1]
	}
	want := playTimelineSpanView{Side: 2, StartTime: ago(19), EndTime: ago(12), Label: anonymousPlayerLabel}
	if got := p2(buildPlayTimeline(cloudstore.LiveViewNames, cab, tl, nil, "", now)); got != want {
		t.Errorf("with names: %+v, want %+v", got, want)
	}
	want.Label = ""
	if got := p2(buildPlayTimeline(cloudstore.LiveViewAnonymized, cab, tl, nil, "", now)); got != want {
		t.Errorf("anonymized: %+v, want %+v", got, want)
	}

	songs := resolveTimelineSongsWithProfiles(nil, cab.GameType, "", tl.Annotations, tl.Songs)
	labels := []string{songs[0].Players[0].Label, songs[0].Players[1].Label, songs[1].Players[0].Label, songs[1].Players[1].Label}
	for i, want := range []string{"ALICE#1234", anonymousPlayerLabel, "P1", anonymousPlayerLabel} {
		if labels[i] != want {
			t.Errorf("song labels = %q, want %q at %d", labels, want, i)
		}
	}
}
