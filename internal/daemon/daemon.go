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
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/gamedetect"
	"github.com/kevinmost/stream-cab/internal/media"
	"github.com/kevinmost/stream-cab/internal/obs"
	"github.com/kevinmost/stream-cab/internal/tunnel"
	"github.com/kevinmost/stream-cab/internal/updater"
	"github.com/kevinmost/stream-cab/internal/youtube"
)

const (
	defaultReleaseRepo         = "kevinmost/stream-cab"
	defaultUpdateRetryCooldown = 5 * time.Minute
	defaultDVRChunkInterval    = 5 * time.Minute
	defaultCachePruneInterval  = 6 * time.Hour
	// defaultClipCacheMaxAge is a backstop. reconcileClips deletes clips when they expire.
	defaultClipCacheMaxAge     = (cloudstore.MaxClipRetentionDays + 2) * 24 * time.Hour
	spriteFailureCooldown      = 10 * time.Minute
	livePreviewRefreshInterval  = 25 * time.Second
	hlsSyncDebounceInterval     = 4 * time.Second
	hlsSyncIdleDebounceInterval = 30 * time.Second
	hlsBackfillBatchSize        = 2
	hlsTailBackoffInitial      = 2 * time.Second
	hlsTailBackoffMax          = 30 * time.Second
	bgWorkPollInterval            = 20 * time.Second
	defaultTimelineResendBackstop = 5 * time.Minute
	thumbBackfillBatch            = 4
	clipEndTolerance           = 2 * time.Second
	maxHLSInternalGap          = 6 * time.Second
	defaultProgressRetryBase   = 500 * time.Millisecond
	maxProgressReportRetries   = 5
	inflightWorkFilename       = "inflight-work.json"
	progressReportInterval     = 1500 * time.Millisecond
	// gameDetectInterval is how often the screen is checked, which sets song range precision.
	gameDetectInterval = time.Second
	// gameOCRInterval is how often player tags and results are read, which is much slower.
	gameOCRInterval              = 3 * time.Second
	gameOCRTimeout               = 15 * time.Second
	gameFrameWidth               = 1920
	gameFrameHeight              = 1080
	notRecordingSamplesToEndSong = 3
	gameDetectSyncCooldown       = 15 * time.Second
	restartCommandType           = "restart"
	restartDoneReportTimeout     = time.Second
	splitUnsupportedErrMsg       = "OBS Automatic File Splitting is not enabled (apply the recommended settings on the arcade's admin page, or enable Advanced → Recording → MKV + Automatic File Splitting in OBS)"
)

// OBSController abstracts the local OBS WebSocket client for testing.
type OBSController interface {
	Status() obs.Status
	StartRecord(ctx context.Context) error
	SplitRecordFile(ctx context.Context) (string, error)
}

// gameSampleState carries game detection state from one sample to the next.
type gameSampleState struct {
	lastScreen gamedetect.Screen
	lastOCRAt  time.Time
	// The latest Song Select choice, read once Song Select closes.
	selectedAt      time.Time
	selectedTitle   image.Image
	selectedPlayers []gamedetect.DetectedSongPlayer
	// selectedOnlyChart is set while the highlighted song has just one chart.
	selectedOnlyChart string
}

type obsSourceCapturer interface {
	GetSourceScreenshot(ctx context.Context, sourceName string, width, height int) ([]byte, error)
}

// Config configures the outbound Windows Cab Daemon.
type Config struct {
	ServerURL        string
	CabToken         string
	DataDir          string
	DaemonVersion    string
	ReleaseRepo      string
	UploadWorkers    int
	DVRChunkInterval time.Duration
	// ManualRecording leaves recording to whoever uses OBS, until an admin turns "Keep recording" on.
	ManualRecording bool
	// DiskUsage reads a drive's free space. Nil uses the operating system.
	DiskUsage           func(dir string) (media.DiskUsage, error)
	HTTPClient          *http.Client
	UploadHTTPClient    *http.Client
	Logger              *slog.Logger
	OCREngine           gamedetect.OCREngine
	ApplyUpdate         func(ctx context.Context, repo, targetTag string) error
	OnUpdated           func(targetTag string)
	OnHeartbeatOK       func()
	IsBlockedVersion    func(tag string) bool
	UpdateRetryCooldown time.Duration
	// PrepareRestart does every step of a restart that can fail. The daemon keeps running
	// unless it succeeds, after which finish is called once. Nil refuses restart commands.
	PrepareRestart func() (finish func(), err error)
}

type localSprite struct {
	file        string
	rev         string
	cols        int
	rows        int
	tileW       int
	tileH       int
	intervalSec int
	frames      int
}

// Daemon runs on the Windows OBS PC, communicating exclusively outbound via HTTPS to the server.
// It holds zero Google OAuth secrets or player refresh tokens.
type Daemon struct {
	cfg         Config
	obs         OBSController
	dvr         *media.DVRManager
	hls         *media.HLSManager
	uploader    *youtube.Uploader
	http        *http.Client
	uploadHTTP  *http.Client
	logger      *slog.Logger
	ocr         gamedetect.OCREngine
	annotations *gamedetect.AnnotationTracker
	// notRecordingSamples counts consecutive detection samples with OBS not recording.
	notRecordingSamples int
	// gameSample is only used by the game detection loop.
	gameSample gameSampleState
	// gameOCRMu allows one background OCR read at a time.
	gameOCRMu sync.Mutex
	// gameReads tracks background OCR reads.
	gameReads sync.WaitGroup

	syncMu     sync.Mutex
	inflightMu sync.Mutex
	controlMu  sync.Mutex // one change of OBS settings at a time

	progressRetryBase      time.Duration
	timelineResendBackstop time.Duration

	mu                 sync.Mutex
	spriteCache        map[string]localSprite
	spriteFailUntil    map[string]time.Time
	waveformCache      map[string]media.WaveformResult
	waveformFailUntil  map[string]time.Time
	lastChunkIDs       map[string]struct{}
	lastTimelineHash   [32]byte
	lastTimelineSentAt time.Time
	liveSprite         localSprite
	liveWaveform       media.WaveformResult
	livePreviewPath    string
	lastLivePreviewAt  time.Time
	lastHLSSyncTrigger time.Time
	activeClips        map[string]struct{}
	activeJobs         map[string]struct{}
	uploadingClips     map[string]int // running upload jobs per clip
	activeCmds         map[string]struct{}
	splitSupported     bool
	recordingError     string
	gameType           string
	obsCaptureSource   string
	lowBitratePreview  bool
	hasViewers         bool
	lastAnnotationSync time.Time
	annotationsDirty   bool
	lastSplitAt        time.Time
	wasRecording       bool
	remote             remoteSettings
	splitMinutes       int
	keepRecording      bool
	storage            *cloudstore.CabStorage // nil until first measured
	updating             bool                   // set while a version update or restart is progress; no new work starts
	nextUpdateAttempt    time.Time
	blockedVersionLogged string
	heartbeatOKOnce      sync.Once
	uploadSem            chan struct{}
	extractSem           chan struct{}
	syncTrigger          chan struct{}
	bgWorkTrigger        chan struct{}
}

