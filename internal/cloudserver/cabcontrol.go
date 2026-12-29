package cloudserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/events"
	"github.com/kevinmost/stream-cab/internal/tunnel"
)

const (
	configureOBSCommandType  = "configure_obs"
	launchOBSCommandType     = "launch_obs"
	restartOBSCommandType    = "restart_obs"
	installFFmpegCommandType = "install_ffmpeg"
	maxLogViewBytes          = int64(256 << 10)
	maxLogDownloadBytes      = int64(1 << 20)
	// allClipsLimit is more clips than a player can have, for lists that must be complete.
	allClipsLimit    = 10_000
	maxReconcileClip = 1000
	// minClaimLifetime outlasts the longest live view, so that a song is never saved twice.
	minClaimLifetime = 48 * time.Hour
)

var (
	logBearerRe = regexp.MustCompile(`(?i)(Bearer\s+)[A-Za-z0-9._~+/=-]+`)
	logSecretRe = regexp.MustCompile(`(?i)((?:cab_token|obs_ws_password|access_token|refresh_token|authorization)["']?\s*[:=]\s*["']?)[^\s"',&]+`)
	logPairRe   = regexp.MustCompile(`\bCB-[A-Z0-9]{4}-[A-Z0-9]{4}\b`)
)

func redactDaemonLog(text string) string {
	text = logBearerRe.ReplaceAllString(text, "${1}[REDACTED]")
	text = logSecretRe.ReplaceAllString(text, "${1}[REDACTED]")
	text = logPairRe.ReplaceAllString(text, "[REDACTED-CODE]")
	return text
}

// cabLimitsView is what players see of a cab's storage settings.
type cabLimitsView struct {
	ClipRetentionDays int `json:"clip_retention_days"`
	MaxClipsPerUser   int `json:"max_clips_per_user"`
	// LowSpace means that live view footage is being deleted early.
	LowSpace       bool `json:"low_space"`
	AutoSavePaused bool `json:"auto_save_paused"`
}

func toCabLimitsView(c cloudstore.Cab, now time.Time) cabLimitsView {
	v := cabLimitsView{ClipRetentionDays: c.ClipDays(), MaxClipsPerUser: c.ClipLimit()}
	if st := cabStorage(c); st != nil && c.Online(now) {
		v.LowSpace, v.AutoSavePaused = st.LowSpace, st.AutoSavePaused
	}
	return v
}

// cabControlView is what admins see on top of that.
type cabControlView struct {
	// Controllable is false until the cab runs a version that follows these settings.
	Controllable        bool                   `json:"controllable"`
	DiagnosticsReported bool                   `json:"diagnostics_reported"`
	OBSState            string                 `json:"obs_state,omitempty"`
	OBSRunning          bool                   `json:"obs_running,omitempty"`
	OBSDetail           string                 `json:"obs_detail,omitempty"`
	OBSRestartRequired  bool                   `json:"obs_restart_required,omitempty"`
	FFmpegAvailable     bool                   `json:"ffmpeg_available"`
	WingetAvailable     bool                   `json:"winget_available"`
	LiveRetentionHours  int                    `json:"live_retention_hours"`
	SplitMinutes        int                    `json:"split_minutes"`
	KeepRecording       bool                   `json:"keep_recording"`
	OBSChanges          []cloudstore.OBSChange `json:"obs_changes"`
	Storage             *cloudstore.CabStorage `json:"storage,omitempty"`
	// LogUpload is whether the cab may send its diagnostic log, and LogsSupported whether it can.
	LogUpload     bool `json:"log_upload"`
	LogsSupported bool `json:"logs_supported"`
}

