package cloudserver

import (
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/events"
)

const (
	// DefaultLogStoreMaxBytes is how much disk space the diagnostic log can use.
	DefaultLogStoreMaxBytes = int64(5 << 30)
	// maxLogDayBytes is far more than a busy cab writes in a day. Packing a day reads all of it into memory.
	maxLogDayBytes = int64(20 << 20)

	maxEventUploadBytes    = 1 << 20
	maxEventUploadRawBytes = 8 << 20
	maxEventsPerUpload     = 2000

	sendLogsCommandType = "send_logs"
	// sendLogsWindow is how long a cab can take to send its recent logs.
	sendLogsWindow = 30 * time.Minute

	// skewStep is how much a cab's clock has to move against the server's before it is logged again.
	skewStep = 5 * time.Second
	// maxSkipNotes limits how many skipped songs are remembered.
	maxSkipNotes = 5000
)

// DiagnosticsConfig configures OpenDiagnostics.
type DiagnosticsConfig struct {
	Dir      string
	MaxBytes int64
	Version  string
	// Logger hears about failed writes. It must not feed the diagnostic log itself.
	Logger *slog.Logger
	Now    func() time.Time
}

// Diagnostics is the server's side of the diagnostic log. It stores its own events and the ones that cabs
// send. A nil Diagnostics keeps nothing.
type Diagnostics struct {
	gate     events.Gate
	store    *events.Store
	rec      *events.Recorder
	maxBytes int64
	cabs     sync.Map // cab ID to arcade slug, for cabs that exist
	arcades  sync.Map // slugs of arcades that exist
}

// OpenDiagnostics opens the log in cfg.Dir. Nothing is kept until the server knows the super-admins' choice.
func OpenDiagnostics(cfg DiagnosticsConfig) (*Diagnostics, error) {
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = DefaultLogStoreMaxBytes
	}
	store, err := events.OpenStore(events.StoreConfig{
		Dir: cfg.Dir, MaxBytes: cfg.MaxBytes, MaxDayBytes: maxLogDayBytes, Compress: true, Now: cfg.Now,
	})
	if err != nil {
		return nil, err
	}
	d := &Diagnostics{store: store, maxBytes: cfg.MaxBytes}
	d.rec = events.NewRecorder(events.Options{
		Source:  events.SourceServer,
		Version: cfg.Version,
		Allow:   d.gate.Allow,
		Scope:   d.scope,
		Write: func(evs []events.Event) error {
			_, err := store.Append(evs)
			return err
		},
		OnError: func(err error) {
			if cfg.Logger != nil {
				cfg.Logger.Warn("Writing the diagnostic log failed", "err", err)
			}
		},
		Now: cfg.Now,
	})
	return d, nil
}

// Handler returns a log handler that also records warnings and errors as events.
func (d *Diagnostics) Handler(next slog.Handler) slog.Handler {
	if d == nil {
		return next
	}
	return events.NewHandler(next, d.rec)
}

// Close writes what is left.
func (d *Diagnostics) Close() {
	if d != nil {
		d.rec.Close()
	}
}

// scope leaves out IDs that do not belong to a real arcade or cab, because a visitor can put anything in a
// web address. It also finds the arcade of a cab.
func (d *Diagnostics) scope(arcade, cab string) (string, string) {
	if slug, ok := d.cabs.Load(cab); ok {
		return slug.(string), cab
	}
	if _, ok := d.arcades.Load(arcade); !ok {
		return "", ""
	}
	return arcade, ""
}

// knowCab and knowArcade take IDs that came from the database.
func (d *Diagnostics) knowCab(arcade, cabID string) {
	if d != nil && cabID != "" {
		d.knowArcade(arcade)
		d.cabs.Store(cabID, arcade)
	}
}

func (d *Diagnostics) knowArcade(slug string) {
	if d != nil && slug != "" {
		d.arcades.Store(slug, struct{}{})
	}
}

// forgetArcade drops an arcade that was deleted, so that nothing more is logged about it.
func (d *Diagnostics) forgetArcade(slug string) {
	d.arcades.Delete(slug)
	d.cabs.Range(func(cab, arcade any) bool {
		if arcade == slug {
			d.cabs.Delete(cab)
		}
		return true
	})
}

// on reports whether logs are kept at all.
func (d *Diagnostics) on() bool { return d != nil && d.gate.On() }

func (d *Diagnostics) levels() events.Levels {
	if d == nil {
		return events.Levels{}
	}
	return d.gate.Levels()
}

func (d *Diagnostics) record(arcade, cab, kind string, sev events.Severity, f events.F) {
	if d != nil {
		d.rec.RecordFor(arcade, cab, kind, sev, f)
	}
}