// New constructs an outbound Cab Daemon.
func New(cfg Config, obsCtrl OBSController, dvr *media.DVRManager, uploader *youtube.Uploader) *Daemon {
	if cfg.UploadWorkers < 1 {
		cfg.UploadWorkers = 2
	}
	if strings.TrimSpace(cfg.ReleaseRepo) == "" {
		cfg.ReleaseRepo = defaultReleaseRepo
	}
	if cfg.UpdateRetryCooldown <= 0 {
		cfg.UpdateRetryCooldown = defaultUpdateRetryCooldown
	}
	if cfg.DVRChunkInterval <= 0 {
		cfg.DVRChunkInterval = defaultDVRChunkInterval
	}
	if cfg.DiskUsage == nil {
		cfg.DiskUsage = media.DiskUsageOf
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	uploadClient := cfg.UploadHTTPClient
	if uploadClient == nil {
		if cfg.HTTPClient != nil {
			uploadClient = cfg.HTTPClient
		} else {
			var rt http.RoundTripper = http.DefaultTransport
			if tr, ok := http.DefaultTransport.(*http.Transport); ok {
				rt = tr.Clone()
			}
			uploadClient = &http.Client{
				Transport: rt,
				Timeout:   0,
			}
		}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	cfg.ServerURL = strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	ocrEngine := cfg.OCREngine
	if ocrEngine == nil {
		ocrEngine = gamedetect.NewSystemOCR()
	}
	annPath := ""
	if strings.TrimSpace(cfg.DataDir) != "" {
		annPath = filepath.Join(cfg.DataDir, "annotations.json")
	}

	annotations := gamedetect.NewAnnotationTracker(annPath)
	annotations.Warn = logger.Warn

	var hlsMgr *media.HLSManager
	if dvr != nil {
		hlsMgr = media.NewHLSManager(dvr)
	}

	d := &Daemon{
		cfg:               cfg,
		obs:               obsCtrl,
		dvr:               dvr,
		hls:               hlsMgr,
		uploader:          uploader,
		http:              client,
		uploadHTTP:        uploadClient,
		logger:            logger,
		ocr:               ocrEngine,
		annotations:       annotations,
		spriteCache:       make(map[string]localSprite),
		spriteFailUntil:   make(map[string]time.Time),
		waveformCache:     make(map[string]media.WaveformResult),
		waveformFailUntil: make(map[string]time.Time),
		activeClips:       make(map[string]struct{}),
		activeJobs:        make(map[string]struct{}),
		uploadingClips:    make(map[string]int),
		splitMinutes:      max(1, int(cfg.DVRChunkInterval/time.Minute)),
		keepRecording:     !cfg.ManualRecording,
		activeCmds:        make(map[string]struct{}),
		splitSupported:    true,
		hasViewers:        true,
		progressRetryBase: defaultProgressRetryBase,
		uploadSem:         make(chan struct{}, cfg.UploadWorkers),
		extractSem:        make(chan struct{}, cfg.UploadWorkers),
		syncTrigger:       make(chan struct{}, 1),
		bgWorkTrigger:     make(chan struct{}, 1),
	}
	d.loadRemoteSettings()
	return d
}

// NotifyDVRChanged wakes up the DVR sync loop immediately (e.g., when a recording chunk closes).
func (d *Daemon) NotifyDVRChanged() {
	select {
	case d.syncTrigger <- struct{}{}:
	default:
	}
}

func (d *Daemon) triggerBGWork() {
	select {
	case d.bgWorkTrigger <- struct{}{}:
	default:
	}
}

// Run starts the outbound cab tunnel, live HLS tailer, DVR sync loop, background backfill/thumb
// worker, auto-split loop, game detection loop, cache pruning, and adaptive heartbeat loop until
// ctx is canceled.
func (d *Daemon) Run(ctx context.Context) {
	defer func() {
		if d.hls != nil {
			d.hls.FlushState()
		}
		if c, ok := d.ocr.(io.Closer); ok {
			_ = c.Close()
		}
	}()
	if d.dvr != nil {
		d.dvr.PruneCaches(defaultClipCacheMaxAge)
	}
	go d.recoverInflightWork(ctx)
	go d.newTunnelClient().Run(ctx)
	go d.liveHLSLoop(ctx)
	go d.dvrSyncLoop(ctx)
	go d.dvrBackfillAndThumbLoop(ctx)
	go d.autoSplitLoop(ctx)
	go d.gameDetectionLoop(ctx)
	go d.reconcileClipsLoop(ctx)

	go func() {
		ticker := time.NewTicker(defaultCachePruneInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if d.dvr != nil {
					d.dvr.PruneCaches(defaultClipCacheMaxAge)
				}
				if d.hls != nil {
					d.hls.Prune()
				}
			}
		}
	}()

	pollEvery := 5 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		next, err := d.PollOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			d.logger.Warn("Heartbeat failed", "err", err)
			pollEvery = 10 * time.Second
		} else if next > 0 {
			pollEvery = next
		}

		t := time.NewTimer(pollEvery)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func (d *Daemon) getLowBitratePreview() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lowBitratePreview
}

func (d *Daemon) viewersActive() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.hasViewers
}

func (d *Daemon) resolveActiveRecordPath(ctx context.Context, st obs.Status) string {
	if !st.Connected || !st.RecordingActive {
		return ""
	}
	if p := strings.TrimSpace(st.CurrentRecordPath); p != "" {
		return p
	}
	if d.dvr != nil {
		return d.dvr.GuessActiveRecording(ctx)
	}
	return ""
}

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
func (d *Daemon) newTunnelClient() *tunnel.Client {
	roots := map[string]tunnel.Root{}
	if d.dvr != nil {
		// The recording directory can be the user's general Videos folder, so only serve video.
		roots[tunnel.RootDVR] = tunnel.Root{Dir: d.dvr.Dir, Allow: media.IsVideoFile}
		roots[tunnel.RootClips] = tunnel.Root{Dir: d.dvr.ClipsDir}
		roots[tunnel.RootSprites] = tunnel.Root{Dir: d.dvr.SpritesDir}
		roots[tunnel.RootHLS] = tunnel.Root{Dir: d.dvr.HLSDir}
	}
	return tunnel.NewClient(tunnel.ClientConfig{
		ServerURL: d.cfg.ServerURL,
		Token:     d.cfg.CabToken,
		Roots:     roots,
		Logger:    d.logger,
	})
}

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
	ticker := time.NewTicker(gameDetectInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.sampleGameDetection(ctx, time.Now().UTC())
		}
	}
}

func (d *Daemon) flushAnnotationsIfDue(now time.Time) {
	d.mu.Lock()
	shouldSync := d.annotationsDirty && (d.lastAnnotationSync.IsZero() || now.Sub(d.lastAnnotationSync) >= gameDetectSyncCooldown)
	if shouldSync {
		d.annotationsDirty = false
		d.lastAnnotationSync = now
	}
	d.mu.Unlock()
	if shouldSync {
		d.NotifyDVRChanged()
	}
}

