package gamedetect

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
)

var trackBase = time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

func at(sec int) time.Time { return trackBase.Add(time.Duration(sec) * time.Second) }

// feed records the same screen once per second from second `from` through second `to`.
func feed(tr *AnnotationTracker, from, to int, screen Screen) {
	for s := from; s <= to; s++ {
		tr.RecordScreen(at(s), screen)
	}
}

// feedSelect shows Song Select with ALICE choosing "Selected Song" S21.
func feedSelect(tr *AnnotationTracker, from, to int) {
	feed(tr, from, to, ScreenSongSelect)
	tr.RecordFrame(at(to), DetectionResult{Tags: []string{"ALICE#1234"}, P1Tag: "ALICE#1234"})
	tr.RecordSelection(at(to), DetectedSongResult{
		Title:   "Selected Song",
		Players: []DetectedSongPlayer{{Side: 1, Chart: "S21", Score: 990000}},
	})
}

var resultFrame = DetectionResult{
	IsStageResult: true,
	Song: &DetectedSongResult{
		Title:   "Result Song",
		Players: []DetectedSongPlayer{{RawTag: "ALICE#1234", Side: 1, Chart: "S21", Score: 950000}},
	},
}

func wantSongs(t *testing.T, tr *AnnotationTracker, n int) []cloudstore.DVRSongAnnotation {
	t.Helper()
	songs := tr.SnapshotSongs()
	if len(songs) != n {
		t.Fatalf("got %d songs, want %d: %+v", len(songs), n, songs)
	}
	return songs
}

func wantRange(t *testing.T, s cloudstore.DVRSongAnnotation, start, end time.Time, outcome string) {
	t.Helper()
	if !s.StartTime.Equal(start) || !s.EndTime.Equal(end) || s.Outcome != outcome {
		t.Fatalf("got [%v, %v] %q, want [%v, %v] %q", s.StartTime, s.EndTime, s.Outcome, start, end, outcome)
	}
}

func TestStageTrackingFinished(t *testing.T) {
	tr := NewAnnotationTracker("")
	feedSelect(tr, 0, 30)
	feed(tr, 31, 39, ScreenUnknown)
	feed(tr, 40, 160, ScreenStage)
	wantSongs(t, tr, 0)
	feed(tr, 161, 165, ScreenUnknown)
	feed(tr, 166, 180, ScreenResult)
	// Results missing a field are not filled in from Song Select. OCR arrives late.
	tr.RecordFrame(at(170), DetectionResult{IsStageResult: true, Song: &DetectedSongResult{
		Players: []DetectedSongPlayer{{Side: 1, Score: 950000}},
	}})
	s := wantSongs(t, tr, 1)[0]
	wantRange(t, s, at(40).Add(-songLeadIn), at(180).Add(songTail), cloudstore.SongOutcomeFinished)
	if !s.SightedEnd().Equal(at(180)) {
		t.Fatalf("SightedEnd = %v", s.SightedEnd())
	}
	if s.Title != "" || len(s.Players) != 1 || s.Players[0].Chart != "" {
		t.Fatalf("results were filled from Song Select: %+v", s)
	}
}

func TestStageTrackingFailedUsesSongSelect(t *testing.T) {
	tr := NewAnnotationTracker("")
	feedSelect(tr, 0, 30)
	feed(tr, 40, 70, ScreenStage)
	feed(tr, 71, 80, ScreenFail)
	s := wantSongs(t, tr, 1)[0]
	wantRange(t, s, at(30), at(80).Add(songTail), cloudstore.SongOutcomeFailed)
	if s.Title != "Selected Song" || len(s.Players) != 1 {
		t.Fatalf("unexpected song info: %+v", s)
	}
	if p := s.Players[0]; p.RawTag != "ALICE#1234" || p.Chart != "S21" || p.Score != 0 {
		t.Fatalf("unexpected player: %+v", p)
	}
}

