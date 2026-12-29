package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/events"
	"github.com/kevinmost/stream-cab/internal/media"
	"github.com/kevinmost/stream-cab/internal/obs"
)

const (
	configureOBSCommandType = "configure_obs"
	configureOBSTimeout     = 40 * time.Second
	obsLifecycleTimeout     = 60 * time.Second
	remoteSettingsFilename  = "remote-settings.json"
	// clipReconcileInterval is how often clips that expired or were deleted are looked for. Deletions
	// normally arrive with a heartbeat; this also covers the ones that were missed.
	clipReconcileInterval = 3 * time.Hour
	// clipReconcileMinAge leaves out clips that may still be in the making.
	clipReconcileMinAge = 10 * time.Minute
	clipReconcileBatch  = 500
	// autoSaveResumeBytes above the reserve, auto-saves start again.
	autoSaveResumeBytes = 2 << 30
	// lowSpaceClearance is how far below the limit footage must be for the warning to end.
	lowSpaceClearance = 30 * time.Minute
)

// remoteSettings are the settings from the admin page. They override daemon.json, and are kept on
// disk so that they also apply while the server cannot be reached.
type remoteSettings struct {
	LiveRetentionHours int   `json:"live_retention_hours,omitempty"`
	SplitMinutes       int   `json:"split_minutes,omitempty"`
	KeepRecording      *bool `json:"keep_recording,omitempty"`
	// StopPending means that recording was turned off but OBS has not been told yet.
	StopPending bool `json:"stop_pending,omitempty"`
}

func sameRemoteSettings(a, b remoteSettings) bool {
	sameKeep := (a.KeepRecording == nil) == (b.KeepRecording == nil) &&
		(a.KeepRecording == nil || *a.KeepRecording == *b.KeepRecording)
	return sameKeep && a.LiveRetentionHours == b.LiveRetentionHours &&
		a.SplitMinutes == b.SplitMinutes && a.StopPending == b.StopPending
}

// obsConfigurer is the part of the OBS client that changes settings.
type obsConfigurer interface {
	SetAutoStartRecording(enabled bool)
	SetTargetChunkMinutes(mins int)
	ApplySplitMinutes(ctx context.Context, minutes int) error
	ApplyRecommendedSettings(ctx context.Context) (obs.ConfigureDVRResult, error)
	StopRecord(ctx context.Context) (string, error)
}

func (d *Daemon) remoteSettingsPath() string {
	if d.cfg.DataDir == "" {
		return ""
	}
	return filepath.Join(d.cfg.DataDir, remoteSettingsFilename)
}

// loadRemoteSettings applies the settings that the server last sent, before OBS is connected.
func (d *Daemon) loadRemoteSettings() {
	path := d.remoteSettingsPath()
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			d.logger.Warn("Failed to read saved admin settings", "path", path, "err", err)
		}
		return
	}
	var rs remoteSettings
	if err := json.Unmarshal(raw, &rs); err != nil {
		d.logger.Warn("Ignoring damaged admin settings", "path", path, "err", err)
		return
	}
	d.remote = rs
	if rs.LiveRetentionHours > 0 && d.dvr != nil {
		d.dvr.SetRetention(time.Duration(rs.LiveRetentionHours) * time.Hour)
	}
	if rs.SplitMinutes > 0 {
		d.splitMinutes = rs.SplitMinutes
	}
	if rs.KeepRecording != nil {
		d.keepRecording = *rs.KeepRecording
	}
	if ctl, ok := d.obs.(obsConfigurer); ok {
		ctl.SetTargetChunkMinutes(d.splitMinutes)
		ctl.SetAutoStartRecording(d.keepRecording)
	}
}

func (d *Daemon) saveRemoteSettings(rs remoteSettings) {
	path := d.remoteSettingsPath()
	if path == "" {
		return
	}
	raw, err := json.MarshalIndent(rs, "", "  ")
	if err == nil {
		err = os.MkdirAll(d.cfg.DataDir, 0o755)
	}
	if err == nil {
		tmp := path + ".tmp"
		if err = os.WriteFile(tmp, raw, 0o644); err == nil {
			err = os.Rename(tmp, path)
		}
	}
	if err != nil {
		d.logger.Warn("Failed to save admin settings", "path", path, "err", err)
	}
}