func toCabControlView(c cloudstore.Cab) cabControlView {
	v := cabControlView{
		Controllable:       c.Report != nil,
		LiveRetentionHours: c.LiveHours(),
		SplitMinutes:       c.SplitLength(),
		KeepRecording:      c.KeepsRecording(),
		LogUpload:          c.LogUpload,
		LogsSupported:      c.Report != nil && c.Report.EventLog,
		OBSChanges:         []cloudstore.OBSChange{},
		Storage:            cabStorage(c),
	}
	if c.Report != nil {
		if c.Report.OBSChanges != nil {
			v.OBSChanges = c.Report.OBSChanges
		}
		if c.Report.OBSState != "" {
			v.DiagnosticsReported = true
			v.OBSState = c.Report.OBSState
			v.OBSRunning = c.Report.OBSRunning
			v.OBSDetail = c.Report.OBSDetail
			v.OBSRestartRequired = c.Report.OBSRestartRequired
			v.FFmpegAvailable = c.Report.FFmpegAvailable
			v.WingetAvailable = c.Report.WingetAvailable
		}
	}
	return v
}

func cabStorage(c cloudstore.Cab) *cloudstore.CabStorage {
	if c.Report == nil {
		return nil
	}
	return c.Report.Storage
}

// authorizeOnlineCabAdmin is authorizeCabAdmin for changes that the cab has to carry out.
func (s *Server) authorizeOnlineCabAdmin(w http.ResponseWriter, r *http.Request) (cloudstore.Arcade, cloudstore.Cab, bool) {
	arcade, cab, ok := s.authorizeCabAdmin(w, r)
	if !ok {
		return arcade, cab, false
	}
	if !cab.Online(time.Now().UTC()) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Cab daemon is offline."})
		return arcade, cab, false
	}
	if cab.Report == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "This cab has to update Stream Cab first."})
		return arcade, cab, false
	}
	return arcade, cab, true
}

// saveCabControl saves settings, answers the request, and reports whether it worked.
func (s *Server) saveCabControl(w http.ResponseWriter, r *http.Request, arcade cloudstore.Arcade, cab cloudstore.Cab, settings cloudstore.CabSettings) bool {
	err := s.store.UpdateCabSettings(r.Context(), cab.ID, settings)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
		return false
	}
	if err != nil {
		s.cfg.Logger.Error("UpdateCabSettings failed", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update cab."})
		return false
	}
	// The cab then checks in often, so that it picks the change up quickly.
	if err := s.store.TouchCabActivity(r.Context(), cab.ID, time.Now().UTC().Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed after a settings change", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	return true
}

func (s *Server) handleAdminUpdateCabStorage(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeOnlineCabAdmin(w, r)
	if !ok {
		return
	}
	var req struct {
		LiveRetentionHours int `json:"live_retention_hours"`
		ClipRetentionDays  int `json:"clip_retention_days"`
		MaxClipsPerUser    int `json:"max_clips_per_user"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	for _, f := range []struct {
		name          string
		value, lo, hi int
	}{
		{"Live view retention (hours)", req.LiveRetentionHours, cloudstore.MinLiveRetentionHours, cloudstore.MaxLiveRetentionHours},
		{"Saved clip retention (days)", req.ClipRetentionDays, cloudstore.MinClipRetentionDays, cloudstore.MaxClipRetentionDays},
		{"Max clips per player", req.MaxClipsPerUser, cloudstore.MinMaxClipsPerUser, cloudstore.MaxMaxClipsPerUser},
	} {
		if f.value < f.lo || f.value > f.hi {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("%s must be from %d to %d.", f.name, f.lo, f.hi)})
			return
		}
	}
	// A cab that is already too full must still accept smaller values.
	grows := req.LiveRetentionHours > cab.LiveHours() || req.ClipRetentionDays > cab.ClipDays()
	if st := cabStorage(cab); grows && st != nil && !st.Fits(req.LiveRetentionHours, req.ClipRetentionDays) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "That does not fit on this cab's disk. Choose shorter times or free up space."})
		return
	}
	s.saveCabControl(w, r, arcade, cab, cloudstore.CabSettings{
		LiveRetentionHours: &req.LiveRetentionHours,
		ClipRetentionDays:  &req.ClipRetentionDays,
		MaxClipsPerUser:    &req.MaxClipsPerUser,
	})
}

func (s *Server) handleAdminUpdateCabRecording(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeOnlineCabAdmin(w, r)
	if !ok {
		return
	}
	var req struct {
		SplitMinutes  *int  `json:"split_minutes"`
		KeepRecording *bool `json:"keep_recording"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	if m := req.SplitMinutes; m != nil && (*m < cloudstore.MinSplitMinutes || *m > cloudstore.MaxSplitMinutes) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("Split length must be from %d to %d minutes.", cloudstore.MinSplitMinutes, cloudstore.MaxSplitMinutes)})
		return
	}
	s.saveCabControl(w, r, arcade, cab, cloudstore.CabSettings{SplitMinutes: req.SplitMinutes, KeepRecording: req.KeepRecording})
}