func TestStageTrackingFailedThenResult(t *testing.T) {
	tr := NewAnnotationTracker("")
	feedSelect(tr, 0, 30)
	feed(tr, 40, 70, ScreenStage)
	feed(tr, 71, 80, ScreenFail)
	feed(tr, 81, 90, ScreenResult)
	for _, r := range [][2]int{{84, 210000}, {86, 333792}, {90, 333792}} {
		tr.RecordFrame(at(r[0]), DetectionResult{IsStageResult: true, Song: &DetectedSongResult{
			Players: []DetectedSongPlayer{{Side: 1, Chart: "S21", Score: r[1]}},
		}})
	}
	feed(tr, 91, 92, ScreenFail)
	s := wantSongs(t, tr, 1)[0]
	if s.Outcome != cloudstore.SongOutcomeFailed || !s.StartTime.Equal(at(30)) || s.EndTime.Before(at(90).Add(songTail)) {
		t.Fatalf("unexpected song: %+v", s)
	}
	if s.Title != "Selected Song" || len(s.Players) != 1 {
		t.Fatalf("unexpected song info: %+v", s)
	}
	if !s.ResultAt.Equal(at(86)) {
		t.Fatalf("ResultAt = %v, want when the final score appeared (%v)", s.ResultAt, at(86))
	}
	p := s.Players[0]
	if p.RawTag != "ALICE#1234" || p.Chart != "S21" || p.Score != 333792 || p.Plate != "" {
		t.Fatalf("unexpected player: %+v", p)
	}
	if got := FormatResultShort(p.Score, p.Plate); got != "333k F" {
		t.Fatalf("label = %q", got)
	}
}

func TestStageTrackingIgnoresStaleSongSelect(t *testing.T) {
	tr := NewAnnotationTracker("")
	feedSelect(tr, 0, 10)
	feed(tr, 11, 99, ScreenUnknown)
	feed(tr, 100, 130, ScreenStage)
	feed(tr, 131, 135, ScreenFail)
	if s := wantSongs(t, tr, 1)[0]; s.Title != "" || len(s.Players) != 0 {
		t.Fatalf("stale Song Select data was used: %+v", s)
	}
}

func TestStageTrackingEndedEarly(t *testing.T) {
	for name, after := range map[string]func(*AnnotationTracker){
		"timeout":        func(tr *AnnotationTracker) { feed(tr, 71, 101, ScreenUnknown) },
		"song select":    func(tr *AnnotationTracker) { feedSelect(tr, 71, 76) },
		"next stage":     func(tr *AnnotationTracker) { feed(tr, 71, 79, ScreenUnknown); feed(tr, 80, 81, ScreenStage) },
		"recording stop": func(tr *AnnotationTracker) { tr.EndOpenSong() },
	} {
		t.Run(name, func(t *testing.T) {
			tr := NewAnnotationTracker("")
			feed(tr, 40, 70, ScreenStage)
			after(tr)
			wantRange(t, wantSongs(t, tr, 1)[0], at(30), at(70), cloudstore.SongOutcomeEndedEarly)
		})
	}
}

func TestStageTrackingDropsVeryShortSong(t *testing.T) {
	tr := NewAnnotationTracker("")
	feed(tr, 40, 54, ScreenStage)
	feed(tr, 55, 90, ScreenUnknown)
	wantSongs(t, tr, 0)
}

func TestStageTrackingMisreads(t *testing.T) {
	tr := NewAnnotationTracker("")
	feed(tr, 0, 0, ScreenStage) // A single false sighting does not start a song.
	feed(tr, 1, 39, ScreenUnknown)
	feed(tr, 40, 60, ScreenStage)
	feed(tr, 61, 61, ScreenResult) // PERFECT/GREAT judgments can look like results mid-song.
	feedSelect(tr, 62, 62)
	feed(tr, 63, 64, ScreenUnknown)
	feed(tr, 65, 100, ScreenStage)
	wantSongs(t, tr, 0)
	feed(tr, 101, 110, ScreenResult)
	wantRange(t, wantSongs(t, tr, 1)[0], at(30), at(110).Add(songTail), cloudstore.SongOutcomeFinished)
}

