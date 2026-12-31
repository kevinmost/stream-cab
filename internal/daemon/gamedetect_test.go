package daemon

import (
	"context"
	"image"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/gamedetect"
	"github.com/kevinmost/stream-cab/internal/obs"
)

// frameOBS serves frame files as OBS screenshots.
type frameOBS struct {
	*fakeOBS
	path          string
	width, height int
}

func (f *frameOBS) GetSourceScreenshot(_ context.Context, _ string, width, height int) ([]byte, error) {
	f.width, f.height = width, height
	return os.ReadFile(f.path)
}

type titleOCR struct{}

func (titleOCR) RecognizeBatch(_ context.Context, images map[string]image.Image) (map[string]string, error) {
	out := map[string]string{}
	if images["title"] != nil {
		out["title"] = "Gargoyle - FULL SONG -"
	}
	if images["p1_tag"] != nil {
		out["p1_tag"] = "ALICE #1234"
	}
	return out, nil
}

func TestGameDetectionLoopRecordsFailedSong(t *testing.T) {
	for _, failScreen := range []string{"fail_dance", "fail_best"} {
		t.Run(failScreen, func(t *testing.T) {
			cab := &frameOBS{fakeOBS: newFakeOBS(obs.Status{Connected: true, RecordingActive: true})}
			d := New(Config{OCREngine: titleOCR{}}, cab, nil, nil)
			d.gameType, d.obsCaptureSource = gamedetect.GamePIUPhoenix2, "Game"

			base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
			show := func(file string, from, to int) {
				cab.path = filepath.Join("..", "gamedetect", "testdata", file)
				for s := from; s <= to; s++ {
					d.sampleGameDetection(context.Background(), base.Add(time.Duration(s)*time.Second), false)
					d.gameReads.Wait()
				}
			}
			show("select_1p.jpg", 18, 20)
			show("select_ready.jpg", 21, 22)
			show("screens/unknown_loading.jpg", 23, 26)
			show("screens/stage_single.jpg", 27, 90)
			if cab.width != gamedetect.ScreenCaptureWidth || cab.height != gamedetect.ScreenCaptureHeight {
				t.Errorf("gameplay capture was %dx%d", cab.width, cab.height)
			}
			show("screens/"+failScreen+".jpg", 91, 95)
			show("screens/unknown_game_over.jpg", 96, 100)

			songs := d.annotations.SnapshotSongs()
			if len(songs) != 1 {
				t.Fatalf("got songs %+v", songs)
			}
			s := songs[0]
			if s.Outcome != cloudstore.SongOutcomeFailed || s.Title != "Gargoyle - FULL SONG -" ||
				!s.StartTime.Equal(base.Add(17*time.Second)) || !s.EndTime.Equal(base.Add(100*time.Second)) {
				t.Errorf("unexpected song: %+v", s)
			}
			if len(s.Players) != 1 || s.Players[0].RawTag != "ALICE#1234" || s.Players[0].Chart != "S21" {
				t.Errorf("unexpected players: %+v", s.Players)
			}
		})
	}
}

func TestGameDetectionLoopWithDemoAndBasicMode(t *testing.T) {
	for name, screens := range map[string][]string{
		"demo":       {"demo_play"},
		"basic mode": {"basic_select_browse", "basic_select_chart", "unknown_loading", "stage_versus", "basic_result", "play_result"},
	} {
		t.Run(name, func(t *testing.T) {
			cab := &frameOBS{fakeOBS: newFakeOBS(obs.Status{Connected: true, RecordingActive: true})}
			// titleOCR finds a tag in every frame it is given, so any OCR would add a span.
			d := New(Config{OCREngine: titleOCR{}}, cab, nil, nil)
			d.gameType, d.obsCaptureSource = gamedetect.GamePIUPhoenix2, "Game"
			now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
			for _, screen := range screens {
				cab.path = filepath.Join("..", "gamedetect", "testdata", "screens", screen+".jpg")
				for range 60 {
					now = now.Add(time.Second)
					d.sampleGameDetection(context.Background(), now, false)
					d.gameReads.Wait()
				}
			}
			songs, spans := d.annotations.SnapshotSongs(), d.annotations.Snapshot()
			if name == "basic mode" {
				// Only the time it was played is recorded.
				if len(spans) != 1 || !spans[0].BasicMode || len(spans[0].RawTags) != 0 || spans[0].EndTime.Sub(spans[0].StartTime) < 290*time.Second {
					t.Errorf("got spans %+v", spans)
				}
				spans = nil
			}
			if len(songs) != 0 || len(spans) != 0 {
				t.Errorf("got songs %+v, spans %+v", songs, spans)
			}
		})
	}
}

type countingOCR struct {
	calls int
}

func (c *countingOCR) RecognizeBatch(_ context.Context, _ map[string]image.Image) (map[string]string, error) {
	c.calls++
	return map[string]string{}, nil
}

func TestGameDetectionSkipsOCRAndFullCaptureOnUnknownScreen(t *testing.T) {
	cab := &frameOBS{fakeOBS: newFakeOBS(obs.Status{Connected: true, RecordingActive: true})}
	ocr := &countingOCR{}
	d := New(Config{OCREngine: ocr}, cab, nil, nil)
	d.gameType, d.obsCaptureSource = gamedetect.GamePIUPhoenix2, "Game"

	base := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	for _, file := range []string{"screens/unknown_game_over.jpg", "screens/unknown_loading.jpg"} {
		cab.path = filepath.Join("..", "gamedetect", "testdata", file)
		for s := range 15 {
			d.sampleGameDetection(context.Background(), base.Add(time.Duration(s)*time.Second), false)
			d.gameReads.Wait()
			if cab.width != gamedetect.ScreenCaptureWidth || cab.height != gamedetect.ScreenCaptureHeight {
				t.Fatalf("%s tick %d captured %dx%d, want %dx%d", file, s, cab.width, cab.height, gamedetect.ScreenCaptureWidth, gamedetect.ScreenCaptureHeight)
			}
		}
		base = base.Add(30 * time.Second)
	}
	if ocr.calls != 0 {
		t.Fatalf("expected 0 OCR calls on unknown screens, got %d", ocr.calls)
	}
}
