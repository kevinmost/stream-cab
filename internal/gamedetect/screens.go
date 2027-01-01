package gamedetect

import (
	"bytes"
	"embed"
	"image"
	_ "image/png"
	"math"
)

// Screens are recognized by matching fixed HUD artwork, which is cheap enough to run every
// second and works on a small capture.

//go:embed templates/*.png
var templateFS embed.FS

// Matching runs on a grid of this size, so templates are crops of a 640x360 frame.
const (
	screenGridW = 640
	screenGridH = 360
	// ScreenCaptureWidth and ScreenCaptureHeight are the smallest capture Screen needs.
	ScreenCaptureWidth  = screenGridW
	ScreenCaptureHeight = screenGridH

	screenMatchMin = 0.75
	// The Song Select arrow pulses, so it matches less closely.
	songSelectMatchMin = 0.48
	// A match must keep this share of the template's contrast, which rejects fades.
	screenContrastMin = 0.5
	// nameplateMin is the share of white in the area of a player's name when it is showing.
	// It is at least 0.6 on recorded frames, and 0 in Basic Mode.
	nameplateMin = 0.3
	// Plates come in many colors, some darker than the template.
	plateContrastMin = 0.15
)

// screenTemplate is a grayscale crop expected with its top left corner inside search.
type screenTemplate struct {
	w, h   int
	pix    []float64 // zero mean, unit length
	std    float64
	search image.Rectangle
	// gridW and gridH are the size the frame is scaled to before matching.
	gridW, gridH int
}

var (
	// The STAGE plate is at the top: in the center for singles, and beside the lifebar for
	// doubles. The number below it is left out because its color varies by player profile.
	stageTemplate = mustTemplate("stage", screenGridW, screenGridH, image.Rect(0, 0, screenGridW, 3))
	// The same plate where it is for doubles and co-op.
	doublesTemplate = mustTemplate("stage", screenGridW, screenGridH, image.Rect(0, 0, screenGridW/4, 3))
	// The words PLAY RESULT above the list of songs.
	playResultTemplate = mustTemplate("play_result", screenGridW, screenGridH, image.Rect(260, 38, 265, 43))
	// The words DEMO PLAY near the bottom of each side while the idle cab plays a song by itself.
	// The text between them is left out because it depends on the cab's credit settings.
	demoTemplates = [2]screenTemplate{
		mustTemplate("demo_play", screenGridW, screenGridH, image.Rect(91, 339, 94, 342)),
		mustTemplate("demo_play", screenGridW, screenGridH, image.Rect(411, 339, 414, 342)),
	}
	// The judgment labels down the center of Stage Result, from PERFECT to KCAL.
	resultTemplate = mustTemplate("result", screenGridW, screenGridH, image.Rect(290, 148, 293, 151))
	// The blue SHIFT arrow in the bottom left corner of Song Select.
	songSelectTemplate = mustTemplate("song_select", screenGridW, screenGridH, image.Rect(1, 308, 4, 311))
	// The word GAME, which every plate on Stage Result ends with, for P1 and P2.
	plateTemplates = [2]screenTemplate{
		mustTemplate("plate_game", screenGridW, screenGridH, image.Rect(91, 279, 96, 284)),
		mustTemplate("plate_game", screenGridW, screenGridH, image.Rect(490, 279, 497, 284)),
	}
	// Where the white box with P1's or P2's name is on Song Select and Stage Result.
	nameplateAreas = [2]image.Rectangle{image.Rect(140, 19, 226, 27), image.Rect(416, 19, 502, 27)}
	// Whole fail screens, taken from the part of the animation that holds still.
	failTemplates = []screenTemplate{
		mustTemplate("fail_dance", 64, 36, image.Rect(0, 0, 1, 1)),
		mustTemplate("fail_best", 64, 36, image.Rect(0, 0, 1, 1)),
	}
)

func mustTemplate(name string, gridW, gridH int, search image.Rectangle) screenTemplate {
	return newTemplate(mustTemplateImage(name), gridW, gridH, search)
}

func mustTemplateImage(name string) image.Image {
	raw, err := templateFS.ReadFile("templates/" + name + ".png")
	if err != nil {
		panic(err)
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		panic(err)
	}
	return img
}

func newTemplate(img image.Image, gridW, gridH int, search image.Rectangle) screenTemplate {
	b := img.Bounds()
	t := screenTemplate{w: b.Dx(), h: b.Dy(), search: search, gridW: gridW, gridH: gridH}
	t.pix = sampleLuma(img, b.Dx(), b.Dy(), image.Rect(0, 0, b.Dx(), b.Dy()))
	mean := 0.0
	for _, v := range t.pix {
		mean += v
	}
	mean /= float64(len(t.pix))
	norm := 0.0
	for i := range t.pix {
		t.pix[i] -= mean
		norm += t.pix[i] * t.pix[i]
	}
	norm = math.Sqrt(norm)
	t.std = norm / math.Sqrt(float64(len(t.pix)))
	for i := range t.pix {
		t.pix[i] /= norm
	}
	return t
}