func TestStageTrackingLateResultReplacesEndedEarly(t *testing.T) {
	tr := NewAnnotationTracker("")
	feed(tr, 40, 70, ScreenStage)
	feed(tr, 71, 104, ScreenUnknown)
	feed(tr, 105, 110, ScreenResult)
	tr.RecordFrame(at(106), resultFrame)
	s := wantSongs(t, tr, 1)[0]
	wantRange(t, s, at(30), at(110).Add(songTail), cloudstore.SongOutcomeFinished)
	if s.Title != "Result Song" {
		t.Fatalf("title = %q", s.Title)
	}
}

func TestStageTrackingRangesDoNotOverlap(t *testing.T) {
	tr := NewAnnotationTracker("")
	feed(tr, 0, 30, ScreenStage)
	feed(tr, 33, 40, ScreenResult)
	feed(tr, 48, 80, ScreenStage)
	feed(tr, 83, 90, ScreenResult)
	songs := wantSongs(t, tr, 2)
	if !songs[1].StartTime.Equal(songs[0].EndTime) {
		t.Fatalf("second song starts at %v, want %v", songs[1].StartTime, songs[0].EndTime)
	}
}

func TestStageTrackingResumesAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "annotations.json")
	feed(NewAnnotationTracker(path), 40, 70, ScreenStage)

	tr := NewAnnotationTracker(path)
	feed(tr, 110, 112, ScreenUnknown)
	feed(tr, 113, 150, ScreenStage)
	feed(tr, 153, 160, ScreenResult)
	wantRange(t, wantSongs(t, tr, 1)[0], at(30), at(160).Add(songTail), cloudstore.SongOutcomeFinished)

	// Never seen again: ends at the last saved sighting, at most openSongSaveInterval old.
	feed(NewAnnotationTracker(path), 200, 230, ScreenStage)
	tr = NewAnnotationTracker(path)
	feed(tr, 400, 401, ScreenUnknown)
	s := wantSongs(t, tr, 2)[1]
	if s.Outcome != cloudstore.SongOutcomeEndedEarly || !s.StartTime.Equal(at(190)) ||
		s.EndTime.After(at(230)) || s.EndTime.Before(at(230).Add(-openSongSaveInterval)) {
		t.Fatalf("unexpected interrupted song: %+v", s)
	}
}

func TestStageTrackingFallbackWarnsWithoutStage(t *testing.T) {
	tr := NewAnnotationTracker("")
	warned := 0
	tr.Warn = func(string, ...any) { warned++ }
	feedSelect(tr, 0, 30)
	feed(tr, 31, 149, ScreenUnknown)
	feed(tr, 150, 160, ScreenResult)
	wantSongs(t, tr, 0) // Nothing to show until the results are read.
	tr.RecordFrame(at(160), resultFrame)
	wantRange(t, wantSongs(t, tr, 1)[0], at(30), at(160).Add(songTail), cloudstore.SongOutcomeFinished)
	if warned != 1 {
		t.Fatalf("warned %d times, want 1", warned)
	}
}

func TestStageTrackingSelectionReadAfterStageAppears(t *testing.T) {
	tr := NewAnnotationTracker("")
	feed(tr, 0, 10, ScreenSongSelect)
	feed(tr, 15, 20, ScreenStage)
	tr.RecordSelection(at(10), DetectedSongResult{Title: "Slow OCR"})
	feed(tr, 21, 40, ScreenStage)
	feed(tr, 43, 45, ScreenFail)
	if s := wantSongs(t, tr, 1)[0]; s.Title != "Slow OCR" {
		t.Fatalf("title = %q", s.Title)
	}
}

