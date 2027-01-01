package gamedetect

import (
	"image"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Pumbility and the points gained on an old best score are small yellow numbers in an ordinary
// font. Their digits are all as wide, but so close that they touch. So each one is compared with
// examples cut from real frames at the places where a digit can be.

const (
	// yellowCellW and yellowCellH are the size that digits are scaled to for comparing.
	yellowCellW = 10
	yellowCellH = 14
	// yellowMatchMin is how closely a digit must match an example, from -1 to 1.
	yellowMatchMin = 0.7
	// yellowMatchLead is how much more closely it must match than any other digit.
	yellowMatchLead = 0.05
	// yellowInkMin is how yellow the brightest pixel of a number is at least.
	yellowInkMin = 110
	// yellowContrastMin is the contrast of a cell with a digit in it. It is at least 19 on recorded
	// frames, and near 0 next to the number.
	yellowContrastMin = 12
)

// yellowNumber is where a number is and how it is set, in pixels of a 1920x1080 frame.
type yellowNumber struct {
	area image.Rectangle
	// right and top are where the last digit usually ends and all digits start within area. The
	// search goes up to slackLeft, slackRight and, both ways, slackY pixels away from there.
	right, top                    float64
	slackLeft, slackRight, slackY float64
	pitch, height                 float64
	// frame is where the line around the number ends on the left, or 0 if there is none.
	frame float64
	// sep is the width of the comma before every three digits, or of the point before the last two.
	sep float64
	// digits has the examples of 0 to 9. plus is the sign in front of the points gained, or nil.
	// Both have been through unitContrast.
	digits [][]float64
	plus   []float64
}

var (
	// scoreGains are the points that a score is above the player's old best, under P1's and P2's
	// score. They line up on the right.
	scoreGains = [2]yellowNumber{scoreGainAt(440), scoreGainAt(1640)}
	// pumbilities are P1's and P2's ratings in the top corners. They are centered.
	pumbilities = [2]yellowNumber{pumbilityAt(216), pumbilityAt(1612)}
)

func scoreGainAt(x int) yellowNumber {
	examples := loadYellowExamples("digits_gain")
	return yellowNumber{
		area:  image.Rect(x, 484, x+126, 512),
		right: 121, top: 2, slackLeft: 3, slackRight: 3, slackY: 2,
		pitch: 15, height: 19, sep: 7.5,
		digits: examples[:10], plus: examples[10],
	}
}

func pumbilityAt(x int) yellowNumber {
	return yellowNumber{
		area: image.Rect(x, 6, x+96, 31),
		// A shorter number ends up to 11 pixels further left.
		right: 87, top: 5.5, slackLeft: 12, slackRight: 4, slackY: 3,
		pitch: 10.4, height: 14, sep: 6, frame: 6.5,
		digits: loadYellowExamples("digits_pumbility"),
	}
}

// loadYellowExamples reads a template with one cell for each digit, and maybe one for the plus.
func loadYellowExamples(name string) [][]float64 {
	img := mustTemplateImage(name)
	out := make([][]float64, img.Bounds().Dx()/yellowCellW)
	for i := range out {
		for y := range yellowCellH {
			for x := range yellowCellW {
				v, _, _, _ := img.At(i*yellowCellW+x, y).RGBA()
				out[i] = append(out[i], float64(v>>8))
			}
		}
		unitContrast(out[i])
	}
	return out
}

// readScoreGain returns how much P1's (0) or P2's (1) score is above the old best, or 0 if the
// screen does not say so.
func readScoreGain(frame image.Image, side int) int {
	digits, ok := strings.CutPrefix(scoreGains[side].read(frame), "+")
	gain, err := strconv.Atoi(digits)
	if !ok || err != nil {
		return 0
	}
	return gain
}

// readPumbility returns the rating of P1 (0) or P2 (1) in hundredths, or -1.
func readPumbility(frame image.Image, side int) int {
	digits := pumbilities[side].read(frame)
	value, err := strconv.Atoi(digits)
	if err != nil || len(digits) < 3 {
		return -1
	}
	return value
}

// read returns the number without its commas or point, such as "+3471", or "" if there is none
// or any of it cannot be read.
func (n yellowNumber) read(frame image.Image) string {
	ink := newYellowInk(cropNormalized(frame, n.spec("", "")))
	if slices.Max(ink.pix) < yellowInkMin {
		return ""
	}
	ink.scaleX, ink.scaleY = float64(ink.w)/float64(n.area.Dx()), float64(ink.h)/float64(n.area.Dy())
	best, bestSum := "", 0.0
	for dy := -n.slackY; dy <= n.slackY; dy += 0.5 {
		for dx := -n.slackLeft; dx <= n.slackRight; dx += 0.5 {
			if text, sum := n.readAt(ink, n.right+dx, n.top+dy); sum > bestSum {
				best, bestSum = text, sum
			}
		}
	}
	return best
}

func (n yellowNumber) spec(key, label string) RegionSpec {
	return RegionSpec{
		Key: key, Label: label,
		// A hundredth of a pixel in, so that rounding cannot pick the pixel before.
		X: (float64(n.area.Min.X) + 0.01) / 1920, Y: (float64(n.area.Min.Y) + 0.01) / 1080,
		W: float64(n.area.Dx()) / 1920, H: float64(n.area.Dy()) / 1080,
	}
}

// readAt reads leftward from right. It also returns how well the digits matched in total, which
// is highest where the most of them line up. The text is "" if there is more that it cannot read.
func (n yellowNumber) readAt(ink yellowInk, right, top float64) (text string, sum float64) {
	for i := 0; ; i++ {
		if n.plus != nil && i > 0 {
			cell := ink.cell(right-n.pitch, top, n.pitch, n.height)
			if unitContrast(cell) >= yellowContrastMin {
				if match := correlate(cell, n.plus); match >= yellowMatchMin {
					return "+" + text, sum + match
				}
			}
		}
		if (n.plus != nil && i > 0 && i%3 == 0) || (n.plus == nil && i == 2) {
			right -= n.sep
		}
		right -= n.pitch
		// A few pixels of the line can be in the first digit's cell, but not more.
		if right < max(0, n.frame-4) {
			return text, sum
		}
		cell := ink.cell(right, top, n.pitch, n.height)
		if unitContrast(cell) < yellowContrastMin {
			return text, sum
		}
		found, match, second := 0, -1.0, -1.0
		for digit, example := range n.digits {
			if m := correlate(cell, example); m > match {
				found, match, second = digit, m, match
			} else {
				second = max(second, m)
			}
		}
		if match < yellowMatchMin || match-second < yellowMatchLead {
			if right >= n.frame {
				text = ""
			}
			return text, sum
		}
		text, sum = strconv.Itoa(found)+text, sum+match
	}
}

func correlate(a, b []float64) float64 {
	sum := 0.0
	for i, v := range a {
		sum += v * b[i]
	}
	return sum
}

// yellowInk returns how yellow each pixel of img is, from 0 to 255. White, black and green are 0.
type yellowInk struct {
	w, h int
	pix  []float64
	// scaleX and scaleY are how many pixels there are for each one of a 1920x1080 frame.
	scaleX, scaleY float64
}

func newYellowInk(img image.Image) yellowInk {
	b := img.Bounds()
	ink := yellowInk{w: b.Dx(), h: b.Dy(), pix: make([]float64, b.Dx()*b.Dy()), scaleX: 1, scaleY: 1}
	for y := range ink.h {
		for x := range ink.w {
			r, g, bl, _ := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
			ink.pix[y*ink.w+x] = max(0, float64(min(r, g)>>8)-float64(bl>>8))
		}
	}
	return ink
}

func (ink yellowInk) at(x, y int) float64 {
	if x < 0 || y < 0 || x >= ink.w || y >= ink.h {
		return 0
	}
	return ink.pix[y*ink.w+x]
}

// cell scales the w x h area at x, y of a 1920x1080 frame to yellowCellW x yellowCellH.
func (ink yellowInk) cell(x, y, w, h float64) []float64 {
	x, y, w, h = x*ink.scaleX, y*ink.scaleY, w*ink.scaleX, h*ink.scaleY
	out := make([]float64, 0, yellowCellW*yellowCellH)
	for cy := range yellowCellH {
		sy := y + (float64(cy)+0.5)*h/yellowCellH - 0.5
		y0 := math.Floor(sy)
		fy := sy - y0
		for cx := range yellowCellW {
			sx := x + (float64(cx)+0.5)*w/yellowCellW - 0.5
			x0 := math.Floor(sx)
			fx := sx - x0
			top := ink.at(int(x0), int(y0))*(1-fx) + ink.at(int(x0)+1, int(y0))*fx
			bottom := ink.at(int(x0), int(y0)+1)*(1-fx) + ink.at(int(x0)+1, int(y0)+1)*fx
			out = append(out, top*(1-fy)+bottom*fy)
		}
	}
	return out
}

// unitContrast gives pix zero mean and unit length. It returns the standard deviation it had.
func unitContrast(pix []float64) float64 {
	mean, norm := 0.0, 0.0
	for _, v := range pix {
		mean += v
	}
	mean /= float64(len(pix))
	for i := range pix {
		pix[i] -= mean
		norm += pix[i] * pix[i]
	}
	norm = math.Sqrt(norm)
	for i := range pix {
		pix[i] /= max(norm, 1e-9)
	}
	return norm / math.Sqrt(float64(len(pix)))
}