// sampleLuma scales img to gridW x gridH and returns the luma of the cells in area.
func sampleLuma(img image.Image, gridW, gridH int, area image.Rectangle) []float64 {
	b := img.Bounds()
	out := make([]float64, 0, area.Dx()*area.Dy())
	for gy := area.Min.Y; gy < area.Max.Y; gy++ {
		y0, y1 := b.Min.Y+gy*b.Dy()/gridH, b.Min.Y+(gy+1)*b.Dy()/gridH
		y1 = max(y1, y0+1)
		for gx := area.Min.X; gx < area.Max.X; gx++ {
			x0, x1 := b.Min.X+gx*b.Dx()/gridW, b.Min.X+(gx+1)*b.Dx()/gridW
			x1 = max(x1, x0+1)
			// Large cells do not need every pixel.
			step := max(1, (x1-x0)/6)
			sum, n := 0.0, 0
			for y := y0; y < y1; y += step {
				for x := x0; x < x1; x += step {
					r, g, bl, _ := img.At(x, y).RGBA()
					sum += (0.299*float64(r) + 0.587*float64(g) + 0.114*float64(bl)) / 257
					n++
				}
			}
			out = append(out, sum/float64(n))
		}
	}
	return out
}

// match returns the best correlation, from -1 to 1, of the template within its search area.
func (t screenTemplate) match(frame image.Image) float64 {
	return t.matchContrast(frame, screenContrastMin)
}

func (t screenTemplate) matchContrast(frame image.Image, contrastMin float64) float64 {
	area := image.Rect(t.search.Min.X, t.search.Min.Y, t.search.Max.X+t.w-1, t.search.Max.Y+t.h-1).
		Intersect(image.Rect(0, 0, t.gridW, t.gridH))
	pix := sampleLuma(frame, t.gridW, t.gridH, area)
	best := -1.0
	n := float64(t.w * t.h)
	for oy := 0; oy+t.h <= area.Dy(); oy++ {
		for ox := 0; ox+t.w <= area.Dx(); ox++ {
			var sum, sumSq, dot float64
			for y := 0; y < t.h; y++ {
				row := pix[(oy+y)*area.Dx()+ox:][:t.w]
				for x, v := range row {
					sum += v
					sumSq += v * v
					dot += v * t.pix[y*t.w+x]
				}
			}
			std := math.Sqrt(max(0, sumSq/n-(sum/n)*(sum/n)))
			if std < t.std*contrastMin {
				continue
			}
			best = max(best, dot/(std*math.Sqrt(n)))
		}
	}
	return best
}

// hasNameplate reports whether a player's name is showing on Song Select or Stage Result.
func hasNameplate(frame image.Image) bool {
	b := frame.Bounds()
	for _, area := range nameplateAreas {
		white := 0
		for y := area.Min.Y; y < area.Max.Y; y++ {
			for x := area.Min.X; x < area.Max.X; x++ {
				// Read the middle of each cell.
				px := b.Min.X + (2*x+1)*b.Dx()/(2*screenGridW)
				py := b.Min.Y + (2*y+1)*b.Dy()/(2*screenGridH)
				if isNeutralWhitePixel(frame.At(px, py)) {
					white++
				}
			}
		}
		if float64(white) >= nameplateMin*float64(area.Dx()*area.Dy()) {
			return true
		}
	}
	return false
}

// IsDoubles reports whether a ScreenStage frame has the layout for doubles and co-op.
func (piuPhoenix2Detector) IsDoubles(frame image.Image) bool {
	return doublesTemplate.match(frame) >= screenMatchMin
}

// Screen identifies the screen in frame without OCR. frame may be as small as
// ScreenCaptureWidth x ScreenCaptureHeight.
func (piuPhoenix2Detector) Screen(frame image.Image) Screen {
	if frame == nil || frame.Bounds().Dx() < screenGridW || frame.Bounds().Dy() < screenGridH {
		return ScreenUnknown
	}
	// A demo shows STAGE too, so it is checked first. Arrows can cover the words on one side.
	for _, t := range demoTemplates {
		if t.match(frame) >= screenMatchMin {
			return ScreenDemo
		}
	}
	switch {
	case stageTemplate.match(frame) >= screenMatchMin:
		return ScreenStage
	case resultTemplate.match(frame) >= screenMatchMin:
		if !hasNameplate(frame) {
			return ScreenBasicResult
		}
		return ScreenResult
	case songSelectTemplate.match(frame) >= songSelectMatchMin:
		if !hasNameplate(frame) {
			return ScreenBasicSelect
		}
		return ScreenSongSelect
	case playResultTemplate.match(frame) >= screenMatchMin:
		return ScreenPlayResult
	}
	for _, t := range failTemplates {
		if t.match(frame) >= screenMatchMin {
			return ScreenFail
		}
	}
	return ScreenUnknown
}
