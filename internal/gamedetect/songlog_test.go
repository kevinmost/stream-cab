package gamedetect

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/kevinmost/stream-cab/internal/events"
)

// logged runs fn on a tracker and returns what it logged.
func logged(t *testing.T, fn func(tr *AnnotationTracker)) []events.Event {
	t.Helper()
	var got []events.Event
	rec := events.NewRecorder(events.Options{Source: events.SourceCab, Write: func(evs []events.Event) error {
		got = append(got, evs...)
		return nil
	}})
	tr := NewAnnotationTracker("")
	tr.Events = rec
	fn(tr)
	rec.Close()
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"ALICE", "alice", "1234", "987654", "333792"} {
		if strings.Contains(string(raw), private) {
			t.Fatalf("%q is in the log: %s", private, raw)
		}
	}
	return got
}

func kindsOf(evs []events.Event) []string {
	var out []string
	for _, ev := range evs {
		out = append(out, ev.Kind)
	}
	return out
}

func TestSongLog(t *testing.T) {
	evs := logged(t, func(tr *AnnotationTracker) {
		feedSelect(tr, 0, 30)
		feed(tr, 40, 70, ScreenStage)
		feed(tr, 73, 80, ScreenResult)
		for _, sec := range []int{76, 78, 80} { // The second and third reads say nothing new.
			tr.RecordFrame(at(sec), DetectionResult{IsStageResult: true, Song: &DetectedSongResult{
				Title: "Selected Song", Players: []DetectedSongPlayer{{RawTag: "ALICE#1234", Side: 1, Chart: "S21", Score: 987654}},
			}})
		}
	})
	if got, want := kindsOf(evs), []string{events.SongStarted, events.SongEnded, events.ResultRead}; !slices.Equal(got, want) {
		t.Fatalf("logged %v, want %v", got, want)
	}
	if f := evs[0].Fields; f["song"] != "Selected Song" || f["p1_chart"] != "S21" || f["p1_tagged"] != true || f["p1_scored"] != false {
		t.Fatalf("started: %v", f)
	}
	if f := evs[1].Fields; f["outcome"] != "result_screen" || f["stage_first"] == nil || f["start_guessed"] != nil {
		t.Fatalf("ended: %v", f)
	}
	if f := evs[2].Fields; f["p1_scored"] != true || f["result_at"] == nil {
		t.Fatalf("result: %v", f)
	}
}

func TestSongLogSaysWhetherPlatesWereRead(t *testing.T) {
	evs := logged(t, func(tr *AnnotationTracker) {
		feed(tr, 0, 30, ScreenStage)
		feed(tr, 34, 50, ScreenResult)
		result := func(sec, score int, p1 PlateReading) {
			tr.RecordFrame(at(sec), DetectionResult{
				IsStageResult: true,
				Plates:        [2]PlateReading{p1, {State: "not_seen", Match: 0.104}},
				Song: &DetectedSongResult{Title: "Song", Players: []DetectedSongPlayer{
					{RawTag: "ALICE#1234", Side: 1, Chart: "D22", Score: score, HasPlate: p1.State != "not_seen"},
					{Side: 2, Chart: "S18", Score: score},
				}},
			})
		}
		result(35, 0, PlateReading{State: "not_seen"}) // Too early to say anything.
		result(38, 987654, PlateReading{State: "not_seen", Match: 0.2})
		result(41, 987654, PlateReading{State: "misread", Match: 0.93})
		result(44, 987654, PlateReading{State: "misread", Match: 0.91}) // Says nothing new.
	})
	var got []string
	for _, ev := range evs {
		if ev.Kind == events.PlateChecked {
			got = append(got, fmt.Sprint(ev.Fields["side"], " ", ev.Fields["chart"], " ", ev.Fields["plate"], " ", ev.Fields["plate_match"], " ", ev.Fields["song_start"] != nil))
		}
	}
	if want := []string{"P1 D22 not_seen 20 true", "P2 S18 not_seen 10 true", "P1 D22 misread 93 true"}; !slices.Equal(got, want) {
		t.Fatalf("logged %q, want %q", got, want)
	}
}

func TestSongLogExplainsMissingSongs(t *testing.T) {
	for reason, fn := range map[string]func(tr *AnnotationTracker){
		"demo_play": func(tr *AnnotationTracker) {
			feed(tr, 40, 50, ScreenStage)
			feed(tr, 51, 52, ScreenDemo)
		},
		"barely_played": func(tr *AnnotationTracker) {
			feed(tr, 40, 50, ScreenStage)
			feed(tr, 51, 90, ScreenUnknown)
		},
		"basic_mode": func(tr *AnnotationTracker) {
			feed(tr, 40, 70, ScreenStage)
			feed(tr, 71, 80, ScreenBasicResult)
		},
	} {
		t.Run(reason, func(t *testing.T) {
			evs := logged(t, fn)
			if len(evs) != 2 || evs[1].Kind != events.SongDropped || evs[1].Fields["reason"] != reason {
				t.Fatalf("logged %+v", evs)
			}
		})
	}
}

// Text recognition can read a name where the title should be.
func TestSongLogLeavesOutTitleThatIsAName(t *testing.T) {
	for _, title := range []string{"ALICE", "alice #1234", "Alice A."} {
		evs := logged(t, func(tr *AnnotationTracker) {
			feedSelect(tr, 0, 30)
			tr.RecordSelection(at(30), DetectedSongResult{Title: title})
			feed(tr, 40, 70, ScreenStage)
			feed(tr, 71, 80, ScreenFail)
		})
		if len(evs) != 2 || evs[1].Fields["song"] != nil || evs[1].Fields["titled"] != true {
			t.Fatalf("title %q: logged %+v", title, evs)
		}
	}
}
