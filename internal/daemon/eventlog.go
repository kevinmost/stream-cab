package daemon

import (
	"context"
	"errors"
	"time"

	"github.com/kevinmost/stream-cab/internal/events"
	"github.com/kevinmost/stream-cab/internal/gamedetect"
	"github.com/kevinmost/stream-cab/internal/media"
	"github.com/kevinmost/stream-cab/internal/youtube"
)

const (
	// chunkLogLookback is how old a recording file can be to be logged after a restart. It covers files that
	// were saved while the daemon was not running.
	chunkLogLookback = time.Hour
	// problemLogInterval limits how often an error that can happen every second is logged.
	problemLogInterval = 10 * time.Minute
)

// logOBSLoop logs when OBS or its recording starts, stops or breaks.
func (d *Daemon) logOBSLoop(ctx context.Context) {
	if d.obs == nil {
		return
	}
	type obsState struct {
		state, version  string
		restartRequired bool
	}
	var last obsState
	recording, known := false, false
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		st := d.obs.Status()
		if now := (obsState{obsStateOf(st), st.OBSVersion, st.RestartRequired}); now != last {
			last = now
			d.events.Record(events.OBSState, events.F{"state": now.state, "obs_version": now.version, "restart_required": now.restartRequired})
		}
		// Right after connecting, OBS has not said yet whether it is recording.
		if on := st.Connected && st.RecordingActive; (!known || on != recording) && (on || !st.Connected || st.ProfileChecked) {
			recording, known = on, true
			d.events.Record(events.RecordingState, events.F{"on": on})
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// logNewChunks logs the recording files that were saved since the last call. The caller holds d.syncMu.
func (d *Daemon) logNewChunks(chunks []media.DVRChunk, now time.Time) {
	if d.events == nil {
		return
	}
	first := d.loggedChunks == nil
	logged := make(map[string]struct{}, len(chunks))
	for i, c := range chunks {
		logged[c.ID] = struct{}{}
		if _, ok := d.loggedChunks[c.ID]; ok || (first && now.Sub(c.EndTime) > chunkLogLookback) {
			continue
		}
		f := events.F{"chunk_start": c.StartTime, "chunk_end": c.EndTime, "dur_sec": c.DurationSec, "size_bytes": c.SizeBytes}
		if i > 0 && c.DurationSec > 0 {
			if gap := c.StartTime.Sub(chunks[i-1].EndTime).Seconds(); gap >= 0.1 {
				f["gap_sec"] = gap
			} else if gap <= -0.1 {
				f["overlap_sec"] = -gap
			}
		}
		d.events.Record(events.ChunkSaved, f)
	}
	d.loggedChunks = logged
}

// logExtraction logs which footage a clip was cut from, and what came out.
func (d *Daemon) logExtraction(clipID, method string, wantSec float64, res media.DVRExtractResult, err error, started time.Time) {
	for i, s := range res.Slices {
		d.events.Record(events.ClipSlice, events.F{"clip_id": clipID, "part": i + 1, "chunks": len(res.Slices),
			"chunk_start": s.Chunk.StartTime, "chunk_end": s.Chunk.EndTime, "in_sec": s.InSec, "out_sec": s.OutSec})
	}
	if err != nil {
		return
	}
	d.events.Record(events.ClipExtracted, events.F{"clip_id": clipID, "method": method, "want_sec": wantSec,
		"dur_sec": res.DurationSec, "size_bytes": res.SizeBytes, "chunks": res.ChunkCount,
		"took_ms": time.Since(started).Milliseconds()})
}

// clipDurationReason names what validateClipDuration found wrong.
func clipDurationReason(actualSec, requestedSec float64) string {
	if actualSec < requestedSec {
		return "output_too_short"
	}
	return "output_too_long"
}

func (d *Daemon) logUploadFailure(jobID, clipID, code string, err error) {
	f := events.F{"job_id": jobID, "clip_id": clipID, "reason": code}.AddError(err)
	var apiErr *youtube.APIError
	if errors.As(err, &apiErr) {
		f["http_status"] = apiErr.HTTPStatus
		if !events.Known(code) {
			f["reason"] = "youtube_error"
		}
	}
	d.events.Record(events.UploadFailed, f)
}

// problemDue reports whether an error of this kind should be logged again.
func (d *Daemon) problemDue(kind string) bool {
	if d.events == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	if last, ok := d.problemLoggedAt[kind]; ok && now.Sub(last) < problemLogInterval {
		return false
	}
	d.problemLoggedAt[kind] = now
	return true
}

func screenName(s gamedetect.Screen) string {
	if s == gamedetect.ScreenUnknown {
		return "none"
	}
	return string(s)
}
