package daemon

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/events"
	"github.com/kevinmost/stream-cab/internal/gamedetect"
	"github.com/kevinmost/stream-cab/internal/media"
)

type hlsTailBackoff struct {
	lastPath string
	delay    time.Duration
	retryAt  time.Time
}

func (b *hlsTailBackoff) ready(activePath string, now time.Time) bool {
	if activePath == "" {
		b.reset()
		return false
	}
	if !media.SamePath(activePath, b.lastPath) {
		b.lastPath = activePath
		b.delay = 0
		b.retryAt = time.Time{}
	}
	return b.retryAt.IsZero() || !now.Before(b.retryAt)
}

func (b *hlsTailBackoff) recordError(now time.Time) time.Duration {
	if b.delay < hlsTailBackoffInitial {
		b.delay = hlsTailBackoffInitial
	} else {
		b.delay *= 2
		if b.delay > hlsTailBackoffMax {
			b.delay = hlsTailBackoffMax
		}
	}
	b.retryAt = now.Add(b.delay)
	return b.delay
}

func (b *hlsTailBackoff) recordSuccess() {
	b.delay = 0
	b.retryAt = time.Time{}
}

func (b *hlsTailBackoff) reset() {
	b.lastPath = ""
	b.delay = 0
	b.retryAt = time.Time{}
}

// liveHLSLoop tails the active OBS .mkv recording continuously into ~4s fMP4/HLS segments.
func (d *Daemon) liveHLSLoop(ctx context.Context) {
	if d.hls == nil || d.obs == nil {
		return
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var backoff hlsTailBackoff
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		st := d.obs.Status()
		activePath := d.resolveActiveRecordPath(ctx, st)
		if !backoff.ready(activePath, time.Now()) {
			continue
		}
		lowBitrate := d.getLowBitratePreview()
		err := d.hls.TailActiveFile(ctx, activePath, lowBitrate, func() bool {
			cur := d.obs.Status()
			if !cur.Connected || !cur.RecordingActive || d.getLowBitratePreview() != lowBitrate {
				return true
			}
			curPath := strings.TrimSpace(cur.CurrentRecordPath)
			return curPath != "" && !media.SamePath(curPath, activePath)
		}, func() {
			d.mu.Lock()
			interval := hlsSyncIdleDebounceInterval
			if d.hasViewers {
				interval = hlsSyncDebounceInterval
			}
			due := d.lastHLSSyncTrigger.IsZero() || time.Since(d.lastHLSSyncTrigger) >= interval
			if due {
				d.lastHLSSyncTrigger = time.Now()
			}
			d.mu.Unlock()
			if due {
				d.NotifyDVRChanged()
			}
		})
		if err != nil && ctx.Err() == nil {
			delay := backoff.recordError(time.Now())
			d.logger.Warn("Live HLS segmenter stopped; will retry", "path", activePath, "retry_in", delay.String(), "err", err)
		} else if err == nil {
			backoff.recordSuccess()
		}
	}
}

// newTunnelClient builds the persistent outbound connection over which the server reads local media.

func (d *Daemon) dvrSyncLoop(ctx context.Context) {
	d.SyncDVR(ctx)
	d.pruneDVRChunks()

	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.syncTrigger:
			// Brief settle wait so OBS finishes flushing the closed MKV chunk.
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
			d.SyncDVR(ctx)
		case <-ticker.C:
			d.SyncDVR(ctx)
			d.pruneDVRChunks()
		}
	}
}

func (d *Daemon) pruneDVRChunks() {
	if d.dvr == nil {
		return
	}
	d.updateStorage(context.Background())
	activePath := ""
	if d.obs != nil {
		activePath = d.resolveActiveRecordPath(context.Background(), d.obs.Status())
	}
	if deleted := d.dvr.PruneOldChunks(activePath); deleted > 0 {
		d.logger.Info("Pruned expired local DVR chunks", "deleted", deleted)
	}
	if d.hls != nil {
		if deleted := d.hls.Prune(); deleted > 0 {
			d.logger.Info("Pruned expired local HLS files", "deleted", deleted)
		}
	}
	if d.annotations != nil {
		retention := 6 * time.Hour
		if d.dvr.Retention() > 0 {
			retention = d.dvr.Retention()
		}
		d.annotations.Prune(time.Now().UTC().Add(-retention))
	}
}

func (d *Daemon) gameDetectionLoop(ctx context.Context) {
	ticker := time.NewTicker(gameResultInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.sampleGameScreen(ctx, time.Now().UTC())
		}
	}
}

