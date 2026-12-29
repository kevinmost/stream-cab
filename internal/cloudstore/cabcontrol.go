package cloudstore

import "time"

// Defaults and limits of the cab settings that admins can change.
const (
	DefaultLiveRetentionHours = 6
	MinLiveRetentionHours     = 1
	// MaxLiveRetentionHours keeps a cab's timeline within Firestore's 1 MiB document limit.
	MaxLiveRetentionHours = 24

	DefaultClipRetentionDays = 1
	MinClipRetentionDays     = 1
	MaxClipRetentionDays     = 30

	DefaultMaxClipsPerUser = 50
	MinMaxClipsPerUser     = 10
	MaxMaxClipsPerUser     = 500

	DefaultSplitMinutes = 5
	// MinSplitMinutes limits how many chunks a 24-hour timeline can hold.
	MinSplitMinutes = 3
	// MaxSplitMinutes is as much as one chunk's filmstrip covers.
	MaxSplitMinutes = 15

	// ReserveDiskBytes is the free space a cab keeps by deleting live view footage early.
	ReserveDiskBytes int64 = 10 << 30

	// MaxClipDuration caps individual clip extraction length.
	MaxClipDuration = 4 * time.Hour

	OBSStateNotInstalled      = "not_installed"
	OBSStateNotRunning        = "not_running"
	OBSStateWebSocketDisabled = "websocket_disabled"
	OBSStateAuthFailed        = "auth_failed"
	OBSStateConnected         = "connected"
)

// OBSChange is one OBS setting that differs from what Stream Cab recommends.
type OBSChange struct {
	Label   string `json:"label" firestore:"label"`
	Current string `json:"current" firestore:"current"`
	Desired string `json:"desired" firestore:"desired"`
}

// CabStorage is what a cab measured on its disks. Rates are zero until there is enough footage.
type CabStorage struct {
	RecordingsFreeBytes  int64 `json:"recordings_free_bytes" firestore:"recordings_free_bytes"`
	RecordingsTotalBytes int64 `json:"recordings_total_bytes" firestore:"recordings_total_bytes"`
	DataFreeBytes        int64 `json:"data_free_bytes" firestore:"data_free_bytes"`
	DataTotalBytes       int64 `json:"data_total_bytes" firestore:"data_total_bytes"`
	// SameDrive means that OBS recordings and Stream Cab's own files share one drive.
	SameDrive bool `json:"same_drive" firestore:"same_drive"`

	RecordingsBytes int64 `json:"recordings_bytes" firestore:"recordings_bytes"`
	PreviewBytes    int64 `json:"preview_bytes" firestore:"preview_bytes"`
	ClipsBytes      int64 `json:"clips_bytes" firestore:"clips_bytes"`

	RecordingsBytesPerHour int64 `json:"recordings_bytes_per_hour" firestore:"recordings_bytes_per_hour"`
	PreviewBytesPerHour    int64 `json:"preview_bytes_per_hour" firestore:"preview_bytes_per_hour"`
	ClipBytesPerDay        int64 `json:"clip_bytes_per_day" firestore:"clip_bytes_per_day"`

	// LiveHours is how much live view the cab keeps now, which is less than the setting when LowSpace.
	LiveHours      float64 `json:"live_hours" firestore:"live_hours"`
	LowSpace       bool    `json:"low_space" firestore:"low_space"`
	AutoSavePaused bool    `json:"auto_save_paused" firestore:"auto_save_paused"`
}

// Fits reports whether keeping liveHours of live view and clipDays of clips leaves the reserve free
// on every drive. Space that Stream Cab already uses counts as available.
func (s CabStorage) Fits(liveHours, clipDays int) bool {
	live, days := int64(liveHours), int64(clipDays)
	recordings := s.RecordingsBytesPerHour * live
	data := s.PreviewBytesPerHour*live + s.ClipBytesPerDay*days
	recordingsRoom := s.RecordingsFreeBytes + s.RecordingsBytes - ReserveDiskBytes
	dataRoom := s.DataFreeBytes + s.PreviewBytes + s.ClipsBytes - ReserveDiskBytes
	if s.SameDrive {
		return recordings+data <= recordingsRoom+s.PreviewBytes+s.ClipsBytes
	}
	return recordings <= recordingsRoom && data <= dataRoom
}

// CabReport is the part of a cab's status that only the admin page and the server's own rules use.
type CabReport struct {
	SplitMinutes       int         `json:"split_minutes" firestore:"split_minutes"`
	KeepRecording      bool        `json:"keep_recording" firestore:"keep_recording"`
	OBSChanges         []OBSChange `json:"obs_changes,omitempty" firestore:"obs_changes,omitempty"`
	Storage            *CabStorage `json:"storage,omitempty" firestore:"storage,omitempty"`
	OBSState           string      `json:"obs_state,omitempty" firestore:"obs_state,omitempty"`
	OBSRunning         bool        `json:"obs_running,omitempty" firestore:"obs_running,omitempty"`
	OBSDetail          string      `json:"obs_detail,omitempty" firestore:"obs_detail,omitempty"`
	OBSRestartRequired bool        `json:"obs_restart_required,omitempty" firestore:"obs_restart_required,omitempty"`
	FFmpegAvailable    bool        `json:"ffmpeg_available,omitempty" firestore:"ffmpeg_available,omitempty"`
	WingetAvailable    bool        `json:"winget_available,omitempty" firestore:"winget_available,omitempty"`
	// EventLog means that the cab keeps a diagnostic log and can send it.
	EventLog bool `json:"event_log,omitempty" firestore:"event_log,omitempty"`
}

func orDefault(v, fallback int) int {
	if v > 0 {
		return v
	}
	return fallback
}

// LiveHours is how many hours of live view the cab is set to keep. Until an admin saves a value, the
// cab's own configuration decides.
func (c Cab) LiveHours() int {
	return orDefault(c.LiveRetentionHours, orDefault(c.DVRRetentionHours, DefaultLiveRetentionHours))
}

// ClipDays is how many days new clips are kept.
func (c Cab) ClipDays() int { return orDefault(c.ClipRetentionDays, DefaultClipRetentionDays) }

// ClipRetention is ClipDays as a duration.
func (c Cab) ClipRetention() time.Duration { return time.Duration(c.ClipDays()) * 24 * time.Hour }

// ClipLimit is how many clips each player can have on this cab.
func (c Cab) ClipLimit() int { return orDefault(c.MaxClipsPerUser, DefaultMaxClipsPerUser) }

// SplitLength is the recording split interval in minutes.
func (c Cab) SplitLength() int {
	reported := 0
	if c.Report != nil {
		reported = c.Report.SplitMinutes
	}
	return orDefault(c.SplitMinutes, orDefault(reported, DefaultSplitMinutes))
}

// KeepsRecording reports whether the cab keeps OBS recording.
func (c Cab) KeepsRecording() bool {
	if c.KeepRecording != nil {
		return *c.KeepRecording
	}
	return c.Report == nil || c.Report.KeepRecording
}