func (s *Server) queueCabCommand(w http.ResponseWriter, r *http.Request, arcade cloudstore.Arcade, cab cloudstore.Cab, cmdType, detail string, ttl time.Duration) {
	u, _ := s.currentUser(r)
	now := time.Now().UTC()
	pending, err := s.store.ListPendingCommandsByCab(r.Context(), cab.ID, now)
	if err != nil {
		s.cfg.Logger.Error("ListPendingCommandsByCab failed", "arcade", arcade.Slug, "cab_id", cab.ID, "type", cmdType, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to check pending commands."})
		return
	}
	for _, existing := range pending {
		if existing.Type == cmdType && existing.Status == cloudstore.CommandPending && (existing.ExpiresAt.IsZero() || !now.After(existing.ExpiresAt)) {
			_ = s.store.TouchCabActivity(r.Context(), cab.ID, now.Add(s.cfg.ActiveWindow))
			writeJSON(w, http.StatusAccepted, map[string]any{"command": toCommandView(existing)})
			return
		}
	}
	cmd := cloudstore.Command{
		ID:             uuid.NewString(),
		ArcadeSlug:     arcade.Slug,
		CabID:          cab.ID,
		Type:           cmdType,
		RequestedBySub: u.GoogleSub,
		Status:         cloudstore.CommandPending,
		StatusDetail:   detail,
		CreatedAt:      now,
		UpdatedAt:      now,
		ExpiresAt:      now.Add(ttl),
	}
	if err := s.store.CreateCommand(r.Context(), cmd); err != nil {
		s.cfg.Logger.Error("CreateCommand failed", "arcade", arcade.Slug, "cab_id", cab.ID, "type", cmdType, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to queue command."})
		return
	}
	if err := s.store.TouchCabActivity(r.Context(), cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed", "arcade", arcade.Slug, "cab_id", cab.ID, "type", cmdType, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"command": toCommandView(cmd)})
}

func (s *Server) handleAdminConfigureOBS(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeOnlineCabAdmin(w, r)
	if !ok {
		return
	}
	if !cab.OBSConnected {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "OBS is not connected on this cab."})
		return
	}
	s.queueCabCommand(w, r, arcade, cab, configureOBSCommandType, "Waiting for cab daemon to change OBS settings…", 60*time.Second)
}

func (s *Server) handleAdminLaunchOBS(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeOnlineCabAdmin(w, r)
	if !ok {
		return
	}
	s.queueCabCommand(w, r, arcade, cab, launchOBSCommandType, "Waiting for cab daemon to launch OBS Studio…", 60*time.Second)
}

func (s *Server) handleAdminRestartOBS(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeOnlineCabAdmin(w, r)
	if !ok {
		return
	}
	s.queueCabCommand(w, r, arcade, cab, restartOBSCommandType, "Waiting for cab daemon to restart OBS Studio…", 60*time.Second)
}

func (s *Server) handleAdminInstallFFmpeg(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeOnlineCabAdmin(w, r)
	if !ok {
		return
	}
	s.queueCabCommand(w, r, arcade, cab, installFFmpegCommandType, "Waiting for cab daemon to install FFmpeg…", 210*time.Second)
}

func (s *Server) handleAdminCabLogs(w http.ResponseWriter, r *http.Request) {
	_, cab, ok := s.authorizeCabAdmin(w, r)
	if !ok {
		return
	}
	download := r.URL.Query().Get("download") == "1"
	maxBytes := maxLogViewBytes
	if download {
		maxBytes = maxLogDownloadBytes
	}

	probe, err := s.OpenCabFile(r.Context(), cab.ID, tunnel.RootLogs, "daemon.log", 0, 1)
	if errors.Is(err, tunnel.ErrNotConnected) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Cab is offline or not connected."})
		return
	}
	if errors.Is(err, tunnel.ErrFileNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Daemon log file is not available on this cab yet."})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Could not read daemon logs from this cab."})
		return
	}
	totalSize := probe.Size
	_ = probe.Close()

	var text string
	truncated := false
	if totalSize > 0 {
		offset := max(int64(0), totalSize-maxBytes)
		truncated = offset > 0
		f, err := s.OpenCabFile(r.Context(), cab.ID, tunnel.RootLogs, "daemon.log", offset, maxBytes)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Could not read daemon logs from this cab."})
			return
		}
		raw, readErr := io.ReadAll(io.LimitReader(f, maxBytes))
		_ = f.Close()
		if readErr != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Could not finish reading daemon logs."})
			return
		}
		text = string(raw)
		if offset > 0 {
			if idx := strings.IndexByte(text, '\n'); idx >= 0 {
				text = text[idx+1:]
			}
		}
		text = redactDaemonLog(text)
	}

	if download {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-daemon.log"`, cab.ID))
		_, _ = io.WriteString(w, text)
		return
	}

	limit := 250
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("lines")); rawLimit != "" {
		if n, convErr := strconv.Atoi(rawLimit); convErr == nil {
			limit = max(1, min(1000, n))
		}
	}
	warnOnly := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("level")), "warn")

	var lines []string
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if line == "" {
			continue
		}
		if warnOnly {
			upper := strings.ToUpper(line)
			if !strings.Contains(upper, "LEVEL=WARN") && !strings.Contains(upper, "LEVEL=ERROR") {
				continue
			}
		}
		lines = append(lines, line)
	}
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
		truncated = true
	}
	if lines == nil {
		lines = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"lines":       lines,
		"truncated":   truncated,
		"total_bytes": totalSize,
	})
}