func (d *Daemon) flushAnnotationsIfDue(now time.Time) {
	d.mu.Lock()
	dueSettle := false
	if len(d.settleSyncTimes) > 0 {
		remaining := d.settleSyncTimes[:0]
		for _, ts := range d.settleSyncTimes {
			if !now.Before(ts) {
				dueSettle = true
				continue
			}
			remaining = append(remaining, ts)
		}
		if len(remaining) == 0 {
			d.settleSyncTimes = nil
		} else {
			d.settleSyncTimes = append([]time.Time(nil), remaining...)
		}
		if dueSettle {
			d.forceTimelineSync = true
			d.forceTimelineGen++
		}
	}
	cooldown := gameDetectSyncCooldown
	if d.songDirty {
		cooldown = songDetectSyncCooldown
	}
	shouldSync := dueSettle || (d.annotationsDirty && (d.lastAnnotationSync.IsZero() || now.Sub(d.lastAnnotationSync) >= cooldown))
	if shouldSync {
		d.annotationsDirty = false
		d.songDirty = false
		d.lastAnnotationSync = now
	}
	d.mu.Unlock()
	if shouldSync {
		d.NotifyDVRChanged()
	}
}

func (d *Daemon) markSongActivity(now time.Time) {
	start, end, _, outcome, ok := d.annotations.LatestSongSummary()
	d.mu.Lock()
	d.annotationsDirty = true
	d.songDirty = true
	if ok && outcome != cloudstore.SongOutcomeEndedEarly && now.Sub(end) < 60*time.Second {
		if !start.Equal(d.settleSyncSongStart) {
			d.settleSyncSongStart = start
			d.settleSyncTimes = []time.Time{
				end.Add(fastSongSettleSyncOffset),
				end.Add(slowSongSettleSyncOffset),
			}
		} else if len(d.settleSyncTimes) > 0 {
			fast := end.Add(fastSongSettleSyncOffset)
			slow := end.Add(slowSongSettleSyncOffset)
			next := make([]time.Time, 0, 2)
			for _, ts := range []time.Time{fast, slow} {
				if ts.After(now) {
					next = append(next, ts)
				}
			}
			d.settleSyncTimes = next
		}
	}
	d.mu.Unlock()
}

func (d *Daemon) maybeSaveSongPreview(screen gamedetect.Screen, frame image.Image) {
	if d.dvr == nil || d.annotations == nil || frame == nil {
		return
	}
	start, _, hasScore, outcome, ok := d.annotations.LatestSongSummary()
	if !ok || start.IsZero() || outcome == cloudstore.SongOutcomeEndedEarly {
		return
	}
	isResult := screen == gamedetect.ScreenResult
	d.mu.Lock()
	newSong := !start.Equal(d.previewSongStart)
	upgradeToResult := isResult && !d.previewHasResult
	upgradeToScore := isResult && hasScore && !d.previewHasScore
	if !newSong && !upgradeToResult && !upgradeToScore {
		d.mu.Unlock()
		return
	}
	d.previewSongStart = start
	d.previewHasResult = isResult || (!newSong && d.previewHasResult)
	d.previewHasScore = (isResult && hasScore) || (!newSong && d.previewHasScore)
	d.mu.Unlock()

	d.gameReads.Go(func() {
		if _, err := d.dvr.SaveSongPreview(start, frame); err != nil {
			d.logger.Debug("Failed to save Stage Result preview still", "song_start", start, "err", err)
		}
	})
}

// sampleGameScreen is called every gameResultInterval. It samples at the normal interval, and
// in between only looks for Stage Result when that is showing or about to.
func (d *Daemon) sampleGameScreen(ctx context.Context, now time.Time) {
	g := &d.gameSample
	if now.Sub(g.sampledAt) >= gameDetectInterval-gameResultInterval/2 {
		g.sampledAt = now
		d.sampleGameDetection(ctx, now, false)
		return
	}
	awaiting := g.lastScreen == gamedetect.ScreenUnknown && now.Sub(g.stageGoneAt) < resultAwaitTimeout
	if g.lastScreen == gamedetect.ScreenResult || awaiting {
		d.sampleGameDetection(ctx, now, true)
	}
}