func TestStageTrackingPassAndFailFromPlates(t *testing.T) {
	tr := NewAnnotationTracker("")
	feed(tr, 0, 30, ScreenStage)
	feed(tr, 34, 50, ScreenResult)
	results := func(sec, score int, p1Plate bool, noPlateFor time.Duration) {
		p1 := DetectedSongPlayer{Side: 1, Chart: "S21", Score: score, HasPlate: p1Plate}
		if p1Plate {
			p1.Plate = "ROUGH"
		}
		if !p1Plate {
			p1.NoPlateFor = noPlateFor
		}
		tr.RecordFrame(at(sec), DetectionResult{IsStageResult: true, Song: &DetectedSongResult{
			Title:   "Song",
			Players: []DetectedSongPlayer{p1, {Side: 2, Chart: "S18", Score: score, NoPlateFor: noPlateFor}},
		}})
	}
	results(34, 0, false, 0)                // Scores have not appeared yet.
	results(37, 900000, false, time.Second) // The plate has not appeared yet.
	for _, p := range wantSongs(t, tr, 1)[0].Players {
		if p.Result != "" {
			t.Fatalf("decided too early: %+v", p)
		}
	}
	results(40, 900000, true, noPlateWait)
	p := wantSongs(t, tr, 1)[0].Players
	if got := wantSongs(t, tr, 1)[0].ResultAt; !got.Equal(at(40)) {
		t.Fatalf("ResultAt = %v, want when the plate appeared (%v)", got, at(40))
	}
	if p[0].Result != cloudstore.PlayerPassed || p[0].Plate != "ROUGH" || p[1].Result != cloudstore.PlayerFailed || p[1].Plate != "" {
		t.Fatalf("got %+v", p)
	}
}

func TestStageTrackingIgnoresDemo(t *testing.T) {
	tr := NewAnnotationTracker("")
	// STAGE is seen before and between DEMO PLAY sightings, and results may follow.
	feed(tr, 0, 2, ScreenStage)
	feed(tr, 3, 30, ScreenDemo)
	feed(tr, 31, 36, ScreenStage)
	feed(tr, 37, 60, ScreenDemo)
	feed(tr, 61, 63, ScreenStage)
	feed(tr, 64, 66, ScreenResult)
	if tr.RecordFrame(at(66), resultFrame) {
		t.Error("demo result changed the annotations")
	}
	feed(tr, 67, 120, ScreenUnknown)
	wantSongs(t, tr, 0)
	if spans := tr.Snapshot(); len(spans) != 0 {
		t.Errorf("got spans %+v", spans)
	}

	// The next real song is tracked as usual.
	feedSelect(tr, 121, 140)
	feed(tr, 145, 260, ScreenStage)
	feed(tr, 263, 270, ScreenFail)
	if s := wantSongs(t, tr, 1)[0]; s.Title != "Selected Song" {
		t.Errorf("got %+v", s)
	}
}

func TestStageTrackingKeepsRealSongBeforeDemo(t *testing.T) {
	tr := NewAnnotationTracker("")
	feedSelect(tr, 0, 30)
	feed(tr, 40, 100, ScreenStage)
	feed(tr, 101, 115, ScreenUnknown)
	feed(tr, 116, 150, ScreenDemo)
	wantRange(t, wantSongs(t, tr, 1)[0], at(40).Add(-songLeadIn), at(100), cloudstore.SongOutcomeEndedEarly)
}

func TestStageTrackingIgnoresBasicMode(t *testing.T) {
	tr := NewAnnotationTracker("")
	feed(tr, 0, 20, ScreenBasicSelect)
	feed(tr, 21, 25, ScreenUnknown)
	feed(tr, 26, 120, ScreenStage)
	feed(tr, 123, 140, ScreenBasicResult)
	feed(tr, 145, 160, ScreenBasicSelect)
	feed(tr, 165, 240, ScreenStage)
	feed(tr, 243, 246, ScreenFail)
	if !tr.InBasicMode(at(250)) || tr.RecordFrame(at(250), resultFrame) {
		t.Error("not in Basic Mode")
	}
	wantSongs(t, tr, 0)
	wantBasicSpans(t, tr, [2]int{0, 246})

	// A player with a name comes next.
	feedSelect(tr, 280, 300)
	feed(tr, 305, 400, ScreenStage)
	feed(tr, 403, 410, ScreenFail)
	if s := wantSongs(t, tr, 1)[0]; s.Title != "Selected Song" {
		t.Errorf("got %+v", s)
	}
}