// applyRemoteSettings brings the daemon in line with a heartbeat reply. Zero values mean that no
// admin has set them, so they change nothing.
func (d *Daemon) applyRemoteSettings(ctx context.Context, hb heartbeatResponse) {
	d.mu.Lock()
	prev := d.remote
	next := prev
	if hb.LiveRetentionHours > 0 {
		next.LiveRetentionHours = hb.LiveRetentionHours
	}
	splitChanged := hb.SplitMinutes > 0 && hb.SplitMinutes != d.splitMinutes
	if hb.SplitMinutes > 0 {
		next.SplitMinutes = hb.SplitMinutes
		d.splitMinutes = hb.SplitMinutes
	}
	keepChanged := false
	if hb.KeepRecording != nil {
		keep := *hb.KeepRecording
		keepChanged = keep != d.keepRecording
		next.KeepRecording = &keep
		d.keepRecording = keep
		if keep {
			next.StopPending = false
		} else if keepChanged {
			next.StopPending = true
		}
	}
	d.remote = next
	keep := d.keepRecording
	d.mu.Unlock()

	if !sameRemoteSettings(prev, next) {
		d.saveRemoteSettings(next)
	}
	if want := time.Duration(next.LiveRetentionHours) * time.Hour; want > 0 && d.dvr != nil && want != d.dvr.ConfiguredRetention() {
		d.logger.Info("Live view retention changed by an admin", "hours", next.LiveRetentionHours)
		d.events.Record(events.SettingChanged, events.F{"setting": "live_retention", "hours": next.LiveRetentionHours})
		d.dvr.SetRetention(want)
		d.NotifyDVRChanged()
	}

	ctl, ok := d.obs.(obsConfigurer)
	if !ok {
		return
	}
	if keepChanged {
		d.logger.Info("Keep recording changed by an admin", "on", keep)
		d.events.Record(events.SettingChanged, events.F{"setting": "keep_recording", "on": keep})
		ctl.SetAutoStartRecording(keep)
	}
	if splitChanged {
		d.logger.Info("Split length changed by an admin", "minutes", next.SplitMinutes)
		d.events.Record(events.SettingChanged, events.F{"setting": "split_length", "minutes": next.SplitMinutes})
		ctl.SetTargetChunkMinutes(next.SplitMinutes)
	}
	if !splitChanged && !next.StopPending {
		return
	}
	st := d.obs.Status()
	if !st.Connected {
		return // A pending stop is tried again; a split mismatch shows up on the admin page.
	}
	go func() {
		d.controlMu.Lock()
		defer d.controlMu.Unlock()
		opCtx, cancel := context.WithTimeout(ctx, obsLifecycleTimeout)
		defer cancel()
		if next.StopPending {
			d.stopRecordingForAdmin(opCtx, ctl)
		}
		if splitChanged {
			if err := ctl.ApplySplitMinutes(opCtx, next.SplitMinutes); err != nil {
				d.logger.Warn("Could not change the OBS split length", "minutes", next.SplitMinutes, "err", err)
			}
		}
	}()
}

func (d *Daemon) stopRecordingForAdmin(ctx context.Context, ctl obsConfigurer) {
	d.mu.Lock()
	pending := d.remote.StopPending
	d.mu.Unlock()
	if !pending {
		return
	}
	st := d.obs.Status()
	if !st.RecordingActive && !st.ProfileChecked {
		return // Just connected, so whether OBS is recording may not be known yet.
	}
	if st.RecordingActive {
		if _, err := ctl.StopRecord(ctx); err != nil {
			d.logger.Warn("Could not stop OBS recording; trying again", "err", err)
			return
		}
	}
	d.mu.Lock()
	d.remote.StopPending = false
	rs := d.remote
	d.mu.Unlock()
	d.saveRemoteSettings(rs)
}

