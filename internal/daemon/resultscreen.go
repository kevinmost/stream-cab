package daemon

import (
	"context"
	"image"
	"time"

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
		if side.Score == 0 {
			continue
		}
		scores++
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
			complete = complete && (!p.HasPlate || p.Plate != "")
		}
	}
	if d.annotations.RecordFrame(f.at, res) {
		d.markSongActivity(f.at)
		d.maybeSaveSongPreview(gamedetect.ScreenResult, f.image)
	}
	return complete
}