// The daemon can start in the middle of a Basic Mode song.
func TestStageTrackingDropsSongWithBasicResult(t *testing.T) {
	tr := NewAnnotationTracker("")
	feed(tr, 0, 60, ScreenStage)
	feed(tr, 64, 80, ScreenBasicResult)
	feed(tr, 81, 120, ScreenUnknown)
	wantSongs(t, tr, 0)
	wantBasicSpans(t, tr, [2]int{0, 80})
}

// wantBasicSpans checks the Basic Mode spans, whose ends may be up to basicSpanInterval early.
func wantBasicSpans(t *testing.T, tr *AnnotationTracker, want ...[2]int) {
	t.Helper()
	var got []cloudstore.DVRAnnotation
	for _, sp := range tr.Snapshot() {
		if sp.BasicMode {
			got = append(got, sp)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("got Basic Mode spans %+v, want %v", got, want)
	}
	for i, sp := range got {
		end := at(want[i][1])
		if !sp.StartTime.Equal(at(want[i][0])) || sp.EndTime.After(end) || end.Sub(sp.EndTime) >= basicSpanInterval ||
			sp.Side != 0 || len(sp.RawTags) != 0 {
			t.Errorf("got Basic Mode span %+v, want %v", sp, want[i])
		}
	}
}

func TestBasicModeSpanLeavesOutIdleTime(t *testing.T) {
	tr := NewAnnotationTracker("")
	feed(tr, 0, 20, ScreenBasicSelect)
	feed(tr, 26, 120, ScreenStage)
	feed(tr, 123, 140, ScreenBasicResult)
	feed(tr, 141, 199, ScreenUnknown)
	// The idle cab's demo shows STAGE first.
	feed(tr, 200, 203, ScreenStage)
	feed(tr, 204, 260, ScreenDemo)
	feed(tr, 261, 299, ScreenUnknown)
	wantBasicSpans(t, tr, [2]int{0, 140})
	feed(tr, 300, 320, ScreenBasicSelect)
	wantBasicSpans(t, tr, [2]int{0, 140}, [2]int{300, 320})
}

func TestBasicModeSplitsPlayerSpan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "annotations.json")
	tr := NewAnnotationTracker(path)
	feedSelect(tr, 0, 30)
	feed(tr, 60, 90, ScreenBasicSelect)
	feedSelect(tr, 100, 120)
	feed(tr, 130, 150, ScreenBasicSelect)

	tr = NewAnnotationTracker(path)
	wantBasicSpans(t, tr, [2]int{60, 90}, [2]int{130, 150})
	if spans := tr.Snapshot(); len(spans) != 4 || !spans[0].EndTime.Equal(at(30)) || !spans[2].StartTime.Equal(at(120)) {
		t.Fatalf("got spans %+v", spans)
	}
}

func TestStageTrackingKeepsSongWhenNamesFadeIn(t *testing.T) {
	tr := NewAnnotationTracker("")
	feed(tr, 0, 1, ScreenBasicSelect)
	feedSelect(tr, 2, 30)
	feed(tr, 31, 31, ScreenBasicSelect)
	feed(tr, 40, 160, ScreenStage)
	feed(tr, 164, 165, ScreenBasicResult)
	feed(tr, 166, 180, ScreenResult)
	wantRange(t, wantSongs(t, tr, 1)[0], at(40).Add(-songLeadIn), at(180).Add(songTail), cloudstore.SongOutcomeFinished)
}

