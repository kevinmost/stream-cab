package daemon

import (
	"context"
	"fmt"
	"image"
	"time"

	"github.com/kevinmost/stream-cab/internal/events"
	"github.com/kevinmost/stream-cab/internal/gamedetect"
)

// resultFrames is what is kept from a Stage Result while it shows. Its pixels are read as
// it is sampled, and OCR runs on it once, after it is gone.
type resultFrames struct {
	det gamedetect.Detector
	// first and last are the first and latest of the frames that show the most.
	first, last    resultFrame
	scores, plates int
	// noPlateSince is when each side's final score was first seen without a plate.
	noPlateSince [2]time.Time
	noPlateFor   [2]time.Duration
	// scored and upscore are set for each side once any frame showed a final score, and that it
	// beat the old best.
	scored, upscore [2]bool
	pumbility       [2]pumbilityWatch
}

// maxPumbilityGain is more than one song can add to a player's Pumbility, in hundredths. A
// larger change means that a digit was misread.
const maxPumbilityGain = 1000_00

// pumbilityWatch tells whether a player's Pumbility goes up while the results are showing. It
// needs to see everything twice in a row, so one misread frame changes nothing. It may count up
// to its new value.
type pumbilityWatch struct {
	started bool
	// before is the value at first, once started, and last is the latest one.
	before, last int
	// higher is set if last is above before.
	higher, up bool
}

// add takes the next value in hundredths, or -1 if it could not be read.
func (p *pumbilityWatch) add(value int) {
	if value < 0 {
		return
	}
	if !p.started {
		// 0 is also what last is at first, which is right for a player without a rating.
		p.started, p.before = value == p.last, value
		p.last = value
		return
	}
	higher := value > p.before && value-p.before <= maxPumbilityGain
	if higher == p.higher {
		p.up = higher
	}
	p.last, p.higher = value, higher
}

// state is a value of the diagnostic log's "pumbility" field.
func (p *pumbilityWatch) state() string {
	switch {
	case !p.started:
		return "not_read"
	case p.up:
		return "up"
	}
	return "same"
}

type resultFrame struct {
	at    time.Time
	image image.Image
}

// collectResult keeps a Stage Result frame if it shows as much as any before it.
func (d *Daemon) collectResult(det gamedetect.Detector, now time.Time, frame image.Image) {
	r := d.gameSample.result
	if r == nil {
		r = &resultFrames{det: det, scores: -1}
		d.gameSample.result = r
	}
	scores, plates := 0, 0
	for i, side := range det.ReadResult(frame) {
		if side.HasPlate {
			plates++
		}
		r.pumbility[i].add(side.Pumbility)
		if side.Score == 0 {
			continue
		}
		scores++
		r.scored[i] = true
		r.upscore[i] = r.upscore[i] || side.ScoreGain > 0
		if side.HasPlate {
			r.noPlateSince[i], r.noPlateFor[i] = time.Time{}, 0
			continue
		}
		if r.noPlateSince[i].IsZero() {
			r.noPlateSince[i] = now
		}
		r.noPlateFor[i] = now.Sub(r.noPlateSince[i])
	}
	switch {
	case scores > r.scores || (scores == r.scores && plates > r.plates):
		r.scores, r.plates = scores, plates
		r.first = resultFrame{now, frame}
		r.last = r.first
	case scores == r.scores && plates == r.plates:
		r.last = resultFrame{now, frame}
	}
}

// readResult reads the collected Stage Result, if any, in the background.
func (d *Daemon) readResult(ctx context.Context) {
	r := d.gameSample.result
	if r == nil {
		return
	}
	d.gameSample.result = nil
	for i, scored := range r.scored {
		if scored {
			d.events.Record(events.GainsChecked, events.F{
				"side": fmt.Sprintf("P%d", i+1), "upscore": r.upscore[i], "pumbility": r.pumbility[i].state()})
		}
	}
	d.gameReads.Go(func() {
		d.gameOCRMu.Lock()
		defer d.gameOCRMu.Unlock()
		// The latest frame may be fading out, so the first one is read too if anything is
		// missing from it.
		if !d.recordResult(ctx, r, r.last) && r.first.at.Before(r.last.at) {
			d.recordResult(ctx, r, r.first)
		}
	})
}

// recordResult runs OCR on one frame and records it. It reports whether the title and every
// showing plate could be read.
func (d *Daemon) recordResult(ctx context.Context, r *resultFrames, f resultFrame) bool {
	ocrCtx, cancel := context.WithTimeout(ctx, gameOCRTimeout)
	defer cancel()
	res, err := r.det.Detect(ocrCtx, f.image, d.ocr, false)
	if err != nil {
		d.logGameOCRError(err)
		return true
	}
	complete := res.Song != nil && res.Song.Title != ""
	if res.Song != nil {
		for i := range res.Song.Players {
			p := &res.Song.Players[i]
			if p.Side < 1 || p.Side > 2 {
				continue
			}
			p.NoPlateFor = r.noPlateFor[p.Side-1]
			p.Upscore = p.Upscore || r.upscore[p.Side-1]
			p.PumbilityUp = r.pumbility[p.Side-1].up
			complete = complete && (!p.HasPlate || p.Plate != "")
		}
	}
	if d.annotations.RecordFrame(f.at, res) {
		d.markSongActivity(f.at)
		d.maybeSaveSongPreview(gamedetect.ScreenResult, f.image)
	}
	return complete
}