// --- Clip limits and deletion ---

// clipShelf is one player's clips on one cab.
type clipShelf struct {
	clips     []cloudstore.Clip // unexpired and not failed
	uploading map[string]bool   // clips that an unfinished YouTube upload needs
}

func (s *Server) loadClipShelf(ctx context.Context, userSub string, cab cloudstore.Cab, now time.Time) (*clipShelf, error) {
	all, err := s.store.ListClipsByUserAndArcade(ctx, userSub, cab.ArcadeSlug, allClipsLimit)
	if err != nil {
		return nil, err
	}
	shelf := &clipShelf{}
	for _, cl := range all {
		if cl.CabID == cab.ID && cl.ExpiresAt.After(now) && cl.Status != cloudstore.ClipStatusFailed {
			shelf.clips = append(shelf.clips, cl)
		}
	}
	if len(shelf.clips) < cab.ClipLimit() {
		return shelf, nil
	}
	shelf.uploading, err = s.uploadingClips(ctx, userSub, cab.ArcadeSlug)
	return shelf, err
}

func (s *Server) uploadingClips(ctx context.Context, userSub, arcadeSlug string) (map[string]bool, error) {
	jobs, err := s.store.ListJobsByUserAndArcade(ctx, userSub, arcadeSlug, allClipsLimit)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, j := range jobs {
		if j.Status == cloudstore.JobStatusQueued || j.Status == cloudstore.JobStatusUploading {
			out[j.ClipID] = true
		}
	}
	return out, nil
}

// oldestAutoSaved returns the clip that gives way to a new one, or nil if there is none. Clips that
// the player saved by hand never do.
func (c *clipShelf) oldestAutoSaved() *cloudstore.Clip {
	var oldest *cloudstore.Clip
	for i := range c.clips {
		cl := &c.clips[i]
		if !cl.AutoSaved || cl.Status != cloudstore.ClipStatusReady || c.uploading[cl.ID] {
			continue
		}
		if oldest == nil || cl.CreatedAt.Before(oldest.CreatedAt) ||
			(cl.CreatedAt.Equal(oldest.CreatedAt) && cl.StartTime.Before(oldest.StartTime)) {
			oldest = cl
		}
	}
	return oldest
}