// sampleGameDetection checks the screen once. With resultOnly, anything but Stage Result is
// ignored, so that the extra samples change nothing else.
func (d *Daemon) sampleGameDetection(ctx context.Context, now time.Time, resultOnly bool) {
	if d.obs == nil || d.ocr == nil || d.annotations == nil {
		return
	}
	defer func() { d.flushAnnotationsIfDue(now) }()

	obsSt := d.obs.Status()
	if !obsSt.Connected {
		return
	}
	d.mu.Lock()
	if obsSt.RecordingActive {
		d.notRecordingSamples = 0
	} else {
		d.notRecordingSamples++
	}
	notRecordingSamples := d.notRecordingSamples
	gameType := d.gameType
	sourceName := d.obsCaptureSource
	d.mu.Unlock()
	if !obsSt.RecordingActive {
		// OBS briefly reports no recording after a reconnect, so one sample is not enough.
		d.readResult(ctx)
		if notRecordingSamples >= notRecordingSamplesToEndSong && d.annotations.EndOpenSong() {
			d.markAnnotationsDirty()
		}
		return
	}
	if gameType == "" || sourceName == "" {
		return
	}
	det, ok := gamedetect.ForGame(gameType)
	if !ok {
		return
	}
	g := &d.gameSample

	// Full size frames are only needed for reading text, so gameplay and unknown screens are checked with small ones.
	full := resultOnly
	switch g.lastScreen {
	case gamedetect.ScreenSongSelect, gamedetect.ScreenResult, gamedetect.ScreenPlayResult,
		// Play Result can follow Fail within ~2 seconds.
		gamedetect.ScreenFail:
		full = true
	}
	width, height := gamedetect.ScreenCaptureWidth, gamedetect.ScreenCaptureHeight
	if full {
		width, height = gameFrameWidth, gameFrameHeight
	}
	frame, err := d.captureGameFrame(ctx, sourceName, width, height)
	if err != nil {
		d.logger.Debug("Game detection sample failed", "game_type", gameType, "source", sourceName, "err", err)
		if d.problemDue("screenshot") {
			d.events.Problem(events.AreaSongs, err)
		}
		return
	}
	screen := det.Screen(frame)
	if resultOnly && screen != gamedetect.ScreenResult {
		return
	}
	if g.lastScreen == gamedetect.ScreenStage && screen != gamedetect.ScreenStage {
		g.stageGoneAt = now
	}
	if screen != gamedetect.ScreenResult {
		d.readResult(ctx)
	}
	if screen != g.lastScreen {
		d.events.Record(events.ScreenChanged, events.F{"screen": screenName(screen), "was": screenName(g.lastScreen)})
	}
	if d.annotations.RecordScreen(now, screen) {
		if screen == gamedetect.ScreenResult || screen == gamedetect.ScreenFail {
			d.markSongActivity(now)
		} else {
			d.markAnnotationsDirty()
		}
	}

	if full && (screen == gamedetect.ScreenResult || screen == gamedetect.ScreenFail) {
		d.maybeSaveSongPreview(screen, frame)
	}

	if screen == gamedetect.ScreenStage {
		d.annotations.RecordStageLayout(det.IsDoubles(frame))
	}
	if screen == gamedetect.ScreenPlayResult && full && d.annotations.RecordPlayResult(now, det.ReadPlayResult(frame)) {
		d.markSongActivity(now)
	}

	if screen == gamedetect.ScreenSongSelect && full {
		view := det.ReadSongSelect(frame)
		g.selectedAt = now
		if view.TitleImage != nil {
			g.selectedTitle = view.TitleImage
		}
		if len(view.Players) > 0 {
			g.selectedPlayers = view.Players
			g.selectedOnlyChart = ""
		} else if view.Browsing {
			g.selectedPlayers = nil
			g.selectedOnlyChart = view.OnlyChart
		}
	} else if screen != gamedetect.ScreenSongSelect && !g.selectedAt.IsZero() {
		at, title := g.selectedAt, g.selectedTitle
		sel := gamedetect.DetectedSongResult{Players: g.selectedPlayers, OnlyChart: g.selectedOnlyChart}
		g.selectedAt, g.selectedTitle, g.selectedPlayers, g.selectedOnlyChart = time.Time{}, nil, nil, ""
		d.gameReads.Go(func() { d.readSongSelection(ctx, at, title, sel) })
	}
	g.lastScreen = screen

	if full && screen == gamedetect.ScreenResult && !d.annotations.InBasicMode(now) {
		d.collectResult(det, now, frame)
	}

	if !full || d.annotations.InBasicMode(now) || now.Sub(g.lastOCRAt) < gameOCRInterval {
		return
	}
	switch screen {
	case gamedetect.ScreenSongSelect, gamedetect.ScreenPlayResult:
	default:
		return
	}
	// OCR can take longer than the sample interval, so it must not hold up screen checks.
	if !d.gameOCRMu.TryLock() {
		return
	}
	g.lastOCRAt = now
	d.gameReads.Go(func() {
		defer d.gameOCRMu.Unlock()
		ocrCtx, cancel := context.WithTimeout(ctx, gameOCRTimeout)
		defer cancel()
		res, err := det.Detect(ocrCtx, frame, d.ocr, false)
		if err != nil {
			d.logGameOCRError(err)
			return
		}
		if d.annotations.RecordFrame(now, res) {
			if screen == gamedetect.ScreenPlayResult {
				d.markSongActivity(now)
			} else {
				d.markAnnotationsDirty()
			}
		}
	})
}

// readSongSelection records the song chosen on Song Select, reading its title with OCR.
func (d *Daemon) readSongSelection(ctx context.Context, at time.Time, title image.Image, sel gamedetect.DetectedSongResult) {
	if title != nil {
		d.gameOCRMu.Lock()
		ocrCtx, cancel := context.WithTimeout(ctx, gameOCRTimeout)
		texts, err := d.ocr.RecognizeBatch(ocrCtx, map[string]image.Image{"title": title})
		cancel()
		d.gameOCRMu.Unlock()
		if err != nil {
			d.logGameOCRError(err)
		}
		sel.Title = gamedetect.CleanSongTitle(texts["title"])
	}
	d.annotations.RecordSelection(at, sel)
}

func (d *Daemon) logGameOCRError(err error) {
	due := d.problemDue("ocr")
	if errors.Is(err, gamedetect.ErrOCRUnavailable) {
		if due {
			d.events.Problem(events.AreaSongs, err) // This PC has no text recognition.
		}
		return
	}
	d.logger.Debug("Game OCR failed", "err", err)
	if due {
		d.events.Problem(events.AreaSongs, err)
	}
}