func (d *Daemon) executeConfigureOBS(ctx context.Context, cmd cloudstore.Command) {
	fail := func(msg string) {
		d.logger.Warn("configure_obs command failed", "cmd_id", cmd.ID, "err", msg)
		_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandFailed, msg, msg)
	}
	ctl, ok := d.obs.(obsConfigurer)
	if !ok {
		fail("This cab cannot change OBS settings.")
		return
	}
	_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandRunning, "Changing OBS settings…", "")
	d.controlMu.Lock()
	defer d.controlMu.Unlock()
	opCtx, cancel := context.WithTimeout(ctx, obsLifecycleTimeout)
	defer cancel()
	res, err := ctl.ApplyRecommendedSettings(opCtx)
	if err != nil {
		fail(err.Error())
		return
	}
	d.logger.Info("Applied recommended OBS settings", "cmd_id", cmd.ID, "profile", res.ProfileName, "changes", len(res.Applied), "requested_by_sub", cmd.RequestedBySub)
	detail := fmt.Sprintf("Changed %d OBS settings.", len(res.Applied))
	switch {
	case len(res.Applied) == 0:
		detail = "OBS already has the recommended settings."
	case len(res.Applied) == 1:
		detail = "Changed 1 OBS setting."
	}
	if res.RequiresOBSRestart {
		detail += " Now restart OBS on the cab PC to finish."
	}
	_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandDone, detail, "")
}

// updateStorage measures the disks and shortens live view if they are nearly full. Saved clips are
// never deleted to make room.
func (d *Daemon) updateStorage(ctx context.Context) {
	if d.dvr == nil {
		return
	}
	now := time.Now()
	var recUsage, hlsUsage media.Usage
	if d.obs != nil {
		if chunks, err := d.dvr.ListChunks(ctx, d.resolveActiveRecordPath(ctx, d.obs.Status())); err == nil {
			recUsage = media.RecordingUsage(chunks, now)
		}
	}
	if d.hls != nil {
		hlsUsage = d.hls.Usage(now)
	}
	recDir := d.dvr.Dir()
	if recDir == "" {
		return // OBS has not said where it records yet.
	}
	recDisk, err := d.cfg.DiskUsage(recDir)
	if err != nil {
		d.logger.Warn("Could not read free disk space", "dir", recDir, "err", err)
		return
	}
	dataDisk, err := d.cfg.DiskUsage(d.dvr.ClipsDir())
	if err != nil {
		d.logger.Warn("Could not read free disk space", "dir", d.dvr.ClipsDir(), "err", err)
		return
	}

	same := recDisk.Volume == dataDisk.Volume
	drives := []media.Drive{
		{FreeBytes: recDisk.FreeBytes, Rate: recUsage.Rate},
		{FreeBytes: dataDisk.FreeBytes, Rate: hlsUsage.Rate},
	}
	if same {
		drives = []media.Drive{{FreeBytes: recDisk.FreeBytes, Rate: recUsage.Rate + hlsUsage.Rate}}
	}
	configured := d.dvr.ConfiguredRetention()
	span := max(recUsage.Span, hlsUsage.Span)
	allowed := media.AffordableRetention(configured, span, cloudstore.ReserveDiskBytes, drives...)
	d.dvr.LimitRetention(allowed)

	clipsBytes, clipsPerDay := d.dvr.ClipUsage(now)
	st := &cloudstore.CabStorage{
		RecordingsFreeBytes:    recDisk.FreeBytes,
		RecordingsTotalBytes:   recDisk.TotalBytes,
		DataFreeBytes:          dataDisk.FreeBytes,
		DataTotalBytes:         dataDisk.TotalBytes,
		SameDrive:              same,
		RecordingsBytes:        recUsage.Bytes,
		PreviewBytes:           hlsUsage.Bytes,
		ClipsBytes:             clipsBytes,
		RecordingsBytesPerHour: recUsage.Rate,
		PreviewBytesPerHour:    hlsUsage.Rate,
		ClipBytesPerDay:        clipsPerDay,
		LiveHours:              allowed.Hours(),
	}

	d.mu.Lock()
	wasLow, wasPaused := false, false
	if d.storage != nil {
		wasLow, wasPaused = d.storage.LowSpace, d.storage.AutoSavePaused
	}
	// Until footage reaches the shorter limit, nothing is deleted early and there is nothing to warn of.
	reached := span >= allowed
	if wasLow {
		reached = span >= allowed-lowSpaceClearance
	}
	nearlyFull := min(recDisk.FreeBytes, dataDisk.FreeBytes) < cloudstore.ReserveDiskBytes
	st.LowSpace = (allowed < configured && reached) || nearlyFull
	resume := cloudstore.ReserveDiskBytes
	if wasPaused {
		resume += autoSaveResumeBytes
	}
	// Pausing only helps once live view cannot give up any more space.
	st.AutoSavePaused = dataDisk.FreeBytes < resume && allowed <= min(configured, time.Hour)
	d.storage = st
	d.mu.Unlock()

	if st.LowSpace != wasLow || st.AutoSavePaused != wasPaused {
		d.logger.Warn("Disk space state changed", "low_space", st.LowSpace, "auto_save_paused", st.AutoSavePaused,
			"live_hours", st.LiveHours, "recordings_free_bytes", recDisk.FreeBytes, "data_free_bytes", dataDisk.FreeBytes)
		d.events.Record(events.DiskState, events.F{"low_space": st.LowSpace, "auto_save_paused": st.AutoSavePaused,
			"live_hours": st.LiveHours, "recordings_free_bytes": recDisk.FreeBytes, "data_free_bytes": dataDisk.FreeBytes})
	}
}