// logCab records an event about a cab.
func (s *Server) logCab(cab cloudstore.Cab, kind string, f events.F) {
	s.logCabID(cab.ArcadeSlug, cab.ID, kind, f)
}

// logCabID is logCab for code that has a clip or job from the database, but not its cab.
func (s *Server) logCabID(arcade, cabID, kind string, f events.F) {
	s.cfg.Diagnostics.knowCab(arcade, cabID)
	s.cfg.Diagnostics.record(arcade, cabID, kind, events.SevInfo, f)
}

// playerLogID stands in for an account in logs.
func (s *Server) playerLogID(arcade, userSub string) string {
	return events.PlayerID(s.playerLogKey, arcade, userSub)
}

func newPlayerLogKey(signingSecret []byte) []byte {
	mac := hmac.New(sha256.New, signingSecret)
	_, _ = mac.Write([]byte("player-log-id-v1"))
	return mac.Sum(nil)
}

func levelsOf(ls cloudstore.LogSettings) events.Levels {
	out := events.Levels{}
	for area, level := range ls.Areas {
		if l := events.Level(level); events.ValidLevel(l) {
			out[events.Area(area)] = l
		}
	}
	return out
}

// RunDiagnostics loads what to log, and then deletes and packs old logs every hour until ctx ends.
func (s *Server) RunDiagnostics(ctx context.Context) {
	d := s.cfg.Diagnostics
	if d == nil {
		return
	}
	for !s.loadLogSettings(ctx) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		if err := d.store.Maintain(); err != nil {
			s.cfg.Logger.Warn("Tidying the diagnostic log failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) loadLogSettings(ctx context.Context) bool {
	s.logSettingsMu.Lock()
	defer s.logSettingsMu.Unlock()
	loadCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	ls, err := s.store.GetLogSettings(loadCtx)
	if err != nil {
		if ctx.Err() == nil {
			s.cfg.Logger.Warn("Loading the log settings failed; nothing is logged until they are known", "err", err)
		}
		return false
	}
	s.cfg.Diagnostics.gate.Set(!ls.Disabled, levelsOf(ls))
	s.cfg.Diagnostics.record("", "", events.ServerStarted, events.SevInfo, nil)
	return true
}

// --- What the server notices by itself ---

func obsStateCode(state string) string {
	switch state {
	case "", cloudstore.OBSStateNotInstalled, cloudstore.OBSStateNotRunning, cloudstore.OBSStateWebSocketDisabled,
		cloudstore.OBSStateAuthFailed, cloudstore.OBSStateConnected:
		return state
	default:
		return "other"
	}
}

// logHeartbeat records a cab's state when it differs from the last check-in.
func (s *Server) logHeartbeat(cab cloudstore.Cab, hb cloudstore.CabHeartbeat) {
	if s.cfg.Diagnostics == nil {
		return
	}
	f := events.F{
		"obs_connected": hb.OBSConnected, "recording_on": hb.RecordingActive, "split_supported": hb.SplitSupported,
		"has_recording_error": strings.TrimSpace(hb.RecordingError) != "",
		"cab_version":         hb.DaemonVersion, "obs_version": hb.OBSVersion,
		"live_hours": cab.LiveHours(), "split_minutes": cab.SplitLength(),
		"detection_on": cab.GameType != "" && cab.OBSCaptureSource != "", "auto_save_on": !cab.AutoSaveDisabled,
	}
	if rep := hb.Report; rep != nil {
		f["state"], f["ffmpeg_ok"] = obsStateCode(rep.OBSState), rep.FFmpegAvailable
		if rep.Storage != nil {
			f["low_space"], f["auto_save_paused"] = rep.Storage.LowSpace, rep.Storage.AutoSavePaused
		}
	}
	key, _ := json.Marshal(f)
	s.logNotesMu.Lock()
	same := s.cabStates[cab.ID] == string(key)
	s.cabStates[cab.ID] = string(key)
	s.logNotesMu.Unlock()
	if !same {
		s.logCab(cab, events.CabState, f)
	}
}

// logClockSkew records how far a cab's clock is ahead of the server's, when that changes. The times in the
// cab's own events are off by the same amount.
func (s *Server) logClockSkew(cab cloudstore.Cab, skew time.Duration) {
	if s.cfg.Diagnostics == nil {
		return
	}
	s.logNotesMu.Lock()
	moved := (skew - s.cabSkews[cab.ID]).Abs() >= skewStep
	if moved {
		s.cabSkews[cab.ID] = skew
	}
	s.logNotesMu.Unlock()
	if moved {
		s.logCab(cab, events.CabClockSkew, events.F{"skew_sec": math.Round(skew.Seconds()*10) / 10})
	}
}

// outcomeCode says which screen ended a song.
func outcomeCode(outcome string) string {
	switch outcome {
	case cloudstore.SongOutcomeFailed:
		return "fail_screen"
	case cloudstore.SongOutcomeEndedEarly:
		return "ended_early"
	default:
		return "result_screen"
	}
}

func sideCode(side int) string {
	switch side {
	case 1:
		return "P1"
	case 2:
		return "P2"
	default:
		return ""
	}
}

// logSkippedSong records why a song was not saved for a player, or for anybody if userSub is empty. A cab
// reports each song many times, so each reason is recorded once.
func (s *Server) logSkippedSong(cab cloudstore.Cab, song cloudstore.DVRSongAnnotation, reason, userSub string, player *cloudstore.DVRSongPlayer) {
	if s.cfg.Diagnostics == nil {
		return
	}
	f := events.F{
		"reason": reason, "player": s.playerLogID(cab.ArcadeSlug, userSub),
		"song_start": song.StartTime, "song_end": song.EndTime, "outcome": outcomeCode(song.Outcome),
		"titled": strings.TrimSpace(song.Title) != "",
	}
	side := ""
	if player != nil {
		side = sideCode(player.Side)
		f["side"], f["tagged"] = side, player.RawTag != ""
	}
	key := strings.Join([]string{cab.ID, song.StartTime.UTC().Format(time.RFC3339), side, userSub, reason}, "|")
	now := time.Now()
	s.logNotesMu.Lock()
	_, known := s.skipNotes[key]
	if !known {
		if len(s.skipNotes) >= maxSkipNotes {
			for k, at := range s.skipNotes {
				if now.Sub(at) > 24*time.Hour {
					delete(s.skipNotes, k)
				}
			}
			if len(s.skipNotes) >= maxSkipNotes {
				clear(s.skipNotes)
			}
		}
		s.skipNotes[key] = now
	}
	s.logNotesMu.Unlock()
	if !known {
		s.logCab(cab, events.AutoSaveSkipped, f)
	}
}

func clipEventFields(c cloudstore.Clip) events.F {
	return events.F{"clip_id": c.ID, "clip_start": c.StartTime, "clip_end": c.EndTime}
}

func (s *Server) logClipStatus(c cloudstore.Clip, byCab bool) {
	s.logCabID(c.ArcadeSlug, c.CabID, events.ClipStatus, events.F{
		"clip_id": c.ID, "status": string(c.Status), "dur_sec": c.DurationSec, "size_bytes": c.SizeBytes,
		"want_sec": c.EndTime.Sub(c.StartTime).Seconds(), "by_cab": byCab,
	})
}

func (s *Server) logUploadStatus(j cloudstore.Job) {
	f := events.F{"job_id": j.ID, "clip_id": j.ClipID, "status": string(j.Status), "dur_sec": j.DurationSec, "size_bytes": j.BytesTotal}
	if j.Status == cloudstore.JobStatusFailed {
		f["reason"] = "upload_failed"
		if events.Known(j.ErrorCode) {
			f["reason"] = j.ErrorCode
		}
	}
	s.logCabID(j.ArcadeSlug, j.CabID, events.UploadStatus, f)
}

// RecordHTTPError records a request that the server could not answer. It fits logging.HTTPMiddleware.
func (s *Server) RecordHTTPError(r *http.Request, status int, took time.Duration, panicAt string) {
	if !s.cfg.Diagnostics.on() {
		return
	}
	arcade := ""
	if slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug"))); slug != "" {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
		defer cancel()
		if _, err := s.store.GetArcade(ctx, slug); err == nil {
			arcade = slug
			s.cfg.Diagnostics.knowArcade(slug)
		}
	}
	f := events.F{"route": r.Pattern, "http_status": status, "took_ms": took.Milliseconds()}
	if panicAt != "" {
		f["panic"], f["at"] = true, panicAt
	}
	s.cfg.Diagnostics.record(arcade, r.PathValue("cabId"), events.HTTPError, events.SevError, f)
}

// --- Events from cabs ---

// logUploadAllowed reports whether a cab should send its events.
func (s *Server) logUploadAllowed(cab cloudstore.Cab) bool {
	return cab.LogUpload && s.cfg.Diagnostics.on()
}

// logUploadAnswer tells a cab whether to send its events. It is nil, which changes nothing, while a cab
// that may send them has to wait for the server to load its settings.
func (s *Server) logUploadAnswer(cab cloudstore.Cab) *bool {
	d := s.cfg.Diagnostics
	if cab.LogUpload && d != nil && !d.gate.Known() {
		return nil
	}
	on := s.logUploadAllowed(cab)
	return &on
}

// isSendingRecentLogs reports whether cmdID is an admin's request for this cab's recent logs that is still open.
func (s *Server) isSendingRecentLogs(ctx context.Context, cab cloudstore.Cab, cmdID string) bool {
	if cmdID == "" || !s.cfg.Diagnostics.on() {
		return false
	}
	cmd, err := s.store.GetCommand(ctx, cmdID)
	return err == nil && cmd.CabID == cab.ID && cmd.Type == sendLogsCommandType &&
		(cmd.Status == cloudstore.CommandPending || cmd.Status == cloudstore.CommandRunning) &&
		time.Since(cmd.CreatedAt) < sendLogsWindow
}

// arcadePlayerNames returns every name and game tag that players of an arcade use, so that they can be kept
// out of the log.
func (s *Server) arcadePlayerNames(ctx context.Context, arcade string) ([]string, error) {
	profiles, err := s.store.ListArcadeProfiles(ctx, arcade)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, p := range profiles {
		names = append(names, p.DisplayName)
		for _, tag := range p.GameTags {
			names = append(names, tag)
		}
	}
	return names, nil
}

func (s *Server) handleDaemonEvents(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(w, r)
	if !ok {
		return
	}
	body := http.MaxBytesReader(w, r.Body, maxEventUploadBytes)
	gz, err := gzip.NewReader(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid gzip body."})
		return
	}
	defer gz.Close()
	var req struct {
		CommandID string            `json:"cmd_id"`
		Events    []json.RawMessage `json:"events"`
	}
	if err := json.NewDecoder(io.LimitReader(gz, maxEventUploadRawBytes)).Decode(&req); err != nil || len(req.Events) > maxEventsPerUpload {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid events."})
		return
	}
	if !s.logUploadAllowed(cab) && !s.isSendingRecentLogs(r.Context(), cab, req.CommandID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Log upload is off for this cab.", "log_upload": false})
		return
	}
	d := s.cfg.Diagnostics
	d.knowCab(cab.ArcadeSlug, cab.ID)
	evs := make([]events.Event, 0, len(req.Events))
	hasTitles := false
	for _, raw := range req.Events {
		var ev events.Event
		if json.Unmarshal(raw, &ev) != nil {
			continue
		}
		// The cab decides none of these.
		ev.Source, ev.Arcade, ev.Cab = events.SourceCab, cab.ArcadeSlug, cab.ID
		clean, ok := events.Sanitize(ev)
		if !ok || !d.gate.Allow(clean.Area, clean.Sev) {
			continue
		}
		hasTitles = hasTitles || clean.Fields["song"] != nil
		evs = append(evs, clean)
	}
	if hasTitles { // Most uploads have none, and reading an arcade's players costs money.
		names, err := s.arcadePlayerNames(r.Context(), cab.ArcadeSlug)
		if err != nil && !isRequestCanceled(r, err) {
			s.cfg.Logger.Warn("ListArcadeProfiles failed during event upload; leaving out song titles", "cab_id", cab.ID, "err", err)
		}
		for _, ev := range evs {
			if title, ok := ev.Fields["song"].(string); ok && (err != nil || events.SongTitle(title, names...) == "") {
				delete(ev.Fields, "song")
			}
		}
	}
	kept, err := d.store.Append(evs)
	if err != nil {
		s.cfg.Logger.Error("Storing a cab's events failed", "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to store events."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "kept": kept})
}

// --- Switches ---

// handleAdminUpdateCabLogUpload works while the cab is offline, so that uploading can always be turned off.
func (s *Server) handleAdminUpdateCabLogUpload(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeCabAdmin(w, r)
	if !ok {
		return
	}
	var req struct {
		On *bool `json:"on"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil || req.On == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	if s.saveCabControl(w, r, arcade, cab, cloudstore.CabSettings{LogUpload: req.On}) && cab.LogUpload != *req.On {
		s.logCab(cab, events.SettingChanged, events.F{"setting": "log_upload", "on": *req.On})
	}
}

func (s *Server) handleAdminSendCabLogs(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeOnlineCabAdmin(w, r)
	if !ok {
		return
	}
	if !cab.Report.EventLog {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "This cab has to update Stream Cab first."})
		return
	}
	if !s.cfg.Diagnostics.on() {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "Logging is turned off for all of Stream Cab."})
		return
	}
	s.queueCabCommand(w, r, arcade, cab, sendLogsCommandType, "Waiting for the cab to send its logs…", sendLogsWindow)
}

type logUsageView struct {
	events.CabUsage
	ArcadeName string `json:"arcade_name,omitempty"`
	CabName    string `json:"cab_name,omitempty"`
	// Upload is whether the cab's admin lets it send logs.
	Upload bool `json:"upload"`
}

func (s *Server) logSettingsView(ctx context.Context) map[string]any {
	d := s.cfg.Diagnostics
	usage := []logUsageView{}
	var total int64
	oldest := ""
	arcades, cabs := map[string]string{}, map[string]cloudstore.Cab{}
	for _, u := range d.store.Usage() {
		if _, seen := arcades[u.Arcade]; !seen && u.Arcade != "" {
			arcades[u.Arcade] = ""
			if a, err := s.store.GetArcade(ctx, u.Arcade); err == nil {
				arcades[u.Arcade] = a.Name
			}
			if list, err := s.store.ListCabsByArcade(ctx, u.Arcade); err == nil {
				for _, c := range list {
					cabs[c.ID] = c
				}
			}
		}
		total += u.Bytes
		if oldest == "" || u.Oldest < oldest {
			oldest = u.Oldest
		}
		usage = append(usage, logUsageView{
			CabUsage: u, ArcadeName: arcades[u.Arcade], CabName: cabs[u.Cab].Name, Upload: cabs[u.Cab].LogUpload,
		})
	}
	return map[string]any{
		"available":      true,
		"enabled":        d.gate.On(),
		"areas":          d.gate.Levels(),
		"usage":          usage,
		"total_bytes":    total,
		"max_bytes":      d.maxBytes,
		"oldest":         oldest,
		"retention_days": events.RetentionDays,
	}
}

func (s *Server) requireSuperAdmin(w http.ResponseWriter, r *http.Request) bool {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return false
	}
	if !s.isSuperAdmin(r.Context(), u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Super-admin access required."})
		return false
	}
	return true
}

func (s *Server) handlePlatformGetLogs(w http.ResponseWriter, r *http.Request) {
	if !s.requireSuperAdmin(w, r) {
		return
	}
	if s.cfg.Diagnostics == nil {
		writeJSON(w, http.StatusOK, map[string]any{"available": false})
		return
	}
	writeJSON(w, http.StatusOK, s.logSettingsView(r.Context()))
}

func (s *Server) handlePlatformUpdateLogs(w http.ResponseWriter, r *http.Request) {
	if !s.requireSuperAdmin(w, r) {
		return
	}
	d := s.cfg.Diagnostics
	if d == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "This server has no diagnostic log."})
		return
	}
	var req struct {
		Enabled *bool             `json:"enabled"`
		Areas   map[string]string `json:"areas"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	for area, level := range req.Areas {
		if !slices.Contains(events.Areas, events.Area(area)) || !events.ValidLevel(events.Level(level)) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Unknown kind of logging."})
			return
		}
	}

	s.logSettingsMu.Lock()
	defer s.logSettingsMu.Unlock()
	ls, err := s.store.GetLogSettings(r.Context())
	if err != nil {
		s.cfg.Logger.Error("GetLogSettings failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load the log settings."})
		return
	}
	wasOn := !ls.Disabled
	if req.Enabled != nil {
		ls.Disabled = !*req.Enabled
	}
	if ls.Areas == nil {
		ls.Areas = map[string]string{}
	}
	for area, level := range req.Areas {
		ls.Areas[area] = level
	}
	ls.UpdatedAt = time.Now().UTC()
	if err := s.store.SetLogSettings(r.Context(), ls); err != nil {
		s.cfg.Logger.Error("SetLogSettings failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save the log settings."})
		return
	}
	changed := events.F{"setting": "log_levels"}
	if on := !ls.Disabled; on != wasOn {
		changed = events.F{"setting": "logging", "on": on}
	}
	if wasOn { // Turning logging off is the last thing that is logged.
		d.record("", "", events.SettingChanged, events.SevInfo, changed)
	}
	d.gate.Set(!ls.Disabled, levelsOf(ls))
	if !wasOn {
		d.record("", "", events.SettingChanged, events.SevInfo, changed)
	}
	writeJSON(w, http.StatusOK, s.logSettingsView(r.Context()))
}

// deleteArcadeLogs removes everything logged about an arcade.
func (s *Server) deleteArcadeLogs(slug string) {
	d := s.cfg.Diagnostics
	if d == nil {
		return
	}
	d.forgetArcade(slug)
	d.rec.Flush()
	if err := d.store.DeleteArcade(slug); err != nil {
		s.cfg.Logger.Warn("Deleting an arcade's logs failed", "err", err)
	}
}