func (d *Daemon) markAnnotationsDirty() {
	d.mu.Lock()
	d.annotationsDirty = true
	d.mu.Unlock()
}

func (d *Daemon) captureGameFrame(ctx context.Context, sourceName string, width, height int) (image.Image, error) {
	capturer, ok := d.obs.(obsSourceCapturer)
	if !ok {
		return nil, errors.New("OBS client does not support source screenshots")
	}
	shotCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	imgBytes, err := capturer.GetSourceScreenshot(shotCtx, sourceName, width, height)
	if err != nil {
		return nil, err
	}
	img, _, err := image.Decode(bytes.NewReader(imgBytes))
	if err != nil {
		return nil, fmt.Errorf("decode OBS screenshot: %w", err)
	}
	return img, nil
}

func (d *Daemon) testGameDetection(ctx context.Context, gameType, sourceName string) (gamedetect.DetectionResult, error) {
	det, ok := gamedetect.ForGame(gameType)
	if !ok {
		return gamedetect.DetectionResult{}, fmt.Errorf("unsupported game type %q", gameType)
	}
	frame, err := d.captureGameFrame(ctx, sourceName, gameFrameWidth, gameFrameHeight)
	if err != nil {
		return gamedetect.DetectionResult{}, err
	}
	ocrCtx, cancel := context.WithTimeout(ctx, gameOCRTimeout)
	defer cancel()
	return det.Detect(ocrCtx, frame, d.ocr, true)
}

func (d *Daemon) autoSplitLoop(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.checkAutoSplit(ctx)
		}
	}
}

// splitInterval is how long a recording chunk gets. The caller holds d.mu.
func (d *Daemon) splitInterval() time.Duration {
	if d.remote.SplitMinutes > 0 {
		return time.Duration(d.remote.SplitMinutes) * time.Minute
	}
	return d.cfg.DVRChunkInterval
}

func (d *Daemon) checkAutoSplit(ctx context.Context) {
	if d.obs == nil {
		return
	}
	st := d.obs.Status()
	if !st.Connected || !st.RecordingActive {
		d.mu.Lock()
		d.wasRecording = false
		d.mu.Unlock()
		return
	}

	now := time.Now()
	d.mu.Lock()
	if !d.wasRecording {
		// Wait one full chunk interval after recording first becomes active.
		d.wasRecording = true
		d.lastSplitAt = now
		d.mu.Unlock()
		return
	}
	shouldSplit := now.Sub(d.lastSplitAt) >= d.splitInterval()
	d.mu.Unlock()
	if !shouldSplit {
		return
	}

	closedPath, err := d.splitActiveChunk(ctx)
	if err != nil {
		if ctx.Err() == nil {
			d.mu.Lock()
			d.lastSplitAt = time.Now()
			d.mu.Unlock()
			d.logger.Warn("Automatic OBS recording split failed", "err", err)
		}
		return
	}
	d.logger.Info("Automatically split OBS recording chunk", "closed_path", closedPath)
}

func (d *Daemon) splitActiveChunk(ctx context.Context) (string, error) {
	if d.obs == nil {
		return "", errors.New("OBS controller is not configured")
	}
	started := time.Now()
	closedPath, err := d.obs.SplitRecordFile(ctx)
	if ctx.Err() == nil {
		d.events.Record(events.RecordingSplit, events.F{
			"ok": err == nil, "took_ms": time.Since(started).Milliseconds()}.AddOBSError(err))
	}
	if err != nil {
		if ctx.Err() == nil {
			obsSt := d.obs.Status()
			transientVerifiedTimeout := errors.Is(err, context.DeadlineExceeded) && obsSt.ProfileChecked && obsSt.SplitConfigOK
			if obsSt.Connected && obsSt.RecordingActive && !transientVerifiedTimeout {
				d.mu.Lock()
				d.splitSupported = false
				d.recordingError = splitUnsupportedErrMsg
				d.mu.Unlock()
			}
		}
		return "", err
	}

	now := time.Now()
	d.mu.Lock()
	d.splitSupported = true
	d.recordingError = ""
	d.lastSplitAt = now
	d.wasRecording = true
	d.mu.Unlock()

	if closedPath != "" && d.dvr != nil {
		d.dvr.TrackChunk(closedPath)
	}
	d.NotifyDVRChanged()
	return closedPath, nil
}

type timelineChunkPayload struct {
	ID                 string    `json:"id"`
	Filename           string    `json:"filename"`
	StartTime          time.Time `json:"start_time"`
	EndTime            time.Time `json:"end_time"`
	DurationSec        float64   `json:"duration_sec"`
	SizeBytes          int64     `json:"size_bytes"`
	SpriteFile         string    `json:"sprite_file,omitempty"`
	SpriteRev          string    `json:"sprite_rev,omitempty"`
	Live               bool      `json:"live,omitempty"`
	SpriteCols         int       `json:"sprite_cols"`
	SpriteRows         int       `json:"sprite_rows"`
	SpriteTileW        int       `json:"sprite_tile_w"`
	SpriteTileH        int       `json:"sprite_tile_h"`
	SpriteIntervalSec  int       `json:"sprite_interval_sec"`
	SpriteFrames       int       `json:"sprite_frames"`
	WaveformPeaks      string    `json:"waveform_peaks,omitempty"`
	WaveformIntervalMs int       `json:"waveform_interval_ms,omitempty"`
}