func (d *Daemon) sampleGameDetection(ctx context.Context, now time.Time) {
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
	full := false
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
		return
	}
	screen := det.Screen(frame)
	if d.annotations.RecordScreen(now, screen) {
		d.markAnnotationsDirty()
	}

	if screen == gamedetect.ScreenStage {
		d.annotations.RecordStageLayout(det.IsDoubles(frame))
	}
	if screen == gamedetect.ScreenPlayResult && full && d.annotations.RecordPlayResult(now, det.ReadPlayResult(frame)) {
		d.markAnnotationsDirty()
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

	if !full || d.annotations.InBasicMode(now) || now.Sub(g.lastOCRAt) < gameOCRInterval {
		return
	}
	switch screen {
	case gamedetect.ScreenSongSelect, gamedetect.ScreenResult, gamedetect.ScreenPlayResult:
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
			d.markAnnotationsDirty()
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
	if !errors.Is(err, gamedetect.ErrOCRUnavailable) {
		d.logger.Debug("Game OCR failed", "err", err)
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
	closedPath, err := d.obs.SplitRecordFile(ctx)
	if err != nil {
		if ctx.Err() == nil {
			obsSt := d.obs.Status()
			if obsSt.Connected && obsSt.RecordingActive {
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
	unchanged := !d.lastTimelineSentAt.IsZero() && sum == d.lastTimelineHash && time.Since(d.lastTimelineSentAt) < backstop
	d.mu.Unlock()
	if unchanged {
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

	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("timeline HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	d.mu.Lock()
	d.lastTimelineHash = sum
	d.lastTimelineSentAt = time.Now()
	d.mu.Unlock()
	return nil
}

type heartbeatResponse struct {
	CabID             string `json:"cab_id"`
	CabName           string `json:"cab_name"`
	GameType          string `json:"game_type"`
	OBSCaptureSource  string `json:"obs_capture_source"`
	LowBitratePreview bool   `json:"low_bitrate_preview"`
	// Zero or nil if no admin has set a value.
	LiveRetentionHours int                  `json:"live_retention_hours"`
	SplitMinutes       int                  `json:"split_minutes"`
	KeepRecording      *bool                `json:"keep_recording"`
	DeleteClipIDs      []string             `json:"delete_clip_ids"`
	NextPollSec        int                  `json:"next_poll_sec"`
	HasViewers         *bool                `json:"has_viewers"`
	ServerVersion      string               `json:"server_version"`
	DesiredVersion     string               `json:"desired_version"`
	ReleaseRepo        string               `json:"release_repo"`
	PendingCommands    []cloudstore.Command `json:"pending_commands"`
	PendingClips       []cloudstore.Clip    `json:"pending_clips"`
	PendingJobs        []cloudstore.Job     `json:"pending_jobs"`
}

// PollOnce sends one heartbeat to Cloud Run and dispatches any pending commands, clip extractions, or YouTube upload jobs.
func (d *Daemon) PollOnce(ctx context.Context) (time.Duration, error) {
	var obsSt obs.Status
	if d.obs != nil {
		obsSt = d.obs.Status()
	}
	var dvrStats media.DVRStats
	var retentionHours int
	if d.dvr != nil {
		dvrStats = d.dvr.Stats(ctx, d.resolveActiveRecordPath(ctx, obsSt))
		retentionHours = int(d.dvr.ConfiguredRetention() / time.Hour)
		if retentionHours < 1 && d.dvr.ConfiguredRetention() > 0 {
			retentionHours = 1
		}
	}

	if d.hls != nil {
		segs := d.hls.Segments()
		if len(segs) > 0 {
			first := segs[0].StartTime
			lastSeg := segs[len(segs)-1]
			last := lastSeg.StartTime.Add(time.Duration(lastSeg.DurationSec * float64(time.Second)))
			if hlsSpan := last.Sub(first).Seconds(); hlsSpan > dvrStats.TotalSpanSec {
				dvrStats.TotalSpanSec = hlsSpan
			}
		}
	}

	d.mu.Lock()
	if obsSt.Connected && obsSt.ProfileChecked && obsSt.RecordingActive && obsSt.SplitConfigOK && obsSt.ConfigWarning == "" && !d.wasRecording {
		d.recordingError = ""
		d.splitSupported = true
	}
	splitSupported := d.splitSupported
	recordingError := d.recordingError
	d.mu.Unlock()

	if obsSt.Connected && obsSt.ProfileChecked {
		if !obsSt.SplitConfigOK {
			splitSupported = false
		}
		if obsSt.ConfigWarning != "" {
			recordingError = obsSt.ConfigWarning
		}
	}
	if obsSt.Connected && !obsSt.RecordingActive && obsSt.Error != "" {
		if recordingError == "" {
			recordingError = obsSt.Error
		} else if !strings.Contains(recordingError, obsSt.Error) {
			recordingError = obsSt.Error + "; " + recordingError
		}
	}

	hbPayload := cloudstore.CabHeartbeat{
		OBSConnected:      obsSt.Connected,
		RecordingActive:   obsSt.RecordingActive,
		SplitSupported:    splitSupported,
		RecordingError:    recordingError,
		DVRRetentionHours: retentionHours,
		DVRChunkCount:     dvrStats.ChunkCount,
		DVRSpanSec:        dvrStats.TotalSpanSec,
		OBSVersion:        obsSt.OBSVersion,
		DaemonVersion:     d.cfg.DaemonVersion,
		OBSSources:        obsSt.InputSources,
		Report:            d.cabReport(obsSt),
		SeenAt:            time.Now().UTC(),
	}
	payload, err := json.Marshal(hbPayload)
	if err != nil {
		return 0, fmt.Errorf("marshal heartbeat: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/heartbeat", bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return 0, fmt.Errorf("heartbeat HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	var hb heartbeatResponse
	if err := json.NewDecoder(resp.Body).Decode(&hb); err != nil {
		return 0, err
	}
	d.heartbeatOKOnce.Do(func() {
		if d.cfg.OnHeartbeatOK != nil {
			d.cfg.OnHeartbeatOK()
		}
	})

	d.mu.Lock()
	d.gameType = strings.TrimSpace(strings.ToLower(hb.GameType))
	d.obsCaptureSource = strings.TrimSpace(hb.OBSCaptureSource)
	d.lowBitratePreview = hb.LowBitratePreview
	wokeViewers := false
	if hb.HasViewers != nil {
		if !d.hasViewers && *hb.HasViewers {
			wokeViewers = true
		}
		d.hasViewers = *hb.HasViewers
	}
	d.mu.Unlock()
	if wokeViewers {
		d.NotifyDVRChanged()
		d.triggerBGWork()
	}

	if serverRepo := strings.TrimSpace(hb.ReleaseRepo); serverRepo != "" && serverRepo != d.cfg.ReleaseRepo {
		d.logger.Warn("Ignoring server-supplied release_repo that differs from local config",
			"server_repo", serverRepo,
			"local_repo", d.cfg.ReleaseRepo,
		)
	}

	d.applyRemoteSettings(ctx, hb)
	d.deleteClips(hb.DeleteClipIDs)

	versionMismatch := d.cfg.ApplyUpdate != nil && updater.IsValidTag(hb.DesiredVersion) && hb.DesiredVersion != d.cfg.DaemonVersion
	if versionMismatch {
		if d.cfg.IsBlockedVersion != nil && d.cfg.IsBlockedVersion(hb.DesiredVersion) {
			d.mu.Lock()
			firstLog := d.blockedVersionLogged != hb.DesiredVersion
			d.blockedVersionLogged = hb.DesiredVersion
			d.mu.Unlock()
			if firstLog {
				d.logger.Warn("Skipping previously rolled-back daemon version; continuing normal work",
					"current_version", d.cfg.DaemonVersion,
					"blocked_version", hb.DesiredVersion,
				)
			}
		} else {
			d.maybeStartUpdate(ctx, hb.DesiredVersion)
		}
	}

	d.mu.Lock()
	updating := d.updating
	d.mu.Unlock()

	if !updating {
		// Prioritize restart commands so accepted restarts synchronously set d.updating
		// before other work in the same heartbeat can start.
		for _, cmd := range hb.PendingCommands {
			if cmd.Type == restartCommandType {
				d.dispatchCommand(ctx, cmd)
			}
		}
		d.mu.Lock()
		updating = d.updating
		d.mu.Unlock()
	}
	if !updating {
		for _, cmd := range hb.PendingCommands {
			if cmd.Type != restartCommandType {
				d.dispatchCommand(ctx, cmd)
			}
		}
		for _, clip := range hb.PendingClips {
			d.dispatchClip(ctx, clip)
		}
		for _, job := range hb.PendingJobs {
			d.dispatchJob(ctx, job)
		}
	}

	sec := hb.NextPollSec
	if sec < 1 {
		sec = 10
	}
	return time.Duration(sec) * time.Second, nil
}

func (d *Daemon) maybeStartUpdate(ctx context.Context, targetTag string) {
	d.mu.Lock()
	if d.updating {
		d.mu.Unlock()
		return
	}
	now := time.Now()
	if !d.nextUpdateAttempt.IsZero() && now.Before(d.nextUpdateAttempt) {
		d.mu.Unlock()
		return
	}
	if len(d.activeJobs) > 0 || len(d.activeClips) > 0 || len(d.activeCmds) > 0 {
		activeJobs := len(d.activeJobs)
		activeClips := len(d.activeClips)
		activeCmds := len(d.activeCmds)
		d.mu.Unlock()
		d.logger.Info("Deferring daemon version sync until active work finishes",
			"current_version", d.cfg.DaemonVersion,
			"target_version", targetTag,
			"active_jobs", activeJobs,
			"active_clips", activeClips,
			"active_cmds", activeCmds,
		)
		return
	}
	d.updating = true
	d.mu.Unlock()

	repo := d.cfg.ReleaseRepo
	d.logger.Info("Starting server-directed daemon update",
		"current_version", d.cfg.DaemonVersion,
		"target_version", targetTag,
		"repo", repo,
	)

	go func() {
		updateCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		err := d.cfg.ApplyUpdate(updateCtx, repo, targetTag)
		if err != nil {
			d.logger.Warn("Server-directed daemon update failed; will retry after cooldown",
				"current_version", d.cfg.DaemonVersion,
				"target_version", targetTag,
				"cooldown", d.cfg.UpdateRetryCooldown.String(),
				"err", err,
			)
			d.mu.Lock()
			d.nextUpdateAttempt = time.Now().Add(d.cfg.UpdateRetryCooldown)
			d.updating = false
			d.mu.Unlock()
			return
		}
		d.logger.Info("Updated daemon to match Cloud Run server version",
			"from_version", d.cfg.DaemonVersion,
			"to_version", targetTag,
		)
		if d.cfg.OnUpdated != nil {
			d.cfg.OnUpdated(targetTag)
		}
	}()
}

func (d *Daemon) dispatchCommand(ctx context.Context, cmd cloudstore.Command) {
	d.mu.Lock()
	if _, running := d.activeCmds[cmd.ID]; running || d.updating {
		d.mu.Unlock()
		return
	}
	run := func() { d.executeCommand(ctx, cmd) }
	if cmd.Type == restartCommandType {
		// Decided before the lock is released so nothing else in this heartbeat can start.
		if refusal := d.restartRefusalLocked(); refusal != "" {
			run = func() {
				d.logger.Warn("Refused restart command", "cmd_id", cmd.ID, "reason", refusal)
				_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandFailed, refusal, refusal)
			}
		} else {
			d.updating = true
			run = func() { d.executeRestart(ctx, cmd) }
		}
	}
	d.activeCmds[cmd.ID] = struct{}{}
	d.mu.Unlock()

	go func() {
		defer func() {
			d.mu.Lock()
			delete(d.activeCmds, cmd.ID)
			d.mu.Unlock()
		}()
		run()
	}()
}

// restartRefusalLocked returns why a restart cannot start now, or "" if it can.
// The caller holds d.mu and has not yet added the restart to activeCmds.
func (d *Daemon) restartRefusalLocked() string {
	if d.cfg.PrepareRestart == nil {
		return "This cab daemon cannot restart itself."
	}
	if len(d.activeCmds) > 0 || len(d.activeClips) > 0 || len(d.activeJobs) > 0 {
		return fmt.Sprintf("Cab is busy; restart again when its work finishes (active commands: %d, clips: %d, upload jobs: %d).",
			len(d.activeCmds), len(d.activeClips), len(d.activeJobs))
	}
	return ""
}

// executeRestart runs an accepted restart command. d.updating is already set, and is
// cleared only if the daemon is going to keep running.
func (d *Daemon) executeRestart(ctx context.Context, cmd cloudstore.Command) {
	resume := func() {
		d.mu.Lock()
		d.updating = false
		d.mu.Unlock()
	}

	// The server must record the command as running, or it would be delivered again after the restart.
	if err := d.reportCommand(ctx, cmd.ID, cloudstore.CommandRunning, "Preparing to restart the cab daemon…", ""); err != nil {
		d.logger.Warn("Not restarting: server did not accept the running report", "cmd_id", cmd.ID, "err", err)
		resume()
		return
	}

	finish, err := d.cfg.PrepareRestart()
	if err != nil {
		d.logger.Warn("Restart preparation failed; daemon keeps running", "cmd_id", cmd.ID, "err", err)
		resume()
		errMsg := "Restart failed: " + err.Error()
		_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandFailed, errMsg, errMsg)
		return
	}

	d.logger.Info("Restarting on server command", "cmd_id", cmd.ID, "requested_by_sub", cmd.RequestedBySub)
	reportCtx, cancel := context.WithTimeout(ctx, restartDoneReportTimeout)
	defer cancel()
	_ = d.reportCommand(reportCtx, cmd.ID, cloudstore.CommandDone, "Restart started; the cab daemon should reconnect shortly.", "")
	finish()
}

func (d *Daemon) executeCommand(ctx context.Context, cmd cloudstore.Command) {
	if cmd.Type == "test_detection" {
		_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandRunning, "Capturing live OBS source frame…", "")
		d.mu.Lock()
		gameType := d.gameType
		sourceName := d.obsCaptureSource
		d.mu.Unlock()
		if gameType == "" || sourceName == "" {
			errMsg := "Game profile or OBS capture source is not configured."
			_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandFailed, errMsg, errMsg)
			return
		}
		res, err := d.testGameDetection(ctx, gameType, sourceName)
		if err != nil {
			d.logger.Warn("test_detection failed", "cmd_id", cmd.ID, "err", err)
			_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandFailed, err.Error(), err.Error())
			return
		}
		resBytes, _ := json.Marshal(res)
		detail := "No AMPass tags detected on the current frame (make sure Song Select, Stage Result, or Play Result is visible)."
		if res.Screen == gamedetect.ScreenStage {
			detail = "Song in progress (STAGE indicator found)."
		} else if res.Screen == gamedetect.ScreenDemo {
			detail = "Demo play found. Demos are not recorded as songs."
		} else if res.Screen == gamedetect.ScreenBasicSelect || res.Screen == gamedetect.ScreenBasicResult {
			detail = "Basic Mode found (no player names). The timeline shows when it was played, but not the songs."
		} else if res.Screen == gamedetect.ScreenFail {
			detail = "Fail screen found."
		}
		if len(res.Tags) > 0 {
			detail = "Detected: " + strings.Join(res.Tags, ", ")
		}
		if res.Song != nil && (res.Song.Title != "" || len(res.Song.Players) > 0) {
			parts := make([]string, 0, len(res.Song.Players))
			for _, p := range res.Song.Players {
				var segs []string
				if p.Chart != "" {
					segs = append(segs, p.Chart)
				}
				if p.Score > 0 {
					segs = append(segs, gamedetect.FormatResultShort(p.Score, p.Plate))
					if !p.HasPlate {
						segs = append(segs, "no plate")
					}
				}
				if len(segs) > 0 {
					parts = append(parts, strings.Join(segs, " "))
				}
			}
			songSummary := res.Song.Title
			if len(parts) > 0 {
				if songSummary != "" {
					songSummary += " (" + strings.Join(parts, " / ") + ")"
				} else {
					songSummary = strings.Join(parts, " / ")
				}
			}
			if len(res.Tags) > 0 {
				detail += " · Song: " + songSummary
			} else {
				detail = "Detected song: " + songSummary
			}
		}
		_ = d.reportCommandWithResult(ctx, cmd.ID, cloudstore.CommandDone, detail, "", string(resBytes))
		return
	}

	if cmd.Type == configureOBSCommandType {
		d.executeConfigureOBS(ctx, cmd)
		return
	}

	if cmd.Type != "split_now" {
		d.logger.Warn("Unsupported command type received", "cmd_id", cmd.ID, "type", cmd.Type, "requested_by_sub", cmd.RequestedBySub)
		errMsg := "Unsupported command type: " + cmd.Type
		_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandFailed, errMsg, errMsg)
		return
	}

	_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandRunning, "Splitting active OBS recording chunk…", "")
	d.logger.Info("Executing split_now command", "cmd_id", cmd.ID, "requested_by_sub", cmd.RequestedBySub)

	closedPath, err := d.splitActiveChunk(ctx)
	if err != nil {
		d.logger.Warn("split_now command failed", "cmd_id", cmd.ID, "err", err)
		_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandFailed, err.Error(), err.Error())
		return
	}

	select {
	case <-ctx.Done():
		return
	case <-time.After(400 * time.Millisecond):
	}

	_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandRunning, "Generating 5-second timeline thumbnails…", "")
	d.SyncDVR(ctx)
	d.logger.Info("split_now command completed", "cmd_id", cmd.ID, "closed_path", closedPath)
	_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandDone, "Live chunk flushed to timeline.", "")
}