func obsStateOf(st obs.Status) string {
	switch {
	case st.State != "":
		return st.State
	case st.Connected:
		return cloudstore.OBSStateConnected
	default:
		return cloudstore.OBSStateNotRunning
	}
}

// cabReport is what the admin page shows about this cab's settings and disks.
func (d *Daemon) cabReport(st obs.Status) *cloudstore.CabReport {
	d.mu.Lock()
	defer d.mu.Unlock()
	report := &cloudstore.CabReport{
		SplitMinutes:       d.splitMinutes,
		KeepRecording:      d.keepRecording,
		Storage:            d.storage,
		OBSState:           obsStateOf(st),
		OBSRunning:         st.OBSRunning || st.Connected,
		OBSDetail:          st.Detail,
		OBSRestartRequired: st.RestartRequired,
		FFmpegAvailable:    d.ffmpegAvailable,
		WingetAvailable:    d.wingetAvailable,
		EventLog:           d.logUpload != nil,
	}
	if st.Connected && st.ProfileChecked {
		for _, ch := range st.ProfileChanges {
			report.OBSChanges = append(report.OBSChanges, cloudstore.OBSChange{Label: ch.Label, Current: ch.Current, Desired: ch.Desired})
		}
	}
	return report
}

func (d *Daemon) refreshFFmpegStatus() {
	if d.cfg.CheckFFmpeg == nil {
		return
	}
	ffOK, wgOK := d.cfg.CheckFFmpeg()
	d.mu.Lock()
	d.ffmpegAvailable = ffOK
	d.wingetAvailable = wgOK
	d.mu.Unlock()
}

func (d *Daemon) ffmpegStatusLoop(ctx context.Context) {
	if d.cfg.CheckFFmpeg == nil {
		return
	}
	ticker := time.NewTicker(ffmpegCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.refreshFFmpegStatus()
		}
	}
}

func (d *Daemon) executeLaunchOBS(ctx context.Context, cmd cloudstore.Command) {
	fail := func(msg string) {
		d.logger.Warn("launch_obs command failed", "cmd_id", cmd.ID, "err", msg)
		_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandFailed, msg, msg)
	}
	if d.cfg.LaunchOBS == nil {
		fail("This cab cannot launch OBS Studio.")
		return
	}
	_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandRunning, "Launching OBS Studio…", "")
	d.controlMu.Lock()
	defer d.controlMu.Unlock()
	opCtx, cancel := context.WithTimeout(ctx, obsLifecycleTimeout)
	defer cancel()
	if err := d.cfg.LaunchOBS(opCtx); err != nil {
		fail(err.Error())
		return
	}
	d.logger.Info("Launched OBS Studio", "cmd_id", cmd.ID, "requested_by_sub", cmd.RequestedBySub)
	_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandDone, "OBS Studio launched and connected.", "")
}