type spriteSidecarMeta struct {
	Cols        int `json:"cols"`
	Rows        int `json:"rows"`
	TileW       int `json:"tile_w"`
	TileH       int `json:"tile_h"`
	IntervalSec int `json:"interval_sec"`
	Frames      int `json:"frames"`
}

func loadCachedSpriteFromDisk(spritesDir, chunkID string, durationSec float64) (localSprite, bool) {
	if spritesDir == "" || chunkID == "" {
		return localSprite{}, false
	}
	filename := chunkID + ".jpg"
	spritePath := filepath.Join(spritesDir, filename)
	info, err := os.Stat(spritePath)
	if err != nil || info.IsDir() || info.Size() <= 0 {
		return localSprite{}, false
	}
	dur := durationSec
	if dur <= 0 {
		dur = 300
	}
	frames, cols, rows := media.ComputeStoryboardGrid(dur)
	sp := localSprite{
		file:        filename,
		cols:        cols,
		rows:        rows,
		tileW:       media.SpriteTileWidth,
		tileH:       media.SpriteTileHeight,
		intervalSec: media.SpriteIntervalSec,
		frames:      frames,
	}
	if raw, err := os.ReadFile(spritePath + ".json"); err == nil {
		var meta spriteSidecarMeta
		if json.Unmarshal(raw, &meta) == nil && meta.Cols > 0 && meta.Rows > 0 && meta.Frames > 0 {
			sp.cols = meta.Cols
			sp.rows = meta.Rows
			sp.tileW = meta.TileW
			sp.tileH = meta.TileH
			sp.intervalSec = meta.IntervalSec
			sp.frames = meta.Frames
		}
	}
	return sp, true
}

func (d *Daemon) dvrBackfillAndThumbLoop(ctx context.Context) {
	ticker := time.NewTicker(bgWorkPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.bgWorkTrigger:
		case <-ticker.C:
		}
		if d.runDVRBackfillAndThumbsOnce(ctx) {
			d.triggerBGWork()
		}
	}
}