func TestStageTrackingKeepsRealSongBeforeBasicMode(t *testing.T) {
	tr := NewAnnotationTracker("")
	feedSelect(tr, 0, 30)
	feed(tr, 40, 100, ScreenStage)
	feed(tr, 115, 125, ScreenBasicSelect)
	wantRange(t, wantSongs(t, tr, 1)[0], at(40).Add(-songLeadIn), at(100), cloudstore.SongOutcomeEndedEarly)
}

func TestBasicModeTimesOut(t *testing.T) {
	tr := NewAnnotationTracker("")
	feed(tr, 0, 10, ScreenBasicSelect)
	feed(tr, 700, 800, ScreenStage)
	feed(tr, 803, 806, ScreenFail)
	wantSongs(t, tr, 1)
}

func TestStageLayoutDropsWrongChart(t *testing.T) {
	for doubles, want := range map[bool]string{false: "S21", true: ""} {
		tr := NewAnnotationTracker("")
		feedSelect(tr, 0, 30)
		for s := 40; s <= 70; s++ {
			tr.RecordScreen(at(s), ScreenStage)
			tr.RecordStageLayout(doubles)
		}
		feed(tr, 71, 80, ScreenFail)
		if p := wantSongs(t, tr, 1)[0].Players; len(p) != 1 || p[0].RawTag != "ALICE#1234" || p[0].Chart != want {
			t.Errorf("doubles = %v: got %+v, want chart %q", doubles, p, want)
		}
	}
}

func TestOnlyChartOnSongSelect(t *testing.T) {
	tr := NewAnnotationTracker("")
	feed(tr, 0, 30, ScreenSongSelect)
	tr.RecordFrame(at(30), DetectionResult{Tags: []string{"ALICE#1234"}, P1Tag: "ALICE#1234"})
	tr.RecordSelection(at(30), DetectedSongResult{Title: "Full Moon", OnlyChart: "D14"})
	feed(tr, 40, 70, ScreenStage)
	feed(tr, 71, 80, ScreenFail)
	if p := wantSongs(t, tr, 1)[0].Players; len(p) != 1 || p[0].Side != 1 || p[0].Chart != "D14" {
		t.Errorf("got %+v", p)
	}
}

func TestPlayResultCorrectsCharts(t *testing.T) {
	for name, tc := range map[string]struct {
		charts  []string
		sec     int
		changed bool
		want    [2]string
	}{
		"corrects the failed song":  {[]string{"S21", "D14"}, 285, true, [2]string{"S21", "D14"}},
		"last song only":            {[]string{"D14"}, 285, true, [2]string{"S21", "D14"}},
		"already right":             {[]string{"S21", "S21"}, 285, false, [2]string{"S21", "S21"}},
		"other songs were played":   {[]string{"S18", "D14"}, 285, false, [2]string{"S21", "S21"}},
		"more songs than were seen": {[]string{"S3", "S21", "D14"}, 285, false, [2]string{"S21", "S21"}},
		"too late":                  {[]string{"S21", "D14"}, 400, false, [2]string{"S21", "S21"}},
	} {
		t.Run(name, func(t *testing.T) {
			tr := NewAnnotationTracker("")
			feedSelect(tr, 0, 30)
			feed(tr, 40, 100, ScreenStage)
			feed(tr, 103, 110, ScreenResult)
			tr.RecordFrame(at(110), resultFrame)
			feedSelect(tr, 120, 150)
			feed(tr, 160, 270, ScreenStage)
			feed(tr, 273, 280, ScreenFail)
			if got := tr.RecordPlayResult(at(tc.sec), [2][]string{tc.charts, nil}); got != tc.changed {
				t.Errorf("changed = %v", got)
			}
			songs := wantSongs(t, tr, 2)
			if got := [2]string{songs[0].Players[0].Chart, songs[1].Players[0].Chart}; got != tc.want {
				t.Errorf("charts = %v, want %v", got, tc.want)
			}
		})
	}
}
