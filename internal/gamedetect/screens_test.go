package gamedetect

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/jpeg"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func loadImage(t *testing.T, path string) *image.RGBA {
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
	out := image.NewRGBA(image.Rect(0, 0, img.Bounds().Dx(), img.Bounds().Dy()))
	draw.Draw(out, out.Bounds(), img, img.Bounds().Min, draw.Src)
	return out
}

// Files are real frames named after the screen they show. Players' headers are replaced with a
// gray banner and a blank white name plate.
func TestScreenOnRealFrames(t *testing.T) {
	paths, _ := filepath.Glob("testdata/screens/*.jpg")
	if len(paths) == 0 {
		t.Fatal("no test frames")
	}
	for _, p := range paths {
		name := strings.TrimSuffix(filepath.Base(p), ".jpg")
		want := ScreenUnknown
		for _, s := range []Screen{ScreenSongSelect, ScreenStage, ScreenFail, ScreenResult, ScreenDemo, ScreenPlayResult, ScreenBasicSelect, ScreenBasicResult} {
			if strings.HasPrefix(name, string(s)) {
				want = s
			}
		}
		if got := (piuPhoenix2Detector{}).Screen(loadImage(t, p)); got != want {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
}

// The text in the middle shows FREE PLAY or credits, and arrows can cover one side's words.
func TestScreenDemoNeedsOnlyOneDemoPlay(t *testing.T) {
	for name, hidden := range map[string][]image.Rectangle{
		"no FREE PLAY":  {image.Rect(240, 335, 400, 360)},
		"left covered":  {image.Rect(90, 335, 400, 360)},
		"right covered": {image.Rect(240, 335, 550, 360)},
	} {
		img := loadImage(t, "testdata/screens/demo_play.jpg")
		for _, r := range hidden {
			draw.Draw(img, r, image.Black, image.Point{}, draw.Src)
		}
		if got := (piuPhoenix2Detector{}).Screen(img); got != ScreenDemo {
			t.Errorf("%s: got %q", name, got)
		}
	}
	// Without DEMO PLAY the same frame is a normal song.
	img := loadImage(t, "testdata/screens/demo_play.jpg")
	draw.Draw(img, image.Rect(90, 335, 230, 360), image.Black, image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(410, 335, 550, 360), image.Black, image.Point{}, draw.Src)
	if got := (piuPhoenix2Detector{}).Screen(img); got != ScreenStage {
		t.Errorf("no DEMO PLAY: got %q", got)
	}
}

// No recorded frame has a red stage number, so it is simulated.
func TestScreenStageRedNumber(t *testing.T) {
	img := loadImage(t, "testdata/screens/stage_single.jpg")
	for y := 9; y < 28; y++ {
		for x := 300; x < 340; x++ {
			c := img.RGBAAt(x, y)
			img.SetRGBA(x, y, color.RGBA{max(c.R, c.G), c.B / 4, c.B / 4, 255})
		}
	}
	if got := (piuPhoenix2Detector{}).Screen(img); got != ScreenStage {
		t.Errorf("got %q", got)
	}
}

func TestReadSongSelectOnRealFrames(t *testing.T) {
	for _, tc := range []struct {
		file      string
		wantTitle bool
		charts    map[int]string
	}{
		{"select_1p.jpg", true, map[int]string{1: "S21"}},
		// PRESS CENTER STEP covers part of the title.
		{"select_ready.jpg", false, map[int]string{1: "S21"}},
		{"select_2p.jpg", true, map[int]string{1: "S21", 2: "S23"}},
		{"select_doubles.jpg", true, map[int]string{2: "D22"}},
		{"select_coop.jpg", true, map[int]string{1: "CO-OP"}},
	} {
		view := piuPhoenix2Detector{}.ReadSongSelect(loadImage(t, "testdata/"+tc.file))
		if (view.TitleImage != nil) != tc.wantTitle {
			t.Errorf("%s: title readable = %v, want %v", tc.file, view.TitleImage != nil, tc.wantTitle)
		}
		if len(view.Players) != len(tc.charts) {
			t.Errorf("%s: players = %+v", tc.file, view.Players)
		}
		for _, p := range view.Players {
			if tc.charts[p.Side] != p.Chart {
				t.Errorf("%s: P%d chart = %q, want %q", tc.file, p.Side, p.Chart, tc.charts[p.Side])
			}
		}
	}
}

func TestReadSongSelectWhileBrowsing(t *testing.T) {
	for file, onlyChart := range map[string]string{
		"select_browse_double_zone.jpg":  "D14",
		"screens/song_select_browse.jpg": "",
	} {
		view := piuPhoenix2Detector{}.ReadSongSelect(loadImage(t, "testdata/"+file))
		if !view.Browsing || view.OnlyChart != onlyChart || len(view.Players) != 0 {
			t.Errorf("%s: browsing = %v, only chart = %q, players = %+v", file, view.Browsing, view.OnlyChart, view.Players)
		}
	}
	for _, file := range []string{"select_1p", "select_2p", "select_doubles", "select_coop", "select_ready", "screens/song_select_channel"} {
		if (piuPhoenix2Detector{}).ReadSongSelect(loadImage(t, "testdata/"+file+".jpg")).Browsing {
			t.Errorf("%s: browsing", file)
		}
	}
}

func TestReadPlayResult(t *testing.T) {
	img := loadImage(t, "testdata/play_result_3.jpg")
	if got := (piuPhoenix2Detector{}).Screen(img); got != ScreenPlayResult {
		t.Errorf("screen = %q", got)
	}
	got := piuPhoenix2Detector{}.ReadPlayResult(img)
	if !slices.Equal(got[0], []string{"S19", "S15", "D18"}) || len(got[1]) != 0 {
		t.Errorf("got %q", got)
	}
	// An unreadable level in the middle must not shift the others.
	draw.Draw(img, image.Rect(470, 350, 545, 370), image.White, image.Point{}, draw.Src)
	if got := (piuPhoenix2Detector{}).ReadPlayResult(img); len(got[0]) != 0 {
		t.Errorf("got %q with an unreadable row", got)
	}
}

func TestIsDoubles(t *testing.T) {
	for file, want := range map[string]bool{
		"stage_single": false, "stage_versus": false, "stage_02": false, "stage_doubles": true, "stage_coop": true,
	} {
		if got := (piuPhoenix2Detector{}).IsDoubles(loadImage(t, "testdata/screens/"+file+".jpg")); got != want {
			t.Errorf("%s: got %v", file, got)
		}
	}
}

func TestPlatesOnRealResults(t *testing.T) {
	for file, want := range map[string][]DetectedSongPlayer{
		"results_pass_fail.jpg": {
			{Side: 1, Chart: "S21", Score: 946612, HasPlate: true, Plate: "ROUGH", Upscore: true},
			{Side: 2, Chart: "S21", Score: 333792},
		},
		"results_pass_pass.jpg": {
			{Side: 1, Chart: "S16", Score: 991026, HasPlate: true, Plate: "EXTREME", Upscore: true},
			{Side: 2, Chart: "S16", Score: 950486, HasPlate: true, Plate: "TALENTED", Upscore: true},
		},
		"results_doubles.jpg": {{RawTag: "BOB#2222", Side: 2, Chart: "D24", Score: 921561, HasPlate: true, Plate: "ROUGH", Upscore: true}},
		"results_coop.jpg":    {{RawTag: "ALICE#1111", Side: 1, Chart: "CO-OP", Score: 964552, HasPlate: true, Plate: "FAIR", Upscore: true}},
	} {
		texts := map[string]string{}
		for _, p := range want {
			texts[fmt.Sprintf("p%d_plate", p.Side)] = p.Plate
			texts[fmt.Sprintf("p%d_tag", p.Side)] = p.RawTag
		}
		res, err := piuPhoenix2Detector{}.Detect(context.Background(), loadImage(t, "testdata/"+file), mockOCR{texts: texts}, false)
		if err != nil || res.Song == nil || !slices.Equal(res.Song.Players, want) {
			t.Errorf("%s: got %+v (err %v), want %+v", file, res.Song, err, want)
		}
	}
}

func TestPlateReadingsOnRealResults(t *testing.T) {
	for text, want := range map[string]string{"TALENTED": "read", "TALFNTED": "read", "1A1 ~": "misread", " ": "blank"} {
		res, err := piuPhoenix2Detector{}.Detect(context.Background(), loadImage(t, "testdata/results_pass_fail.jpg"), mockOCR{texts: map[string]string{"p1_plate": text}}, false)
		if err != nil {
			t.Fatal(err)
		}
		if p := res.Plates[0]; p.State != want || p.Match < screenMatchMin {
			t.Errorf("%q: passed side = %+v, want %s", text, p, want)
		}
		if p := res.Plates[1]; p.State != "not_seen" || p.Match >= screenMatchMin {
			t.Errorf("%q: failed side = %+v", text, p)
		}
	}
}

func TestPlateInDarkColor(t *testing.T) {
	img := loadImage(t, "testdata/results_pass_pass.jpg")
	// Turn P1's yellow plate dark blue.
	for y := 780; y < 900; y++ {
		for x := 200; x < 520; x++ {
			c := img.RGBAAt(x, y)
			img.SetRGBA(x, y, color.RGBA{c.B / 2, c.B / 2, c.R, 255})
		}
	}
	if got := plateTemplates[0].matchContrast(img, plateContrastMin); got < screenMatchMin {
		t.Errorf("match = %.2f", got)
	}
}