// runDVRBackfillAndThumbsOnce runs one non-blocking-to-SyncDVR batch of live-edge preview refresh,
// HLS backfill, and finalized chunk storyboard/waveform generation. It returns true only when
// progress was made AND more work remains (so failed/cooling-down items never spin).
func (d *Daemon) runDVRBackfillAndThumbsOnce(ctx context.Context) bool {
	if d.dvr == nil {
		return false
	}
	dir := d.dvr.Dir()
	if dir == "" {
		return false
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return false
	}

	activePath := ""
	recordingActive := false
	if d.obs != nil {
		st := d.obs.Status()
		recordingActive = st.Connected && st.RecordingActive
		activePath = d.resolveActiveRecordPath(ctx, st)
	}
	chunks, err := d.dvr.ListChunks(ctx, activePath)
	if err != nil {
		d.logger.Warn("Background DVR scan failed", "dir", dir, "err", err)
		return false
	}

	changed := false
	shouldRetrigger := false

	// Refresh live-edge storyboard & waveform only while viewers are active.
	if recordingActive && activePath != "" && d.viewersActive() && ctx.Err() == nil {
		liveStart := time.Time{}
		if d.hls != nil {
			if lp, ls := d.hls.LiveRecordingInfo(); media.SamePath(lp, activePath) && !ls.IsZero() {
				liveStart = ls
			}
		}
		if liveStart.IsZero() && len(chunks) > 0 {
			liveStart = chunks[len(chunks)-1].EndTime
		}
		if liveChunk, ok := d.dvr.ActiveChunk(activePath, liveStart); ok {
			d.mu.Lock()
			pathChanged := !media.SamePath(d.livePreviewPath, activePath)
			refreshDue := pathChanged || d.lastLivePreviewAt.IsZero() || time.Since(d.lastLivePreviewAt) >= livePreviewRefreshInterval
			liveSp := d.liveSprite
			liveWf := d.liveWaveform
			if pathChanged {
				d.livePreviewPath = activePath
				d.liveSprite = localSprite{}
				d.liveWaveform = media.WaveformResult{}
				liveSp = localSprite{}
				liveWf = media.WaveformResult{}
			}
			d.mu.Unlock()

			if refreshDue {
				if sb, sbErr := d.dvr.GenerateLiveStoryboard(ctx, liveChunk.ID, liveChunk.Path, liveChunk.DurationSec); sbErr == nil {
					liveSp = localSprite{
						file:        sb.Filename,
						rev:         strconv.FormatInt(time.Now().Unix(), 10),
						cols:        sb.Cols,
						rows:        sb.Rows,
						tileW:       sb.TileW,
						tileH:       sb.TileH,
						intervalSec: sb.IntervalSec,
						frames:      sb.Frames,
					}
					changed = true
				}
				if wf, wfErr := d.dvr.GenerateLiveWaveform(ctx, liveChunk.Path); wfErr == nil {
					liveWf = wf
					changed = true
				}
				d.mu.Lock()
				if media.SamePath(d.livePreviewPath, activePath) {
					d.liveSprite = liveSp
					d.liveWaveform = liveWf
					d.lastLivePreviewAt = time.Now()
				}
				d.mu.Unlock()
			}
		}
	}

	// Backfill missing HLS segments newest-first in bounded batches.
	if d.hls != nil && len(chunks) > 0 && ctx.Err() == nil {
		added, remaining := d.hls.BackfillChunks(ctx, chunks, d.getLowBitratePreview(), hlsBackfillBatchSize)
		if added > 0 {
			changed = true
			if remaining {
				shouldRetrigger = true
			}
		}
		if !remaining {
			if d.hls.UnlockBackfillWindow() {
				changed = true
			}
		}
	}

	// Generate missing storyboards & waveforms newest-first in bounded batches.
	thumbsAttempted := 0
	thumbsDone := 0
	thumbsRemaining := false
	now := time.Now()
	for i := len(chunks) - 1; i >= 0; i-- {
		if ctx.Err() != nil {
			break
		}
		chunk := chunks[i]
		d.mu.Lock()
		_, spCached := d.spriteCache[chunk.ID]
		spFailUntil := d.spriteFailUntil[chunk.ID]
		_, wfCached := d.waveformCache[chunk.ID]
		wfFailUntil := d.waveformFailUntil[chunk.ID]
		d.mu.Unlock()

		needSprite := !spCached && (spFailUntil.IsZero() || !now.Before(spFailUntil))
		needWave := !wfCached && (wfFailUntil.IsZero() || !now.Before(wfFailUntil))
		if !needSprite && !needWave {
			continue
		}
		if thumbsAttempted >= thumbBackfillBatch {
			thumbsRemaining = true
			break
		}
		thumbsAttempted++

		if needSprite {
			sb, sbErr := d.dvr.EnsureStoryboard(ctx, chunk)
			if sbErr != nil {
				d.mu.Lock()
				d.spriteFailUntil[chunk.ID] = time.Now().Add(spriteFailureCooldown)
				d.mu.Unlock()
				d.logger.Warn("Failed to generate chunk storyboard", "chunk_id", chunk.ID, "file", chunk.Filename, "retry_in", spriteFailureCooldown.String(), "err", sbErr)
			} else {
				sp := localSprite{
					file:        sb.Filename,
					cols:        sb.Cols,
					rows:        sb.Rows,
					tileW:       sb.TileW,
					tileH:       sb.TileH,
					intervalSec: sb.IntervalSec,
					frames:      sb.Frames,
				}
				d.mu.Lock()
				delete(d.spriteFailUntil, chunk.ID)
				d.spriteCache[chunk.ID] = sp
				d.mu.Unlock()
				thumbsDone++
				changed = true
			}
		}

		if needWave && ctx.Err() == nil {
			extracted, wfErr := d.dvr.EnsureWaveform(ctx, chunk)
			if wfErr != nil {
				d.mu.Lock()
				d.waveformFailUntil[chunk.ID] = time.Now().Add(spriteFailureCooldown)
				d.mu.Unlock()
				d.logger.Debug("Failed to generate chunk audio waveform", "chunk_id", chunk.ID, "file", chunk.Filename, "retry_in", spriteFailureCooldown.String(), "err", wfErr)
			} else {
				d.mu.Lock()
				delete(d.waveformFailUntil, chunk.ID)
				d.waveformCache[chunk.ID] = extracted
				d.mu.Unlock()
				thumbsDone++
				changed = true
			}
		}
	}
	if thumbsDone > 0 && thumbsRemaining {
		shouldRetrigger = true
	}

	if changed {
		d.NotifyDVRChanged()
	}
	return shouldRetrigger
}

