package cloudstore

import (
	"testing"
	"time"
)

func TestSongResultTime(t *testing.T) {
	start := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	sec := func(n int) time.Time { return start.Add(time.Duration(n) * time.Second) }
	for _, tc := range []struct {
		name string
		song DVRSongAnnotation
		want time.Time
	}{
		{"just after the results settle", DVRSongAnnotation{EndTime: sec(120), TailSec: 5, ResultAt: sec(100)}, sec(101)},
		{"not past the last sighting", DVRSongAnnotation{EndTime: sec(120), TailSec: 5, ResultAt: sec(115)}, sec(115)},
		{"no score was read", DVRSongAnnotation{EndTime: sec(120), TailSec: 5, Outcome: SongOutcomeFailed}, sec(114)},
		{"no final screen", DVRSongAnnotation{EndTime: sec(120), Outcome: SongOutcomeEndedEarly}, time.Time{}},
		{"not before the song", DVRSongAnnotation{EndTime: start}, start},
	} {
		tc.song.StartTime = start
		if got := tc.song.ResultTime(); !got.Equal(tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