func (d *Daemon) executeRestartOBS(ctx context.Context, cmd cloudstore.Command) {
	fail := func(msg string) {
		d.logger.Warn("restart_obs command failed", "cmd_id", cmd.ID, "err", msg)
		_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandFailed, msg, msg)
	}
	if d.cfg.RestartOBS == nil {
		fail("This cab cannot restart OBS Studio.")
		return
	}
	_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandRunning, "Restarting OBS Studio…", "")
	d.controlMu.Lock()
	defer d.controlMu.Unlock()
	opCtx, cancel := context.WithTimeout(ctx, obsLifecycleTimeout)
	defer cancel()
	if err := d.cfg.RestartOBS(opCtx); err != nil {
		fail(err.Error())
		return
	}
	d.logger.Info("Restarted OBS Studio", "cmd_id", cmd.ID, "requested_by_sub", cmd.RequestedBySub)
	_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandDone, "OBS Studio restarted and connected.", "")
}

func (d *Daemon) executeInstallFFmpeg(ctx context.Context, cmd cloudstore.Command) {
	fail := func(msg string) {
		d.logger.Warn("install_ffmpeg command failed", "cmd_id", cmd.ID, "err", msg)
		_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandFailed, msg, msg)
	}
	if d.cfg.InstallFFmpeg == nil {
		fail("This cab cannot install FFmpeg remotely.")
		return
	}
	_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandRunning, "Installing FFmpeg with winget…", "")
	d.controlMu.Lock()
	defer d.controlMu.Unlock()
	opCtx, cancel := context.WithTimeout(ctx, ffmpegInstallTimeout)
	defer cancel()
	ffBin, fpBin, err := d.cfg.InstallFFmpeg(opCtx)
	if err != nil {
		fail(err.Error())
		return
	}
	if d.dvr != nil {
		d.dvr.SetFFmpegPaths(ffBin, fpBin)
	}
	d.refreshFFmpegStatus()
	d.NotifyDVRChanged()
	d.logger.Info("Installed FFmpeg remotely", "cmd_id", cmd.ID, "ffmpeg", ffBin, "ffprobe", fpBin, "requested_by_sub", cmd.RequestedBySub)
	_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandDone, "FFmpeg is installed and ready.", "")
}

// deleteClips removes saved clips that the server no longer wants. A clip that is in use stays until
// the next reconcileClips.
func (d *Daemon) deleteClips(ids []string) {
	if d.dvr == nil {
		return
	}
	for _, id := range ids {
		d.mu.Lock()
		_, busy := d.activeClips[id]
		busy = busy || d.uploadingClips[id] > 0
		d.mu.Unlock()
		if busy {
			continue
		}
		if err := d.dvr.RemoveClip(id); err != nil {
			d.logger.Warn("Could not delete a saved clip", "clip_id", id, "err", err)
			continue
		}
		d.logger.Info("Deleted a saved clip", "clip_id", id)
	}
}

// reconcileClips asks the server which local clips have expired or been deleted, and removes them.
func (d *Daemon) reconcileClips(ctx context.Context) error {
	if d.dvr == nil {
		return nil
	}
	ids := d.dvr.ClipIDs(time.Now().Add(-clipReconcileMinAge))
	for len(ids) > 0 {
		batch := ids[:min(len(ids), clipReconcileBatch)]
		ids = ids[len(batch):]
		payload, err := json.Marshal(map[string]any{"clip_ids": batch})
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/clips/reconcile", bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := d.http.Do(req)
		if err != nil {
			return err
		}
		var reply struct {
			Delete []string `json:"delete"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("reconcile clips HTTP %d", resp.StatusCode)
		}
		if err != nil {
			return err
		}
		d.deleteClips(reply.Delete)
	}
	return nil
}

func (d *Daemon) reconcileClipsLoop(ctx context.Context) {
	for {
		wait := clipReconcileInterval
		if err := d.reconcileClips(ctx); err != nil && ctx.Err() == nil {
			d.logger.Warn("Could not check for expired clips", "err", err)
			wait = 5 * time.Minute
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