// SyncDVR scans finalized local DVR chunks, packs already-cached storyboard/waveform metadata
// plus the current HLS playlist snapshot, and pushes the timeline manifest to the server without
// blocking on ffmpeg backfill or thumbnail generation.
func (d *Daemon) SyncDVR(ctx context.Context) {
	if d.dvr == nil {
		return
	}
	d.syncMu.Lock()
	defer d.syncMu.Unlock()

	dir := d.dvr.Dir()
	if dir == "" {
		d.logger.Debug("Skipping DVR sync: OBS recording directory not yet configured or detected")
		return
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		d.logger.Debug("Skipping DVR sync: DVR directory does not exist yet", "dir", dir)
		return
	}

	activePath := ""
	recordingActive := false
	if d.obs != nil {
		st := d.obs.Status()
		recordingActive = st.Connected && st.RecordingActive
		activePath = d.resolveActiveRecordPath(ctx, st)
	}
	chunks, err := d.dvr.ListChunks(ctx, activePath)
	if err != nil {
		d.logger.Warn("Failed to scan DVR directory", "dir", dir, "err", err)
		return
	}
	d.logNewChunks(chunks, time.Now())

	now := time.Now()
	needsBGWork := false
	present := make(map[string]struct{}, len(chunks))
	manifest := make([]timelineChunkPayload, 0, len(chunks)+1)
	spritesDir := d.dvr.SpritesDir()

	for _, chunk := range chunks {
		if ctx.Err() != nil {
			return
		}
		present[chunk.ID] = struct{}{}

		d.mu.Lock()
		sp, cached := d.spriteCache[chunk.ID]
		failUntil := d.spriteFailUntil[chunk.ID]
		wf, wfCached := d.waveformCache[chunk.ID]
		wfFailUntil := d.waveformFailUntil[chunk.ID]
		_, seenBefore := d.lastChunkIDs[chunk.ID]
		d.mu.Unlock()

		if !seenBefore && d.hls != nil {
			needsBGWork = true
		}

		if !cached {
			if diskSp, ok := loadCachedSpriteFromDisk(spritesDir, chunk.ID, chunk.DurationSec); ok {
				sp = diskSp
				cached = true
				d.mu.Lock()
				delete(d.spriteFailUntil, chunk.ID)
				d.spriteCache[chunk.ID] = sp
				d.mu.Unlock()
			} else if failUntil.IsZero() || !now.Before(failUntil) {
				needsBGWork = true
			}
		}

		if !wfCached && (wfFailUntil.IsZero() || !now.Before(wfFailUntil)) {
			needsBGWork = true
		}

		manifest = append(manifest, timelineChunkPayload{
			ID:                 chunk.ID,
			Filename:           chunk.Filename,
			StartTime:          chunk.StartTime.UTC(),
			EndTime:            chunk.EndTime.UTC(),
			DurationSec:        chunk.DurationSec,
			SizeBytes:          chunk.SizeBytes,
			SpriteFile:         sp.file,
			SpriteCols:         sp.cols,
			SpriteRows:         sp.rows,
			SpriteTileW:        sp.tileW,
			SpriteTileH:        sp.tileH,
			SpriteIntervalSec:  sp.intervalSec,
			SpriteFrames:       sp.frames,
			WaveformPeaks:      wf.PeaksBase64,
			WaveformIntervalMs: wf.IntervalMs,
		})
	}

	// Include an entry for the actively recording .mkv using the most recent background-generated
	// live-edge sprite and waveform so SyncDVR never blocks on ffmpeg.
	if recordingActive && activePath != "" {
		liveStart := time.Time{}
		if d.hls != nil {
			if lp, ls := d.hls.LiveRecordingInfo(); media.SamePath(lp, activePath) && !ls.IsZero() {
				liveStart = ls
			}
		}
		if liveStart.IsZero() && len(chunks) > 0 {
			liveStart = chunks[len(chunks)-1].EndTime
		}
		if liveChunk, ok := d.dvr.ActiveChunk(activePath, liveStart); ok {
			d.mu.Lock()
			pathChanged := !media.SamePath(d.livePreviewPath, activePath)
			refreshDue := pathChanged || d.lastLivePreviewAt.IsZero() || now.Sub(d.lastLivePreviewAt) >= livePreviewRefreshInterval
			if pathChanged {
				d.livePreviewPath = activePath
				d.liveSprite = localSprite{}
				d.liveWaveform = media.WaveformResult{}
				d.lastLivePreviewAt = time.Time{}
			}
			liveSp := d.liveSprite
			liveWf := d.liveWaveform
			d.mu.Unlock()

			if refreshDue && d.viewersActive() {
				needsBGWork = true
			}

			manifest = append(manifest, timelineChunkPayload{
				ID:                 liveChunk.ID,
				Filename:           liveChunk.Filename,
				StartTime:          liveChunk.StartTime.UTC(),
				EndTime:            liveChunk.EndTime.UTC(),
				DurationSec:        liveChunk.DurationSec,
				SizeBytes:          liveChunk.SizeBytes,
				SpriteFile:         liveSp.file,
				SpriteRev:          liveSp.rev,
				Live:               true,
				SpriteCols:         liveSp.cols,
				SpriteRows:         liveSp.rows,
				SpriteTileW:        liveSp.tileW,
				SpriteTileH:        liveSp.tileH,
				SpriteIntervalSec:  liveSp.intervalSec,
				SpriteFrames:       liveSp.frames,
				WaveformPeaks:      liveWf.PeaksBase64,
				WaveformIntervalMs: liveWf.IntervalMs,
			})
		}
	}

	var (
		hlsGens  []cloudstore.HLSGeneration
		mediaSeq int64
		discSeq  int64
		epoch    int64
	)
	if d.hls != nil {
		var segs []media.HLSSegment
		segs, mediaSeq, discSeq, epoch = d.hls.PlaylistSnapshot()
		hlsGens = packHLSGenerations(segs)
	}

	if err := d.postDVRTimeline(ctx, manifest, hlsGens, mediaSeq, discSeq, epoch); err != nil {
		d.logger.Warn("Failed to push DVR timeline manifest", "chunk_count", len(manifest), "hls_generations", len(hlsGens), "err", err)
		return
	}

	d.mu.Lock()
	d.lastChunkIDs = present
	for id := range d.spriteCache {
		if _, ok := present[id]; !ok {
			delete(d.spriteCache, id)
		}
	}
	for id := range d.spriteFailUntil {
		if _, ok := present[id]; !ok {
			delete(d.spriteFailUntil, id)
		}
	}
	for id := range d.waveformCache {
		if _, ok := present[id]; !ok {
			delete(d.waveformCache, id)
		}
	}
	for id := range d.waveformFailUntil {
		if _, ok := present[id]; !ok {
			delete(d.waveformFailUntil, id)
		}
	}
	d.mu.Unlock()

	if needsBGWork {
		d.triggerBGWork()
	}
}

