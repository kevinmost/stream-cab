package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/events"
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
	defaultClipCacheMaxAge        = (cloudstore.MaxClipRetentionDays + 2) * 24 * time.Hour
	spriteFailureCooldown         = 10 * time.Minute
	livePreviewRefreshInterval    = 25 * time.Second
	hlsSyncDebounceInterval       = 4 * time.Second
	hlsSyncIdleDebounceInterval   = 30 * time.Second
	hlsBackfillBatchSize          = 2
	hlsTailBackoffInitial         = 2 * time.Second
	hlsTailBackoffMax             = 30 * time.Second
	bgWorkPollInterval            = 20 * time.Second
	defaultTimelineResendBackstop = 5 * time.Minute
	thumbBackfillBatch            = 4
	clipEndTolerance              = 2 * time.Second
	maxHLSInternalGap             = 1500 * time.Millisecond
	defaultProgressRetryBase      = 500 * time.Millisecond
	maxProgressReportRetries      = 5
	inflightWorkFilename          = "inflight-work.json"
	progressReportInterval        = 1500 * time.Millisecond
	// gameDetectInterval is how often the screen is checked, which sets song range precision.
	gameDetectInterval = time.Second
	// gameOCRInterval is how often player tags and results are read, which is much slower.
	gameOCRInterval = 3 * time.Second
	// gameResultInterval is how often the screen is checked around Stage Result, which a
	// player can leave soon after the scores settle.
	gameResultInterval = 250 * time.Millisecond
	// resultAwaitTimeout is how long after gameplay ends Stage Result is checked for that often.
	resultAwaitTimeout           = 15 * time.Second
	gameOCRTimeout               = 15 * time.Second
	gameFrameWidth               = 1920
	gameFrameHeight              = 1080
	notRecordingSamplesToEndSong = 3
	gameDetectSyncCooldown       = 15 * time.Second
	songDetectSyncCooldown       = 2 * time.Second
	fastSongSettleSyncOffset     = 4 * time.Second
	slowSongSettleSyncOffset     = 21 * time.Second
	restartCommandType           = "restart"
	launchOBSCommandType         = "launch_obs"
	restartOBSCommandType        = "restart_obs"
	installFFmpegCommandType     = "install_ffmpeg"
	ffmpegInstallTimeout         = 3 * time.Minute
	ffmpegCheckInterval          = 60 * time.Second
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
	// sampledAt is when the screen was last checked at the normal interval.
	sampledAt time.Time
	// stageGoneAt is when gameplay was last seen to end.
	stageGoneAt time.Time
	// result is what has been collected from the Stage Result that is showing.
	result *resultFrames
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
	// LogPath exposes a single read-only rolling log file over the cab tunnel as logs/daemon.log.
	LogPath       string
	CheckFFmpeg   func() (ffmpegOK, wingetOK bool)
	InstallFFmpeg func(ctx context.Context) (ffmpegBin, ffprobeBin string, err error)
	LaunchOBS     func(ctx context.Context) error
	RestartOBS    func(ctx context.Context) error
	// Events is the diagnostic log, which EventStore keeps on this cab. Nil logs nothing.
	Events     *events.Recorder
	EventStore *events.Store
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
	events      *events.Recorder
	logUpload   *logUploader // nil if no log is kept
	// loggedChunks holds the recording files that are in the log. Guarded by syncMu.
	loggedChunks map[string]struct{}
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
	splitMu    sync.Mutex // serialize live-edge OBS splits across clip workers

	progressRetryBase      time.Duration
	timelineResendBackstop time.Duration

	mu                   sync.Mutex
	spriteCache          map[string]localSprite
	spriteFailUntil      map[string]time.Time
	waveformCache        map[string]media.WaveformResult
	waveformFailUntil    map[string]time.Time
	lastChunkIDs         map[string]struct{}
	lastTimelineHash     [32]byte
	lastTimelineSentAt   time.Time
	liveSprite           localSprite
	liveWaveform         media.WaveformResult
	livePreviewPath      string
	lastLivePreviewAt    time.Time
	lastHLSSyncTrigger   time.Time
	activeClips          map[string]struct{}
	activeJobs           map[string]struct{}
	uploadingClips       map[string]int // running upload jobs per clip
	activeCmds           map[string]struct{}
	splitSupported       bool
	recordingError       string
	gameType             string
	obsCaptureSource     string
	lowBitratePreview    bool
	hasViewers           bool
	lastAnnotationSync   time.Time
	annotationsDirty     bool
	songDirty            bool
	forceTimelineSync    bool
	forceTimelineGen     uint64
	settleSyncSongStart  time.Time
	settleSyncTimes      []time.Time
	previewSongStart     time.Time
	previewHasResult     bool
	previewHasScore      bool
	lastSplitAt          time.Time
	wasRecording         bool
	remote               remoteSettings
	splitMinutes         int
	keepRecording        bool
	ffmpegAvailable      bool
	wingetAvailable      bool
	storage              *cloudstore.CabStorage // nil until first measured
	updating             bool                   // set while a version update or restart is progress; no new work starts
	nextUpdateAttempt    time.Time
	blockedVersionLogged string
	polled               bool // whether the server has sent its settings
	problemLoggedAt      map[string]time.Time
	heartbeatOKOnce      sync.Once
	uploadSem            chan struct{}
	extractSem           chan struct{}
	syncTrigger          chan struct{}
	bgWorkTrigger        chan struct{}
	heartbeatWake        chan struct{}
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
	annotations.Events = cfg.Events
	if dvr != nil && cfg.Events != nil {
		dvr.OnFileIgnored = func(replay bool, modTime time.Time, sizeBytes int64) {
			reason := "not_a_recording"
			if replay {
				reason = "replay"
			}
			cfg.Events.Record(events.FileIgnored, events.F{"reason": reason, "chunk_end": modTime, "size_bytes": sizeBytes})
		}
	}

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
		events:            cfg.Events,
		problemLoggedAt:   make(map[string]time.Time),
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
		heartbeatWake:     make(chan struct{}, 1),
	}
	if cfg.EventStore != nil {
		d.logUpload = newLogUploader(cfg.EventStore, cfg.Events, filepath.Join(cfg.DataDir, "events"), logger, d.postEvents)
	}
	d.loadRemoteSettings()
	d.refreshFFmpegStatus()
	return d
}

