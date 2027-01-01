package daemon

import (
	"context"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/events"
	"github.com/kevinmost/stream-cab/internal/gamedetect"
	"github.com/kevinmost/stream-cab/internal/obs"
)

// resultOCR reads the two tags and P1's plate of results_pass_fail.jpg.
type resultOCR struct{}

func (resultOCR) RecognizeBatch(_ context.Context, images map[string]image.Image) (map[string]string, error) {
	texts := map[string]string{"p1_tag": "ALICE #1234", "p2_tag": "BOB #2222", "title": "Gargoyle - FULL SONG -", "p1_plate": "ROUGH"}
	out := map[string]string{}
	for key := range images {
		out[key] = texts[key]
	}
	return out, nil
}

// editedResults writes a copy of the results frame after edit has changed it.
func editedResults(t *testing.T, src string, edit func(frame draw.Image)) string {
	t.Helper()
	img := decodeFile(t, src)
	frame := image.NewRGBA(img.Bounds())
	draw.Draw(frame, frame.Bounds(), img, image.Point{}, draw.Src)
	edit(frame)
	path := filepath.Join(t.TempDir(), "edited.png")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if err := png.Encode(out, frame); err != nil {
		t.Fatal(err)
	}
	return path
}

func decodeFile(t *testing.T, path string) image.Image {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// hideMillions blanks the first digits of the scores, which are the last to be revealed.
func hideMillions(frame draw.Image) {
	for _, slot := range []image.Rectangle{image.Rect(180, 415, 230, 478), image.Rect(1380, 415, 1430, 478)} {
		draw.Draw(frame, slot, image.Black, image.Point{}, draw.Src)
	}
}

// resultsCab samples what show puts on the screen for so many milliseconds.
func resultsCab(t *testing.T, rec *events.Recorder) (d *Daemon, show func(path string, forMS int)) {
	t.Helper()
	cab := &frameOBS{fakeOBS: newFakeOBS(obs.Status{Connected: true, RecordingActive: true})}
	d = New(Config{OCREngine: resultOCR{}, Events: rec}, cab, nil, nil)
	d.gameType, d.obsCaptureSource = gamedetect.GamePIUPhoenix2, "Game"
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	ms := 0
	return d, func(path string, forMS int) {
		cab.path = path
		for end := ms + forMS; ms < end; ms += int(gameResultInterval / time.Millisecond) {
			d.sampleGameScreen(context.Background(), base.Add(time.Duration(ms)*time.Millisecond))
			d.gameReads.Wait()
		}
	}
}

// A player can leave the results screen about half a second after the scores settle.
func TestGameDetectionReadsResultLeftQuickly(t *testing.T) {
	testdata := filepath.Join("..", "gamedetect", "testdata")
	results := filepath.Join(testdata, "results_pass_fail.jpg")
	unsettled := editedResults(t, results, hideMillions)

	d, show := resultsCab(t, nil)
	show(filepath.Join(testdata, "screens", "stage_single.jpg"), 60_000)
	show(filepath.Join(testdata, "screens", "unknown_loading.jpg"), 3_000)
	show(unsettled, 1_500)
	show(results, 500)
	show(filepath.Join(testdata, "screens", "unknown_loading.jpg"), 2_000)

	songs := d.annotations.SnapshotSongs()
	if len(songs) != 1 || len(songs[0].Players) != 2 {
		t.Fatalf("got songs %+v", songs)
	}
	p := songs[0].Players
	if p[0].Score != 946612 || p[0].Plate != "ROUGH" || p[1].Score != 333792 {
		t.Errorf("unexpected players: %+v", p)
	}
}

func TestGameDetectionFindsUpscoreAndPumbility(t *testing.T) {
	testdata := filepath.Join("..", "gamedetect", "testdata")
	results := filepath.Join(testdata, "results_pass_fail.jpg")
	// P2's Pumbility goes from 12976.24 to 12979.42.
	withPumbility := func(crop string, more func(draw.Image)) string {
		img := decodeFile(t, filepath.Join(testdata, crop))
		return editedResults(t, results, func(frame draw.Image) {
			draw.Draw(frame, img.Bounds().Add(image.Pt(1612, 6)), img, image.Point{}, draw.Src)
			more(frame)
		})
	}
	none := func(draw.Image) {}
	counting := withPumbility("pumbility_1297624.png", hideMillions)
	before := withPumbility("pumbility_1297624.png", none)
	after := withPumbility("pumbility_1297942.png", none)

	for name, tc := range map[string]struct {
		last string
		up   bool
		want string
	}{
		"up":   {after, true, "P2 upscore=false pumbility=up"},
		"same": {before, false, "P2 upscore=false pumbility=same"},
	} {
		t.Run(name, func(t *testing.T) {
			var logged []string
			rec := events.NewRecorder(events.Options{Source: events.SourceCab, Write: func(evs []events.Event) error {
				for _, ev := range evs {
					if ev.Kind == events.GainsChecked && ev.Fields["side"] == "P2" {
						logged = append(logged, fmt.Sprintf("P2 upscore=%v pumbility=%v", ev.Fields["upscore"], ev.Fields["pumbility"]))
					}
				}
				return nil
			}})
			d, show := resultsCab(t, rec)
			show(filepath.Join(testdata, "screens", "stage_single.jpg"), 60_000)
			show(filepath.Join(testdata, "screens", "unknown_loading.jpg"), 3_000)
			show(counting, 1_500)
			show(before, 1_000)
			show(tc.last, 1_000)
			show(filepath.Join(testdata, "screens", "unknown_loading.jpg"), 2_000)
			rec.Close()

			songs := d.annotations.SnapshotSongs()
			if len(songs) != 1 || len(songs[0].Players) != 2 {
				t.Fatalf("got songs %+v", songs)
			}
			p := songs[0].Players
			if !p[0].Upscore || p[1].Upscore {
				t.Errorf("upscores = %v, %v, want only P1's", p[0].Upscore, p[1].Upscore)
			}
			if p[0].PumbilityUp || p[1].PumbilityUp != tc.up {
				t.Errorf("Pumbility up = %v, %v, want P2 %v", p[0].PumbilityUp, p[1].PumbilityUp, tc.up)
			}
			if !slices.Equal(logged, []string{tc.want}) {
				t.Errorf("logged %q, want %q", logged, tc.want)
			}
		})
	}
}

func TestPumbilityWatch(t *testing.T) {
	for name, tc := range map[string]struct {
		values []int
		want   string
	}{
		"nothing":               {nil, "not_read"},
		"never readable":        {[]int{-1, -1, -1}, "not_read"},
		"read once":             {[]int{1802428, -1}, "not_read"},
		"steady":                {[]int{1802428, 1802428, 1802428}, "same"},
		"up":                    {[]int{1802428, 1802428, 1803000, 1803000}, "up"},
		"up with gaps":          {[]int{1802428, -1, 1802428, 1803000, -1, 1803000}, "up"},
		"counts up":             {[]int{1802428, 1802428, 1802500, 1802700, 1803000}, "up"},
		"up by a hundredth":     {[]int{1802428, 1802428, 1802429, 1802429}, "up"},
		"one misread":           {[]int{1802428, 1802428, 1802488, 1802428, 1802428}, "same"},
		"misread at first":      {[]int{1802408, 1802428, 1802428, 1802428}, "same"},
		"misread first digit":   {[]int{1802428, 1802428, 7802428, 7802428}, "same"},
		"down":                  {[]int{1802428, 1802428, 1802000, 1802000}, "same"},
		"a rating from zero":    {[]int{0, 0, 15000, 15000}, "up"},
		"misread after it rose": {[]int{1802428, 1802428, 1803000, 1803000, 1801000, 1803000}, "up"},
	} {
		var w pumbilityWatch
		for _, v := range tc.values {
			w.add(v)
		}
		if got := w.state(); got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
	}
}