func parseHLSSegmentSeq(gen, mediaFile string) (int, bool) {
	prefix := "seg-" + gen + "-"
	if !strings.HasPrefix(mediaFile, prefix) || !strings.HasSuffix(mediaFile, ".m4s") {
		return 0, false
	}
	numStr := strings.TrimSuffix(strings.TrimPrefix(mediaFile, prefix), ".m4s")
	n, err := strconv.Atoi(numStr)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func packHLSGenerations(segs []media.HLSSegment) []cloudstore.HLSGeneration {
	if len(segs) == 0 {
		return nil
	}
	var out []cloudstore.HLSGeneration
	prevSeq := -1
	for _, seg := range segs {
		seq, ok := parseHLSSegmentSeq(seg.Generation, seg.MediaFile)
		if !ok || seg.DurationSec <= 0 {
			continue
		}
		durMs := int(seg.DurationSec*1000 + 0.5)
		if durMs < 1 {
			durMs = 1
		}
		if len(out) == 0 || out[len(out)-1].ID != seg.Generation || seq != prevSeq+1 {
			out = append(out, cloudstore.HLSGeneration{
				ID:          seg.Generation,
				StartTime:   seg.StartTime.UTC(),
				FirstSeq:    seq,
				DurationsMs: []int{durMs},
			})
		} else {
			last := &out[len(out)-1]
			last.DurationsMs = append(last.DurationsMs, durMs)
		}
		prevSeq = seq
	}
	return out
}

func (d *Daemon) postDVRTimeline(ctx context.Context, chunks []timelineChunkPayload, hlsGens []cloudstore.HLSGeneration, mediaSeq, discSeq, epoch int64) error {
	var anns []cloudstore.DVRAnnotation
	var songs []cloudstore.DVRSongAnnotation
	if d.annotations != nil {
		anns = d.annotations.Snapshot()
		songs = d.annotations.SnapshotSongs()
	}
	payload, err := json.Marshal(struct {
		Chunks                   []timelineChunkPayload         `json:"chunks"`
		HLSGenerations           []cloudstore.HLSGeneration     `json:"hls_generations,omitempty"`
		HLSMediaSequence         int64                          `json:"hls_media_sequence,omitempty"`
		HLSDiscontinuitySequence int64                          `json:"hls_discontinuity_sequence,omitempty"`
		HLSPlaylistEpoch         int64                          `json:"hls_playlist_epoch,omitempty"`
		Annotations              []cloudstore.DVRAnnotation     `json:"annotations,omitempty"`
		Songs                    []cloudstore.DVRSongAnnotation `json:"songs,omitempty"`
	}{
		Chunks:                   chunks,
		HLSGenerations:           hlsGens,
		HLSMediaSequence:         mediaSeq,
		HLSDiscontinuitySequence: discSeq,
		HLSPlaylistEpoch:         epoch,
		Annotations:              anns,
		Songs:                    songs,
	})
	if err != nil {
		return err
	}
	sum := sha256.Sum256(payload)
	backstop := d.timelineResendBackstop
	if backstop <= 0 {
		backstop = defaultTimelineResendBackstop
	}
	d.mu.Lock()
	force := d.forceTimelineSync
	forceGen := d.forceTimelineGen
	unchanged := !d.lastTimelineSentAt.IsZero() && sum == d.lastTimelineHash && time.Since(d.lastTimelineSentAt) < backstop
	d.mu.Unlock()
	if unchanged && !force {
		return nil
	}
	var gzBuf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&gzBuf, gzip.BestSpeed)
	if err != nil {
		return err
	}
	if _, err := gz.Write(payload); err != nil {
		_ = gz.Close()
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/dvr/timeline", bytes.NewReader(gzBuf.Bytes()))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("X-Cab-Time", time.Now().UTC().Format(time.RFC3339Nano))

	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("timeline HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var reply struct {
		HasPendingWork bool `json:"has_pending_work"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&reply)
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	d.mu.Lock()
	d.lastTimelineHash = sum
	d.lastTimelineSentAt = time.Now()
	if d.forceTimelineGen == forceGen {
		d.forceTimelineSync = false
	}
	d.mu.Unlock()
	if reply.HasPendingWork {
		d.NotifyHeartbeat()
	}
	return nil
}
