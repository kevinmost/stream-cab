package daemon

import (
	"context"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
	"time"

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

// unsettledResults writes a copy of the results frame without the millions digits of the
// scores, which are the last to be revealed.
func unsettledResults(t *testing.T, src string) string {
	t.Helper()
	f, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, err := jpeg.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	frame := image.NewRGBA(img.Bounds())
	draw.Draw(frame, frame.Bounds(), img, image.Point{}, draw.Src)
	black := image.NewUniform(color.Black)
	for _, slot := range []image.Rectangle{image.Rect(180, 415, 230, 478), image.Rect(1380, 415, 1430, 478)} {
		draw.Draw(frame, slot, black, image.Point{}, draw.Src)
	}
	path := filepath.Join(t.TempDir(), "unsettled.jpg")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if err := jpeg.Encode(out, frame, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return path
}

// A player can leave the results screen about half a second after the scores settle.
func TestGameDetectionReadsResultLeftQuickly(t *testing.T) {
	testdata := filepath.Join("..", "gamedetect", "testdata")
	results := filepath.Join(testdata, "results_pass_fail.jpg")
	unsettled := unsettledResults(t, results)

	cab := &frameOBS{fakeOBS: newFakeOBS(obs.Status{Connected: true, RecordingActive: true})}
	d := New(Config{OCREngine: resultOCR{}}, cab, nil, nil)
	d.gameType, d.obsCaptureSource = gamedetect.GamePIUPhoenix2, "Game"

	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	ms := 0
	show := func(path string, forMS int) {
		cab.path = path
		for end := ms + forMS; ms < end; ms += int(gameResultInterval / time.Millisecond) {
			d.sampleGameScreen(context.Background(), base.Add(time.Duration(ms)*time.Millisecond))
			d.gameReads.Wait()
		}
	}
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