// fullMessage explains why a full shelf has no room for another clip.
func (c *clipShelf) fullMessage() string {
	for _, cl := range c.clips {
		if cl.AutoSaved {
			return fmt.Sprintf("You have %d clips on this cab, and your automatic ones are still being saved or uploaded. Try again later, or delete a clip.", len(c.clips))
		}
	}
	return fmt.Sprintf("All %d of your clips on this cab were saved by hand. Delete one to save another.", len(c.clips))
}

func (c *clipShelf) replace(removed *cloudstore.Clip, added cloudstore.Clip) {
	kept := make([]cloudstore.Clip, 0, len(c.clips)+1)
	for _, cl := range c.clips {
		if removed == nil || cl.ID != removed.ID {
			kept = append(kept, cl)
		}
	}
	c.clips = append(kept, added)
}

// deleteClip removes a clip everywhere. The cab deletes its files at its next heartbeat, or later if
// it is offline or still uploading them.
func (s *Server) deleteClip(ctx context.Context, clip cloudstore.Clip, reason string) error {
	uploading, err := s.uploadingClips(ctx, clip.UserSub, clip.ArcadeSlug)
	if err != nil {
		return err
	}
	if err := s.store.DeleteClip(ctx, clip.ID); err != nil {
		return err
	}
	s.logCabID(clip.ArcadeSlug, clip.CabID, events.ClipDeleted, events.F{"clip_id": clip.ID, "reason": reason})
	s.forgetClipPreview(clip.CabID, clip.ID)
	if !uploading[clip.ID] {
		s.queueClipDelete(clip.CabID, clip.ID)
	}
	return nil
}

func (s *Server) queueClipDelete(cabID, clipID string) {
	s.forgetClipPreview(cabID, clipID)
	s.clipDeletesMu.Lock()
	s.clipDeletes[cabID] = append(s.clipDeletes[cabID], clipID)
	s.clipDeletesMu.Unlock()
}

func clipPreviewCacheKey(cabID, clipID string) string {
	return cabID + "/" + tunnel.RootClips + "/" + clipID + ".jpg"
}

func (s *Server) forgetClipPreview(cabID, clipID string) {
	if s.cache != nil {
		s.cache.Remove(clipPreviewCacheKey(cabID, clipID))
	}
}

// takeClipDeletes hands over the clips that a cab still has to delete. If the reply gets lost, the
// cab finds them again with handleDaemonReconcileClips.
func (s *Server) takeClipDeletes(cabID string) []string {
	s.clipDeletesMu.Lock()
	defer s.clipDeletesMu.Unlock()
	ids := s.clipDeletes[cabID]
	delete(s.clipDeletes, cabID)
	if ids == nil {
		return []string{}
	}
	return ids
}

// handleDaemonReconcileClips tells a cab which of its clip files nobody can use any more.
func (s *Server) handleDaemonReconcileClips(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(w, r)
	if !ok {
		return
	}
	var req struct {
		ClipIDs []string `json:"clip_ids"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req); err != nil || len(req.ClipIDs) > maxReconcileClip {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid clip list."})
		return
	}
	jobs, err := s.store.ListActiveJobsByCab(r.Context(), cab.ID, allClipsLimit)
	if err != nil {
		s.cfg.Logger.Error("ListActiveJobsByCab failed during clip reconcile", "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load upload jobs."})
		return
	}
	needed := map[string]bool{}
	for _, j := range jobs {
		needed[j.ClipID] = true
	}
	now := time.Now().UTC()
	remove := []string{}
	for _, id := range req.ClipIDs {
		if !isValidSegmentID(id) || needed[id] {
			continue
		}
		clip, err := s.store.GetClip(r.Context(), id)
		if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Warn("GetClip failed during clip reconcile", "cab_id", cab.ID, "clip_id", id, "err", err)
			continue
		}
		if err == nil && clip.CabID == cab.ID && (clip.ExpiresAt.IsZero() || now.Before(clip.ExpiresAt)) {
			continue
		}
		s.forgetClipPreview(cab.ID, id)
		remove = append(remove, id)
	}
	writeJSON(w, http.StatusOK, map[string]any{"delete": remove})
}