// NotifyDVRChanged wakes up the DVR sync loop immediately (e.g., when a recording chunk closes).
func (d *Daemon) NotifyDVRChanged() {
	select {
	case d.syncTrigger <- struct{}{}:
	default:
	}
}

// NotifyRecordChunkClosed records a rollover split (when OBS is still actively recording) so
// autoSplitLoop does not double-split right after OBS's own rollover, clears any stale
// splitUnsupportedErrMsg warning, and wakes up the DVR sync loop.
func (d *Daemon) NotifyRecordChunkClosed() {
	if d.obs != nil {
		st := d.obs.Status()
		if st.Connected && st.RecordingActive {
			d.mu.Lock()
			d.lastSplitAt = time.Now()
			d.wasRecording = true
			d.splitSupported = true
			if d.recordingError == splitUnsupportedErrMsg {
				d.recordingError = ""
			}
			d.mu.Unlock()
		}
	}
	d.NotifyDVRChanged()
}

func (d *Daemon) triggerBGWork() {
	select {
	case d.bgWorkTrigger <- struct{}{}:
	default:
	}
}

// NotifyHeartbeat wakes the heartbeat loop immediately (for example after timeline sync queues an auto-save).
func (d *Daemon) NotifyHeartbeat() {
	select {
	case d.heartbeatWake <- struct{}{}:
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
	go d.ffmpegStatusLoop(ctx)
	if d.events != nil {
		go d.logOBSLoop(ctx)
	}
	if d.logUpload != nil {
		go d.logUpload.run(ctx)
	}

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
		case <-d.heartbeatWake:
			t.Stop()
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

func (d *Daemon) newTunnelClient() *tunnel.Client {
	roots := map[string]tunnel.Root{}
	if d.dvr != nil {
		// The recording directory can be the user's general Videos folder, so only serve video.
		roots[tunnel.RootDVR] = tunnel.Root{Dir: d.dvr.Dir, Allow: media.IsVideoFile}
		roots[tunnel.RootClips] = tunnel.Root{Dir: d.dvr.ClipsDir}
		roots[tunnel.RootSprites] = tunnel.Root{Dir: d.dvr.SpritesDir}
		roots[tunnel.RootHLS] = tunnel.Root{Dir: d.dvr.HLSDir}
	}
	if logPath := strings.TrimSpace(d.cfg.LogPath); logPath != "" {
		logDir := filepath.Dir(logPath)
		logBase := filepath.Base(logPath)
		roots[tunnel.RootLogs] = tunnel.Root{
			Dir:     func() string { return logDir },
			Allow:   func(name string) bool { return name == "daemon.log" },
			Resolve: func(string) string { return logBase },
		}
	}
	return tunnel.NewClient(tunnel.ClientConfig{
		ServerURL: d.cfg.ServerURL,
		Token:     d.cfg.CabToken,
		Roots:     roots,
		Logger:    d.logger,
	})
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
	LogUpload          *bool                `json:"log_upload"`
	LogLevels          events.Levels        `json:"log_levels"`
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

// PollOnce sends one heartbeat to the server and dispatches any pending commands, clip extractions, or YouTube upload jobs.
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
	polled, wasDetecting, wasLowBitrate := d.polled, d.gameType != "" && d.obsCaptureSource != "", d.lowBitratePreview
	d.polled = true
	d.gameType = strings.TrimSpace(strings.ToLower(hb.GameType))
	d.obsCaptureSource = strings.TrimSpace(hb.OBSCaptureSource)
	d.lowBitratePreview = hb.LowBitratePreview
	detecting := d.gameType != "" && d.obsCaptureSource != ""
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

	if polled && detecting != wasDetecting {
		d.events.Record(events.SettingChanged, events.F{"setting": "detection", "on": detecting})
	}
	if polled && hb.LowBitratePreview != wasLowBitrate {
		d.events.Record(events.SettingChanged, events.F{"setting": "low_bandwidth", "on": hb.LowBitratePreview})
	}
	d.logUpload.set(hb.LogUpload, hb.LogLevels)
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
	d.events.Record(events.DaemonUpdating, events.F{"to_version": targetTag})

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
		d.logger.Info("Updated daemon to match server version",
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

	d.logger.Info("Restarting on server command", "cmd_id", cmd.ID)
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
	if cmd.Type == launchOBSCommandType {
		d.executeLaunchOBS(ctx, cmd)
		return
	}
	if cmd.Type == restartOBSCommandType {
		d.executeRestartOBS(ctx, cmd)
		return
	}
	if cmd.Type == installFFmpegCommandType {
		d.executeInstallFFmpeg(ctx, cmd)
		return
	}
	if cmd.Type == sendLogsCommandType {
		d.executeSendLogs(ctx, cmd)
		return
	}

	if cmd.Type != "split_now" {
		d.logger.Warn("Unsupported command type received", "cmd_id", cmd.ID, "type", cmd.Type)
		errMsg := "Unsupported command type: " + cmd.Type
		_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandFailed, errMsg, errMsg)
		return
	}

	_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandRunning, "Splitting active OBS recording chunk…", "")
	d.logger.Info("Executing split_now command", "cmd_id", cmd.ID)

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
