package gamedetect

import (
	"image"
	"image/color"
	"image/draw"
	"testing"
)

// The Pumbility crops are real pixels with the digits rearranged into made-up numbers.
func TestScoreGainOnRealResults(t *testing.T) {
	for file, want := range map[string][2]int{
		"results_pass_fail.jpg": {3471, 0},
		"results_pass_pass.jpg": {8944, 950486},
		"results_doubles.jpg":   {0, 921561},
		"results_coop.jpg":      {964552, 0},
	} {
		sides := piuPhoenix2Detector{}.ReadResult(loadImage(t, "testdata/"+file))
		if got := [2]int{sides[0].ScoreGain, sides[1].ScoreGain}; got != want {
			t.Errorf("%s: got %v, want %v", file, got, want)
		}
	}
}

func TestScoreGainNeedsThePlus(t *testing.T) {
	frame := loadImage(t, "testdata/results_pass_fail.jpg")
	// Blank everything left of "3,471".
	draw.Draw(frame, image.Rect(440, 484, 492, 512), image.Black, image.Point{}, draw.Src)
	if got := readScoreGain(frame, 0); got != 0 {
		t.Errorf("got %d", got)
	}
}

func TestReadPumbility(t *testing.T) {
	// with returns a frame that shows the crop, moved right by dx.
	with := func(file string, side, dx int) *image.RGBA {
		frame := image.NewRGBA(image.Rect(0, 0, 1920, 1080))
		draw.Draw(frame, frame.Bounds(), image.Black, image.Point{}, draw.Src)
		crop := loadImage(t, "testdata/"+file)
		at := pumbilities[side].area.Min
		draw.Draw(frame, crop.Bounds().Add(at).Add(image.Pt(dx, 0)), crop, image.Point{}, draw.Src)
		return frame
	}
	for _, tc := range []struct {
		file       string
		side, want int
	}{
		{"pumbility_1096006.png", 0, 1096006},
		{"pumbility_1231565.png", 1, 1231565},
		{"pumbility_1297624.png", 1, 1297624},
		{"pumbility_1297942.png", 1, 1297942},
	} {
		frame := with(tc.file, tc.side, 0)
		if got := readPumbility(frame, tc.side); got != tc.want {
			t.Errorf("%s: got %d", tc.file, got)
		}
		if got := readPumbility(frame, 1-tc.side); got != -1 {
			t.Errorf("%s: got %d on the empty side", tc.file, got)
		}
		half := image.NewRGBA(image.Rect(0, 0, 960, 540))
		for y := range 540 {
			for x := range 960 {
				half.Set(x, y, frame.At(2*x, 2*y))
			}
		}
		if got := readPumbility(half, tc.side); got != tc.want && got != -1 {
			t.Errorf("%s: misread as %d at half size", tc.file, got)
		}
	}

	// Cover one digit. The rest of the number must not pass for a smaller rating.
	frame := with("pumbility_1297624.png", 1, 0)
	area := pumbilities[1].area
	for y := area.Min.Y; y < area.Max.Y; y++ {
		for x := area.Min.X + 42; x < area.Min.X+50; x++ {
			frame.Set(x, y, color.RGBA{uint8(40 * (y % 7)), uint8(40 * (x % 7)), 0, 255})
		}
	}
	if got := readPumbility(frame, 1); got != -1 {
		t.Errorf("got %d with a covered digit", got)
	}
}