func (d *Daemon) reportCommand(ctx context.Context, cmdID string, status cloudstore.CommandStatus, statusDetail, errMsg string) error {
	return d.reportCommandWithResult(ctx, cmdID, status, statusDetail, errMsg, "")
}

func (d *Daemon) reportCommandWithResult(ctx context.Context, cmdID string, status cloudstore.CommandStatus, statusDetail, errMsg, resultJSON string) error {
	body := map[string]any{
		"status":        status,
		"status_detail": statusDetail,
		"error_message": errMsg,
	}
	if resultJSON != "" {
		body["result_json"] = resultJSON
	}
	payload, err := json.Marshal(body)
	if err != nil {
		d.logger.Warn("Failed to marshal command status report", "cmd_id", cmdID, "status", status, "err", err)
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/commands/"+cmdID+"/result", bytes.NewReader(payload))
	if err != nil {
		d.logger.Warn("Failed to build command status request", "cmd_id", cmdID, "status", status, "err", err)
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.http.Do(req)
	if err != nil {
		d.logger.Warn("Failed to report command status", "cmd_id", cmdID, "status", status, "err", err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		bodyStr := strings.TrimSpace(string(msg))
		d.logger.Warn("Server rejected command status report",
			"cmd_id", cmdID,
			"status", status,
			"http_status", resp.StatusCode,
			"body", bodyStr,
		)
		return fmt.Errorf("report command HTTP %d: %s", resp.StatusCode, bodyStr)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (d *Daemon) dispatchClip(ctx context.Context, clip cloudstore.Clip) {
	d.mu.Lock()
	if _, running := d.activeClips[clip.ID]; running || d.updating {
		d.mu.Unlock()
		return
	}
	d.activeClips[clip.ID] = struct{}{}
	d.mu.Unlock()

	go func() {
		defer func() {
			d.mu.Lock()
			delete(d.activeClips, clip.ID)
			d.mu.Unlock()
		}()

		select {
		case d.extractSem <- struct{}{}:
			defer func() { <-d.extractSem }()
		case <-ctx.Done():
			return
		}
		d.executeClip(ctx, clip)
	}()
}

type clipClaimResponse struct {
	ClipID    string    `json:"clip_id"`
	StartTime time.Time `json:"start_time"`
	EndTime   time.Time `json:"end_time"`
	Title     string    `json:"title"`
	// ThumbnailAt is when to take the thumbnail. It is zero if the clip shows no results screen.
	ThumbnailAt time.Time `json:"thumbnail_at"`
}

// thumbnailOffsetSec returns the thumbnail's position in the extracted clip, or 0 if the server
// did not pick one. It counts back from the end, because extraction moves the start to a keyframe.
func (c clipClaimResponse) thumbnailOffsetSec(durationSec float64) float64 {
	if c.ThumbnailAt.IsZero() {
		return 0
	}
	return max(0, durationSec-c.EndTime.Sub(c.ThumbnailAt).Seconds())
}

func latestFinalizedChunkEnd(chunks []media.DVRChunk) time.Time {
	var latest time.Time
	for _, ch := range chunks {
		if ch.EndTime.After(latest) {
			latest = ch.EndTime
		}
	}
	return latest
}

type httpStatusError struct {
	op         string
	statusCode int
	body       string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("%s HTTP %d: %s", e.op, e.statusCode, e.body)
}

func isRetryableProgressError(err error) bool {
	if err == nil {
		return false
	}
	var statusErr *httpStatusError
	if errors.As(err, &statusErr) {
		if statusErr.statusCode >= 400 && statusErr.statusCode < 500 {
			return statusErr.statusCode == http.StatusRequestTimeout || statusErr.statusCode == http.StatusTooManyRequests
		}
		return statusErr.statusCode >= 500
	}
	return true
}

func shouldRemoveInflight(err error) bool {
	if err == nil {
		return true
	}
	var statusErr *httpStatusError
	if errors.As(err, &statusErr) {
		return statusErr.statusCode == http.StatusNotFound || statusErr.statusCode == http.StatusConflict
	}
	return false
}

func (d *Daemon) reportWithRetry(ctx context.Context, kind, id string, fields map[string]any, send func(context.Context, string, map[string]any) error) error {
	base := d.progressRetryBase
	if base <= 0 {
		base = defaultProgressRetryBase
	}
	var lastErr error
	for attempt := 0; attempt <= maxProgressReportRetries; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := send(ctx, id, fields)
		if err == nil {
			return nil
		}
		lastErr = err
		if !isRetryableProgressError(err) || attempt == maxProgressReportRetries {
			break
		}
		t := time.NewTimer(base << attempt)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
	d.logger.Warn("Giving up on terminal "+kind+" progress report",
		kind+"_id", id,
		"status", fields["status"],
		"err", lastErr,
	)
	return lastErr
}

func (d *Daemon) reportClipProgressWithRetry(ctx context.Context, clipID string, fields map[string]any) error {
	return d.reportWithRetry(ctx, "clip", clipID, fields, d.reportClipProgress)
}

func (d *Daemon) reportJobProgressWithRetry(ctx context.Context, jobID string, fields map[string]any) error {
	return d.reportWithRetry(ctx, "job", jobID, fields, d.reportProgress)
}

type inflightWorkState struct {
	Clips []string `json:"clips,omitempty"`
	Jobs  []string `json:"jobs,omitempty"`
}

func (d *Daemon) inflightPath() string {
	dir := strings.TrimSpace(d.cfg.DataDir)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, inflightWorkFilename)
}

func (d *Daemon) loadInflightWorkLocked() inflightWorkState {
	path := d.inflightPath()
	if path == "" {
		return inflightWorkState{}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			d.logger.Warn("Failed to read inflight work file", "path", path, "err", err)
		}
		return inflightWorkState{}
	}
	var state inflightWorkState
	if err := json.Unmarshal(raw, &state); err != nil {
		d.logger.Warn("Failed to parse inflight work file", "path", path, "err", err)
		return inflightWorkState{}
	}
	return state
}

func (d *Daemon) saveInflightWorkLocked(state inflightWorkState) {
	path := d.inflightPath()
	if path == "" {
		return
	}
	if len(state.Clips) == 0 && len(state.Jobs) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			d.logger.Warn("Failed to remove empty inflight work file", "path", path, "err", err)
		}
		return
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		d.logger.Warn("Failed to create data dir for inflight work file", "dir", dir, "err", err)
		return
	}
	data, err := json.Marshal(state)
	if err != nil {
		d.logger.Warn("Failed to marshal inflight work state", "path", path, "err", err)
		return
	}
	tmp, err := os.CreateTemp(dir, ".inflight-work-*.tmp")
	if err != nil {
		d.logger.Warn("Failed to create temp inflight work file", "dir", dir, "err", err)
		return
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = os.Remove(tmpPath)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		d.logger.Warn("Failed to write temp inflight work file", "path", tmpPath, "err", err)
		return
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		d.logger.Warn("Failed to sync temp inflight work file", "path", tmpPath, "err", err)
		return
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		d.logger.Warn("Failed to close temp inflight work file", "path", tmpPath, "err", err)
		return
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		d.logger.Warn("Failed to replace inflight work file", "path", path, "err", err)
	}
}

func (d *Daemon) recordInflightClip(clipID string) {
	if clipID == "" || d.inflightPath() == "" {
		return
	}
	d.inflightMu.Lock()
	defer d.inflightMu.Unlock()
	state := d.loadInflightWorkLocked()
	if slices.Contains(state.Clips, clipID) {
		return
	}
	state.Clips = append(state.Clips, clipID)
	slices.Sort(state.Clips)
	d.saveInflightWorkLocked(state)
}

func (d *Daemon) removeInflightClip(clipID string) {
	if clipID == "" || d.inflightPath() == "" {
		return
	}
	d.inflightMu.Lock()
	defer d.inflightMu.Unlock()
	state := d.loadInflightWorkLocked()
	next := slices.DeleteFunc(state.Clips, func(id string) bool { return id == clipID })
	if len(next) == len(state.Clips) {
		return
	}
	state.Clips = next
	d.saveInflightWorkLocked(state)
}

func (d *Daemon) recordInflightJob(jobID string) {
	if jobID == "" || d.inflightPath() == "" {
		return
	}
	d.inflightMu.Lock()
	defer d.inflightMu.Unlock()
	state := d.loadInflightWorkLocked()
	if slices.Contains(state.Jobs, jobID) {
		return
	}
	state.Jobs = append(state.Jobs, jobID)
	slices.Sort(state.Jobs)
	d.saveInflightWorkLocked(state)
}

func (d *Daemon) removeInflightJob(jobID string) {
	if jobID == "" || d.inflightPath() == "" {
		return
	}
	d.inflightMu.Lock()
	defer d.inflightMu.Unlock()
	state := d.loadInflightWorkLocked()
	next := slices.DeleteFunc(state.Jobs, func(id string) bool { return id == jobID })
	if len(next) == len(state.Jobs) {
		return
	}
	state.Jobs = next
	d.saveInflightWorkLocked(state)
}

func (d *Daemon) recoverInflightWork(ctx context.Context) {
	if d.inflightPath() == "" {
		return
	}
	d.inflightMu.Lock()
	state := d.loadInflightWorkLocked()
	d.inflightMu.Unlock()

	clips := slices.Clone(state.Clips)
	jobs := slices.Clone(state.Jobs)
	if len(clips) == 0 && len(jobs) == 0 {
		return
	}
	d.logger.Info("Recovering in-flight work from previous daemon run", "clips", len(clips), "jobs", len(jobs))

	for _, clipID := range clips {
		if ctx.Err() != nil {
			return
		}
		d.mu.Lock()
		_, active := d.activeClips[clipID]
		d.mu.Unlock()
		if active {
			continue
		}
		err := d.reportClipProgressWithRetry(ctx, clipID, map[string]any{
			"status":        cloudstore.ClipStatusQueued,
			"status_detail": "Re-queued after cab daemon restart",
		})
		if shouldRemoveInflight(err) {
			d.removeInflightClip(clipID)
		}
	}

	for _, jobID := range jobs {
		if ctx.Err() != nil {
			return
		}
		d.mu.Lock()
		_, active := d.activeJobs[jobID]
		d.mu.Unlock()
		if active {
			continue
		}
		err := d.reportJobProgressWithRetry(ctx, jobID, map[string]any{
			"status":        cloudstore.JobStatusFailed,
			"status_detail": "Upload interrupted by cab restart",
			"error_code":    "daemon_restarted",
			"error_message": "Cab daemon restarted during YouTube upload; check YouTube before retrying.",
		})
		if shouldRemoveInflight(err) {
			d.removeInflightJob(jobID)
		}
	}
}

func hlsSegmentEnd(seg media.HLSSegment) time.Time {
	return seg.StartTime.Add(time.Duration(seg.DurationSec * float64(time.Second)))
}

func hlsSegmentsCoverRange(segs []media.HLSSegment, startTime, endTime time.Time, tolerance time.Duration) bool {
	if startTime.IsZero() || endTime.IsZero() || !endTime.After(startTime) {
		return false
	}
	var overlapping []media.HLSSegment
	for _, seg := range segs {
		if seg.DurationSec <= 0 {
			continue
		}
		segEnd := hlsSegmentEnd(seg)
		if segEnd.After(startTime) && seg.StartTime.Before(endTime) {
			overlapping = append(overlapping, seg)
		}
	}
	if len(overlapping) == 0 {
		return false
	}
	sort.Slice(overlapping, func(i, j int) bool {
		return overlapping[i].StartTime.Before(overlapping[j].StartTime)
	})
	if overlapping[0].StartTime.After(startTime.Add(tolerance)) {
		return false
	}
	maxEnd := hlsSegmentEnd(overlapping[0])
	for _, seg := range overlapping[1:] {
		if seg.StartTime.Sub(maxEnd) > maxHLSInternalGap {
			return false
		}
		if segEnd := hlsSegmentEnd(seg); segEnd.After(maxEnd) {
			maxEnd = segEnd
		}
	}
	return !maxEnd.Before(endTime.Add(-tolerance))
}

func (d *Daemon) executeClip(ctx context.Context, clip cloudstore.Clip) {
	clipID := clip.ID
	claim, err := d.claimClip(ctx, clipID)
	if err != nil {
		d.logger.Warn("Could not claim clip", "clip_id", clipID, "err", err)
		return
	}
	d.recordInflightClip(clipID)
	d.logger.Info("Claimed clip extraction", "clip_id", clipID, "start", claim.StartTime, "end", claim.EndTime, "title", claim.Title)

	fail := func(msg string) {
		d.logger.Warn("Clip extraction failed", "clip_id", clipID, "err", msg)
		err := d.reportClipProgressWithRetry(ctx, clipID, map[string]any{
			"status":        cloudstore.ClipStatusFailed,
			"status_detail": "Clip failed",
			"error_message": msg,
		})
		if shouldRemoveInflight(err) {
			d.removeInflightClip(clipID)
		}
	}

	if d.dvr == nil {
		fail("DVR manager is not configured on this daemon.")
		return
	}
	if claim.EndTime.Sub(claim.StartTime) > cloudstore.MaxClipDuration {
		fail("Clip exceeds the 4-hour maximum length.")
		return
	}

	_ = d.reportClipProgress(ctx, clipID, map[string]any{
		"status":        cloudstore.ClipStatusExtracting,
		"status_detail": "Stitching & trimming DVR chunks…",
	})

	activePath := ""
	recordingActive := false
	if d.obs != nil {
		st := d.obs.Status()
		recordingActive = st.Connected && st.RecordingActive
		activePath = d.resolveActiveRecordPath(ctx, st)
	}

	// If the requested clip end extends past the latest finalized MKV chunk into the active
	// recording, automatically split OBS so we can extract full lossless quality from the MKV.
	finalizedChunks, _ := d.dvr.ListChunks(ctx, activePath)
	if recordingActive {
		d.mu.Lock()
		canSplit := d.splitSupported
		d.mu.Unlock()
		if canSplit {
			needsSplit := len(finalizedChunks) == 0 || claim.EndTime.After(latestFinalizedChunkEnd(finalizedChunks))
			if needsSplit {
				if _, splitErr := d.splitActiveChunk(ctx); splitErr == nil {
					select {
					case <-ctx.Done():
						return
					case <-time.After(400 * time.Millisecond):
					}
					if d.obs != nil {
						activePath = d.obs.Status().CurrentRecordPath
					}
					finalizedChunks, _ = d.dvr.ListChunks(ctx, activePath)
				} else {
					d.logger.Debug("Auto-split before live-edge clip extraction failed; will try HLS if coverage is missing", "clip_id", clipID, "err", splitErr)
				}
			}
		}
	}

	latestEnd := latestFinalizedChunkEnd(finalizedChunks)
	mkvCoversEnd := len(finalizedChunks) > 0 && !claim.EndTime.After(latestEnd.Add(clipEndTolerance))

	var res media.DVRExtractResult
	err = nil
	if mkvCoversEnd {
		res, err = d.dvr.ExtractRange(ctx, activePath, claim.StartTime, claim.EndTime, claim.ClipID)
	} else if len(finalizedChunks) == 0 {
		err = errors.New("no finalized DVR chunks cover requested clip range")
	} else {
		err = fmt.Errorf("finalized DVR chunks only cover through %s (clip ends at %s)", latestEnd.UTC().Format(time.RFC3339), claim.EndTime.UTC().Format(time.RFC3339))
	}

	if err != nil && d.hls != nil {
		segs := d.hls.Segments()
		if !hlsSegmentsCoverRange(segs, claim.StartTime, claim.EndTime, clipEndTolerance) {
			err = fmt.Errorf("MKV unavailable (%v); HLS segments do not fully cover clip range %s–%s",
				err, claim.StartTime.UTC().Format(time.RFC3339), claim.EndTime.UTC().Format(time.RFC3339))
		} else {
			d.logger.Info("Falling back to HLS segments for clip extraction", "clip_id", clipID, "mkv_err", err)
			if hlsRes, hlsErr := d.dvr.ExtractFromHLS(ctx, segs, claim.StartTime, claim.EndTime, claim.ClipID); hlsErr == nil {
				res = hlsRes
				err = nil
			} else {
				err = fmt.Errorf("MKV extract: %v; HLS fallback: %w", err, hlsErr)
			}
		}
	}
	if err != nil {
		fail(fmt.Sprintf("Failed to extract clip: %v", err))
		return
	}

	if _, thumbErr := d.dvr.EnsureClipThumbnail(ctx, claim.ClipID, res.Path, res.DurationSec, claim.thumbnailOffsetSec(res.DurationSec)); thumbErr != nil {
		d.logger.Warn("Clip thumbnail generation failed; continuing without thumbnail", "clip_id", clipID, "err", thumbErr)
	}

	reportErr := d.reportClipProgressWithRetry(ctx, clipID, map[string]any{
		"status":         cloudstore.ClipStatusReady,
		"status_detail":  "Ready to preview & download",
		"size_bytes":     res.SizeBytes,
		"bytes_uploaded": res.SizeBytes,
		"duration_sec":   res.DurationSec,
	})
	if shouldRemoveInflight(reportErr) {
		d.removeInflightClip(clipID)
	}
	d.logger.Info("Clip ready (served via cab tunnel)", "clip_id", clipID, "size_bytes", res.SizeBytes, "duration_sec", res.DurationSec, "chunks", res.ChunkCount)
}

func (d *Daemon) claimClip(ctx context.Context, clipID string) (clipClaimResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/clips/"+clipID+"/claim", nil)
	if err != nil {
		return clipClaimResponse{}, err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	resp, err := d.http.Do(req)
	if err != nil {
		return clipClaimResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return clipClaimResponse{}, fmt.Errorf("claim clip HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out clipClaimResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return clipClaimResponse{}, err
	}
	return out, nil
}

func (d *Daemon) reportClipProgress(ctx context.Context, clipID string, payload map[string]any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		d.logger.Warn("Failed to marshal clip progress payload", "clip_id", clipID, "err", err)
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/clips/"+clipID+"/progress", bytes.NewReader(raw))
	if err != nil {
		d.logger.Warn("Failed to build clip progress request", "clip_id", clipID, "err", err)
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.http.Do(req)
	if err != nil {
		d.logger.Warn("Failed to report clip progress", "clip_id", clipID, "status", payload["status"], "err", err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		bodyStr := strings.TrimSpace(string(msg))
		d.logger.Warn("Server rejected clip progress report",
			"clip_id", clipID,
			"status", payload["status"],
			"http_status", resp.StatusCode,
			"body", bodyStr,
		)
		return &httpStatusError{op: "report clip progress", statusCode: resp.StatusCode, body: bodyStr}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (d *Daemon) dispatchJob(ctx context.Context, job cloudstore.Job) {
	d.mu.Lock()
	if _, running := d.activeJobs[job.ID]; running || d.updating {
		d.mu.Unlock()
		return
	}
	d.activeJobs[job.ID] = struct{}{}
	d.uploadingClips[job.ClipID]++
	d.mu.Unlock()

	go func() {
		defer func() {
			d.mu.Lock()
			delete(d.activeJobs, job.ID)
			if d.uploadingClips[job.ClipID]--; d.uploadingClips[job.ClipID] <= 0 {
				delete(d.uploadingClips, job.ClipID)
			}
			d.mu.Unlock()
		}()

		select {
		case d.uploadSem <- struct{}{}:
			defer func() { <-d.uploadSem }()
		case <-ctx.Done():
			return
		}
		d.executeJob(ctx, job)
	}()
}

type claimResponse struct {
	JobID       string `json:"job_id"`
	ClipID      string `json:"clip_id"`
	Title       string `json:"title"`
	AccessToken string `json:"access_token"`
}

func (d *Daemon) executeJob(ctx context.Context, job cloudstore.Job) {
	jobID := job.ID
	claim, err := d.claimJob(ctx, jobID)
	if err != nil {
		d.logger.Warn("Could not claim job", "job_id", jobID, "err", err)
		return
	}
	d.recordInflightJob(jobID)
	d.logger.Info("Claimed upload job", "job_id", jobID, "clip_id", claim.ClipID, "title", claim.Title)

	fail := func(code, msg string) {
		d.logger.Warn("Upload job failed on daemon", "job_id", jobID, "clip_id", claim.ClipID, "code", code, "err", msg)
		err := d.reportJobProgressWithRetry(ctx, jobID, map[string]any{
			"status":        cloudstore.JobStatusFailed,
			"status_detail": "Upload failed",
			"error_code":    code,
			"error_message": msg,
		})
		if shouldRemoveInflight(err) {
			d.removeInflightJob(jobID)
		}
	}

	clipPath := ""
	if d.dvr != nil {
		clipPath = d.dvr.ClipPath(claim.ClipID)
	}
	info, err := os.Stat(clipPath)
	if clipPath == "" || err != nil || info.IsDir() || info.Size() <= 0 {
		d.logger.Warn("Extracted clip file missing for upload job", "job_id", jobID, "clip_id", claim.ClipID, "path", clipPath, "err", err)
		fail("missing_file", "The extracted clip file is no longer on the cab PC.")
		return
	}

	durSec := job.DurationSec
	detail := "Uploading directly from cab PC to YouTube…"
	d.logger.Info("Starting direct YouTube upload",
		"job_id", jobID,
		"clip_id", claim.ClipID,
		"path", clipPath,
		"size_bytes", info.Size(),
		"duration_sec", durSec,
	)
	_ = d.reportProgress(ctx, jobID, map[string]any{
		"status":         cloudstore.JobStatusUploading,
		"status_detail":  detail,
		"bytes_uploaded": 0,
		"bytes_total":    info.Size(),
		"duration_sec":   durSec,
	})

	uploadStart := time.Now()
	lastReport := time.Now()
	videoID, err := d.uploader.Upload(ctx, youtube.UploadRequest{
		AccessToken: claim.AccessToken,
		FilePath:    clipPath,
		Title:       claim.Title,
		Description: "Exported from Stream Cab DVR.",
		CategoryID:  "20",
		Privacy:     "unlisted",
		OnProgress: func(uploaded, total int64) {
			if uploaded == total || time.Since(lastReport) >= progressReportInterval {
				lastReport = time.Now()
				_ = d.reportProgress(ctx, jobID, map[string]any{
					"status":         cloudstore.JobStatusUploading,
					"status_detail":  detail,
					"bytes_uploaded": uploaded,
					"bytes_total":    total,
					"duration_sec":   durSec,
				})
			}
		},
	})
	if err != nil {
		var apiErr *youtube.APIError
		if errors.As(err, &apiErr) {
			code := apiErr.Reason
			if code == "" {
				code = fmt.Sprintf("http_%d", apiErr.HTTPStatus)
			}
			fail(code, apiErr.Error())
			return
		}
		fail("upload_failed", err.Error())
		return
	}

	reportErr := d.reportJobProgressWithRetry(ctx, jobID, map[string]any{
		"status":           cloudstore.JobStatusDone,
		"status_detail":    "Uploaded as unlisted",
		"bytes_uploaded":   info.Size(),
		"bytes_total":      info.Size(),
		"duration_sec":     durSec,
		"youtube_video_id": videoID,
	})
	if shouldRemoveInflight(reportErr) {
		d.removeInflightJob(jobID)
	}
	d.logger.Info("Direct YouTube upload completed",
		"job_id", jobID,
		"clip_id", claim.ClipID,
		"video_id", videoID,
		"size_bytes", info.Size(),
		"duration_ms", time.Since(uploadStart).Milliseconds(),
	)
}

func (d *Daemon) claimJob(ctx context.Context, jobID string) (claimResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/jobs/"+jobID+"/claim", nil)
	if err != nil {
		return claimResponse{}, err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	resp, err := d.http.Do(req)
	if err != nil {
		return claimResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return claimResponse{}, fmt.Errorf("claim HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out claimResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return claimResponse{}, err
	}
	return out, nil
}

func (d *Daemon) reportProgress(ctx context.Context, jobID string, payload map[string]any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		d.logger.Warn("Failed to marshal job progress payload", "job_id", jobID, "err", err)
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/jobs/"+jobID+"/progress", bytes.NewReader(raw))
	if err != nil {
		d.logger.Warn("Failed to build job progress request", "job_id", jobID, "err", err)
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.http.Do(req)
	if err != nil {
		d.logger.Warn("Failed to report job progress", "job_id", jobID, "status", payload["status"], "err", err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		bodyStr := strings.TrimSpace(string(msg))
		d.logger.Warn("Server rejected job progress report",
			"job_id", jobID,
			"status", payload["status"],
			"http_status", resp.StatusCode,
			"body", bodyStr,
		)
		return &httpStatusError{op: "report progress", statusCode: resp.StatusCode, body: bodyStr}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}
