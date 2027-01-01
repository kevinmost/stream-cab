// Package events is the diagnostic log that cabs and the server share. Everything in it is safe to
// store and to show to someone who is debugging: an event can only hold the fields listed in this
// file, and each field only accepts values of a fixed shape.
//
// Player names, game tags, account IDs, IP addresses, clip titles, scores and pictures have no field,
// so they cannot be logged. The cab checks every event before it is written, and the server checks
// again before it stores one.
package events

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Area is a kind of logging that a super-admin can switch off.
type Area string

const (
	AreaRecording  Area = "recording"
	AreaSongs      Area = "songs"
	AreaClips      Area = "clips"
	AreaUploads    Area = "uploads"
	AreaConnection Area = "connection"
	AreaWebsite    Area = "website"
)

// Areas lists every area in the order the super-admin page shows them.
var Areas = []Area{AreaRecording, AreaSongs, AreaClips, AreaUploads, AreaConnection, AreaWebsite}

// Level is how much of an area is logged.
type Level string

const (
	LevelOff    Level = "off"
	LevelErrors Level = "errors"
	LevelAll    Level = "all"
)

// ValidLevel reports whether l is a known level.
func ValidLevel(l Level) bool { return l == LevelOff || l == LevelErrors || l == LevelAll }

// Levels holds the level of each area. An area that is missing is logged in full.
type Levels map[Area]Level

// Allows reports whether an event of this area and severity should be kept.
func (l Levels) Allows(area Area, sev Severity) bool {
	switch l[area] {
	case LevelOff:
		return false
	case LevelErrors:
		return sev != SevInfo
	default:
		return true
	}
}

type Severity string

const (
	SevInfo  Severity = "info"
	SevWarn  Severity = "warn"
	SevError Severity = "error"
)

// Source says which program wrote an event.
type Source string

const (
	SourceCab    Source = "cab"
	SourceServer Source = "server"
)

// F holds the fields of an event.
type F map[string]any

// Event is one line of the log.
type Event struct {
	Time    time.Time `json:"t"`
	ID      string    `json:"id"`
	Source  Source    `json:"src"`
	Version string    `json:"v,omitempty"`
	Arcade  string    `json:"arcade,omitempty"`
	Cab     string    `json:"cab,omitempty"`
	Area    Area      `json:"area"`
	Sev     Severity  `json:"sev"`
	Kind    string    `json:"event"`
	// Repeats counts identical events that followed within a minute, up to Last. They are not
	// written on their own.
	Repeats int        `json:"repeats,omitempty"`
	Last    *time.Time `json:"last,omitempty"`
	Fields  F          `json:"f,omitempty"`
}

// Event kinds.
const (
	// Problem is any warning or error in the program's own log. It holds where in the code it came
	// from instead of the message.
	Problem = "problem"
	// LogsDropped marks a gap in the log.
	LogsDropped = "logs_dropped"

	DaemonStarted   = "daemon_started"
	DaemonStopping  = "daemon_stopping"
	DaemonUpdating  = "daemon_updating"
	CommandRun      = "command"
	SettingChanged  = "setting_changed"
	OBSState        = "obs_state"
	RecordingState  = "recording"
	RecordingSplit  = "recording_split"
	ChunkSaved      = "chunk_saved"
	FileIgnored     = "file_ignored"
	DiskState       = "disk_state"
	ScreenChanged   = "screen"
	SongStarted     = "song_started"
	SongEnded       = "song_ended"
	SongDropped     = "song_dropped"
	SongUpdated     = "song_updated"
	ResultRead      = "result_read"
	PlateChecked    = "plate_checked"
	GainsChecked    = "gains_checked"
	ClipClaimed     = "clip_claimed"
	ClipSource      = "clip_source"
	ClipSlice       = "clip_slice"
	ClipExtracted   = "clip_extracted"
	ClipFailed      = "clip_failed"
	UploadStarted   = "upload_started"
	UploadFinished  = "upload_finished"
	UploadFailed    = "upload_failed"
	ServerStarted   = "server_started"
	CabConnected    = "cab_connected"
	CabDisconnected = "cab_disconnected"
	CabState        = "cab_state"
	CabClockSkew    = "cab_clock_skew"
	AutoSaved       = "autosave_saved"
	AutoSaveSkipped = "autosave_skipped"
	ClipRequested   = "clip_requested"
	ClipStatus      = "clip_status"
	ClipDeleted     = "clip_deleted"
	UploadRequested = "upload_requested"
	UploadStatus    = "upload_status"
	HTTPError       = "http_error"
	ReportCreated   = "report_created"
)

type kindSpec struct {
	area   Area
	sev    Severity
	cab    bool
	server bool
	fields []string
}

var clipFields = []string{"clip_id", "clip_start", "clip_end"}

var kinds = map[string]kindSpec{
	// The area and severity of a problem depend on where it came from.
	Problem: {sev: SevWarn, cab: true, server: true, fields: []string{
		"at", "err_code", "err_src", "err_text", "http_status", "route", "clip_id", "job_id", "cmd_id"}},
	LogsDropped: {area: AreaConnection, sev: SevWarn, cab: true, server: true, fields: []string{
		"reason", "dropped", "day"}},

	DaemonStarted:  {area: AreaConnection, cab: true, fields: []string{"ffmpeg_ok", "update_pending"}},
	DaemonStopping: {area: AreaConnection, cab: true, fields: []string{"reason"}},
	DaemonUpdating: {area: AreaConnection, cab: true, fields: []string{"to_version"}},
	CommandRun:     {area: AreaConnection, server: true, fields: []string{"cmd_id", "command", "status"}},
	SettingChanged: {area: AreaConnection, cab: true, server: true, fields: []string{
		"setting", "on", "hours", "minutes"}},

	OBSState:       {area: AreaRecording, cab: true, fields: []string{"state", "obs_version", "restart_required"}},
	RecordingState: {area: AreaRecording, cab: true, fields: []string{"on"}},
	RecordingSplit: {area: AreaRecording, cab: true, fields: []string{"ok", "took_ms", "err_code", "err_src", "err_text"}},
	// A chunk is one recording file. gap_sec and overlap_sec compare it with the one before it.
	ChunkSaved: {area: AreaRecording, cab: true, fields: []string{
		"chunk_start", "chunk_end", "dur_sec", "size_bytes", "gap_sec", "overlap_sec"}},
	// FileIgnored is a video in the recording folder that is not part of the recording, such as an OBS replay.
	FileIgnored: {area: AreaRecording, cab: true, fields: []string{"reason", "chunk_end", "size_bytes"}},
	DiskState: {area: AreaRecording, sev: SevWarn, cab: true, fields: []string{
		"low_space", "auto_save_paused", "live_hours", "recordings_free_bytes", "data_free_bytes"}},

	ScreenChanged: {area: AreaSongs, cab: true, fields: []string{"screen", "was"}},
	SongStarted:   {area: AreaSongs, cab: true, fields: songFields},
	SongEnded:     {area: AreaSongs, cab: true, fields: songFields},
	SongUpdated:   {area: AreaSongs, cab: true, fields: songFields},
	SongDropped:   {area: AreaSongs, cab: true, fields: []string{"reason", "stage_first", "stage_last"}},
	ResultRead:    {area: AreaSongs, cab: true, fields: songFields},
	// PlateChecked says whether the plate that makes a song a pass was found next to a player's score.
	// It is logged again if that changes while the results are showing.
	PlateChecked: {area: AreaSongs, cab: true, fields: []string{"side", "chart", "song_start", "plate", "plate_match"}},
	// GainsChecked says whether a side's results showed a new best score and a Pumbility that went up.
	GainsChecked: {area: AreaSongs, cab: true, fields: []string{"side", "upscore", "pumbility"}},

	ClipClaimed: {area: AreaClips, cab: true, fields: append([]string{"want_sec", "waited_ms"}, clipFields...)},
	ClipSource: {area: AreaClips, cab: true, fields: []string{
		"clip_id", "method", "reason", "chunks", "footage_end", "recording_on"}},
	// ClipSlice is one piece of footage that a clip was cut from: in_sec to out_sec of the recording file
	// that runs from chunk_start to chunk_end.
	ClipSlice: {area: AreaClips, cab: true, fields: []string{
		"clip_id", "part", "chunks", "chunk_start", "chunk_end", "in_sec", "out_sec"}},
	ClipExtracted: {area: AreaClips, cab: true, fields: []string{
		"clip_id", "method", "want_sec", "dur_sec", "size_bytes", "chunks", "took_ms"}},
	ClipFailed: {area: AreaClips, sev: SevError, cab: true, fields: []string{
		"clip_id", "reason", "err_code", "err_src", "err_text", "footage_end", "chunks"}},

	UploadStarted:  {area: AreaUploads, cab: true, fields: []string{"job_id", "clip_id", "size_bytes", "dur_sec"}},
	UploadFinished: {area: AreaUploads, cab: true, fields: []string{"job_id", "clip_id", "size_bytes", "took_ms"}},
	UploadFailed: {area: AreaUploads, sev: SevError, cab: true, fields: []string{
		"job_id", "clip_id", "reason", "http_status", "err_code", "err_src", "err_text"}},

	ServerStarted:   {area: AreaConnection, server: true},
	CabConnected:    {area: AreaConnection, server: true, fields: []string{"cab_version"}},
	CabDisconnected: {area: AreaConnection, server: true, fields: []string{"dur_sec"}},
	CabState: {area: AreaRecording, server: true, fields: []string{
		"obs_connected", "state", "recording_on", "low_space", "auto_save_paused", "live_hours", "split_minutes",
		"split_supported", "ffmpeg_ok", "cab_version", "obs_version", "has_recording_error", "detection_on", "auto_save_on"}},
	CabClockSkew: {area: AreaConnection, sev: SevWarn, server: true, fields: []string{"skew_sec"}},

	AutoSaved: {area: AreaClips, server: true, fields: append([]string{
		"player", "side", "song", "chart", "song_start", "song_end", "outcome"}, clipFields...)},
	AutoSaveSkipped: {area: AreaClips, server: true, fields: []string{
		"player", "side", "reason", "song_start", "song_end", "outcome", "titled", "tagged"}},
	ClipRequested: {area: AreaClips, server: true, fields: append([]string{"player", "retry"}, clipFields...)},
	ClipStatus: {area: AreaClips, server: true, fields: []string{
		"clip_id", "status", "dur_sec", "want_sec", "size_bytes", "by_cab"}},
	ClipDeleted:     {area: AreaClips, server: true, fields: []string{"clip_id", "reason"}},
	UploadRequested: {area: AreaUploads, server: true, fields: []string{"job_id", "clip_id", "player", "retry"}},
	UploadStatus: {area: AreaUploads, server: true, fields: []string{
		"job_id", "clip_id", "status", "reason", "dur_sec", "size_bytes"}},

	HTTPError: {area: AreaWebsite, sev: SevError, server: true, fields: []string{
		"route", "http_status", "took_ms", "panic", "at"}},
	ReportCreated: {area: AreaWebsite, server: true, fields: []string{"problem", "clip_id", "player"}},
}

// songFields describe a song without saying who played it. P1 and P2 are the two sides of the cab.
var songFields = []string{
	"song", "titled", "song_start", "song_end", "stage_first", "stage_last", "result_at", "outcome", "start_guessed",
	"p1_chart", "p1_tagged", "p1_scored", "p2_chart", "p2_tagged", "p2_scored"}

var (
	uuidRe     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	eventIDRe  = regexp.MustCompile(`^[0-9a-f]{16}$`)
	playerRe   = regexp.MustCompile(`^p_[0-9a-f]{16}$`)
	chartRe    = regexp.MustCompile(`^(?:[SD][0-9]{1,2}|CO-OP)$`)
	dayRe      = regexp.MustCompile(`^20[0-9]{2}-[01][0-9]-[0-3][0-9]$`)
	versionRe  = regexp.MustCompile(`^(?:dev|v?[0-9]{1,4}(?:\.[0-9]{1,4}){1,2}(?:-(?:[0-9]{1,4}|g[0-9a-f]{7,12}|dirty|dev|(?:rc|beta|alpha)\.?[0-9]{0,3}))*)$`)
	locationRe = regexp.MustCompile(`^(?:internal|cmd)/(?:[a-z0-9_]{1,32}/){1,3}[a-z0-9_]{1,48}\.go:[0-9]{1,5}$`)
	routeRe    = regexp.MustCompile(`^[A-Z]{3,7} /[A-Za-z0-9_./{}$-]{0,120}$`)
	scopeRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	// notTitleRe finds long numbers, host names, addresses and tokens. "pt.2" is fine.
	notTitleRe = regexp.MustCompile(`[0-9]{5,}|[0-9]\.[^ ]|\.[A-Za-z]|:[^ ]|[^ ]{25,}`)
)

type validator func(any) (any, bool)

// fieldSpecs is the full list of fields. A field that is not here cannot be logged.
var fieldSpecs = map[string]validator{
	"clip_id": matching(uuidRe), "job_id": matching(uuidRe), "cmd_id": matching(uuidRe),
	"player": matching(playerRe), "side": oneOf("P1", "P2"),
	"p1_chart": matching(chartRe), "p2_chart": matching(chartRe), "chart": matching(chartRe),
	"song":        songTitle,
	"at":          matching(locationRe),
	"route":       matching(routeRe),
	"day":         matching(dayRe),
	"obs_version": matching(versionRe), "cab_version": matching(versionRe),
	"to_version": matching(versionRe),

	"err_code": oneOf(errCodes...), "err_src": oneOf(errSources...), "err_text": errText,

	"clip_start": timestamp, "clip_end": timestamp, "song_start": timestamp, "song_end": timestamp,
	"stage_first": timestamp, "stage_last": timestamp, "result_at": timestamp,
	"chunk_start": timestamp, "chunk_end": timestamp, "footage_end": timestamp,

	"on": boolean, "ok": boolean, "retry": boolean, "by_cab": boolean, "panic": boolean,
	"titled": boolean, "tagged": boolean, "start_guessed": boolean,
	"p1_tagged": boolean, "p1_scored": boolean, "p2_tagged": boolean, "p2_scored": boolean, "upscore": boolean,
	"low_space": boolean, "auto_save_paused": boolean, "restart_required": boolean, "ffmpeg_ok": boolean,
	"update_pending": boolean, "obs_connected": boolean, "recording_on": boolean,
	"split_supported": boolean, "has_recording_error": boolean, "detection_on": boolean, "auto_save_on": boolean,

	"http_status": number(0, 999), "dropped": number(0, 1e9), "chunks": number(0, 1e5), "part": number(0, 1e5),
	"hours": number(0, 1000), "minutes": number(0, 1e4), "live_hours": number(0, 1000), "split_minutes": number(0, 1e4),
	"dur_sec": number(0, 1e7), "want_sec": number(0, 1e6), "skew_sec": number(-1e9, 1e9),
	"in_sec": number(0, 1e6), "out_sec": number(0, 1e6), "gap_sec": number(0, 1e7), "overlap_sec": number(0, 1e7),
	"took_ms": number(0, 1e9), "waited_ms": number(0, 1e9),
	"size_bytes": number(0, 1e14), "recordings_free_bytes": number(0, 1e15), "data_free_bytes": number(0, 1e15),

	"screen": oneOf(screens...), "was": oneOf(screens...),
	// The screen that ended the song, not how well anyone played.
	"outcome": oneOf("result_screen", "fail_screen", "ended_early"),
	// Whether a plate was there and its name could be read, not which plate it was. "blank" means text
	// recognition found nothing in it, and "misread" that it found something else.
	"plate": oneOf("read", "misread", "blank", "not_seen"),
	// How much that spot looks like a plate, from 0 to 100. From 75 it counts as one.
	"plate_match": number(0, 100),
	// What the rating did, not what it is.
	"pumbility": oneOf("up", "same", "not_read"),
	"method":    oneOf("recording", "live_view", "none"),
	"state":     oneOf("not_installed", "not_running", "websocket_disabled", "auth_failed", "connected", "other"),
	"status":    oneOf("pending", "queued", "extracting", "uploading", "ready", "running", "done", "failed"),
	"command":   oneOf("split_now", "test_detection", "restart", "configure_obs", "launch_obs", "restart_obs", "install_ffmpeg", "send_logs"),
	"setting":   oneOf("live_retention", "split_length", "keep_recording", "low_bandwidth", "detection", "log_upload", "log_levels", "logging"),
	"problem":   oneOf(ReportProblems...),
	"reason":    oneOf(reasons...),
}

var screens = []string{"none", "song_select", "stage", "demo", "fail", "result", "play_result", "basic_select", "basic_result"}

// ReportProblems are the choices a player has when they report a problem.
var ReportProblems = []string{
	"missing_clip", "wrong_song", "cut_short", "wrong_player", "bad_video", "wont_play", "upload_failed", "other"}

// reasons explain a decision. They are the same words the code uses, so that they can be searched for.
var reasons = []string{
	"other",
	// Auto-save.
	"no_linked_players", "no_players_read", "tag_not_read", "tag_not_linked", "no_permission", "linked_after_song",
	"cab_low_space", "clip_limit", "footage_missing", "too_short", "store_error",
	"song_ended_early",
	// Songs.
	"demo_play", "barely_played", "basic_mode",
	// Clips.
	"no_footage", "footage_starts_late", "footage_ends_early", "footage_gap", "extract_failed", "output_too_short", "output_too_long",
	"too_long", "by_player", "replaced",
	// Uploads.
	"missing_file", "youtube_error", "upload_failed", "youtube_not_connected", "daemon_restarted",
	// Reasons that YouTube gives.
	"videoTooLong", "quotaExceeded", "uploadLimitExceeded", "youtubeSignupRequired", "forbidden",
	"insufficientPermissions", "authError", "rateLimitExceeded", "backendError",
	// Program.
	"restart", "update", "rollback", "shutdown", "busy", "full", "cab_day_full",
	"replay", "not_a_recording",
}

// Known reports whether code is a value that the "reason" field accepts.
func Known(code string) bool { return slices.Contains(reasons, code) }

func matching(re *regexp.Regexp) validator {
	return func(v any) (any, bool) {
		s, ok := v.(string)
		return s, ok && re.MatchString(s)
	}
}

func oneOf(allowed ...string) validator {
	set := make(map[string]struct{}, len(allowed))
	for _, s := range allowed {
		set[s] = struct{}{}
	}
	return func(v any) (any, bool) {
		s, ok := v.(string)
		if !ok {
			return nil, false
		}
		_, ok = set[s]
		return s, ok
	}
}

func boolean(v any) (any, bool) {
	b, ok := v.(bool)
	return b, ok
}

func number(lo, hi float64) validator {
	return func(v any) (any, bool) {
		var f float64
		switch n := v.(type) {
		case int:
			f = float64(n)
		case int64:
			f = float64(n)
		case float64:
			f = n
		default:
			return nil, false
		}
		if math.IsNaN(f) || f < lo || f > hi {
			return nil, false
		}
		return math.Round(f*1000) / 1000, true
	}
}

func timestamp(v any) (any, bool) {
	var t time.Time
	switch x := v.(type) {
	case time.Time:
		t = x
	case string:
		parsed, err := time.Parse(time.RFC3339Nano, x)
		if err != nil {
			return nil, false
		}
		t = parsed
	default:
		return nil, false
	}
	if t.Year() < 2020 || t.Year() > 2100 {
		return nil, false
	}
	return t.UTC().Truncate(time.Millisecond).Format(time.RFC3339Nano), true
}

const maxSongTitle = 80

// songTitle accepts a title that was read from the screen, unless it could be something else that was
// on the screen, such as a game tag.
func songTitle(v any) (any, bool) {
	s, ok := v.(string)
	if !ok {
		return nil, false
	}
	s = strings.Join(strings.Fields(s), " ")
	if s == "" || utf8.RuneCountInString(s) > maxSongTitle || !utf8.ValidString(s) || notTitleRe.MatchString(s) {
		return nil, false
	}
	letters := false
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			letters = true
		case strings.ContainsRune(" -'’!?.,:&()+~*%", r):
		default:
			return nil, false
		}
	}
	return s, letters
}

// SongTitle returns title if it is safe to log, or "" if it is not. It is dropped if it matches a name
// or tag that is known to belong to a player.
func SongTitle(title string, playerNames ...string) string {
	clean, ok := songTitle(title)
	if !ok {
		return ""
	}
	s := clean.(string)
	key := nameKey(s)
	for _, name := range playerNames {
		base, _, _ := strings.Cut(name, "#")
		for _, n := range []string{nameKey(name), nameKey(base)} {
			// A short name could be part of many titles, so it has to match on its own.
			if n != "" && (n == key || (len(n) >= 4 && strings.Contains(key, n))) {
				return ""
			}
		}
	}
	return s
}

// Chart returns chart if it is a known kind of chart, such as S21, or "" if it is not.
func Chart(chart string) string {
	if !chartRe.MatchString(chart) {
		return ""
	}
	return chart
}

// Tidy sorts events by time and leaves out copies of the same event.
func Tidy(evs []Event) []Event { return tidy(evs) }

func nameKey(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
}

// Sanitize returns a copy of ev that holds only approved fields, or false if it is not a known event.
// It is the only way into a log file.
func Sanitize(ev Event) (Event, bool) {
	spec, ok := kinds[ev.Kind]
	if !ok || (ev.Source == SourceCab && !spec.cab) || (ev.Source == SourceServer && !spec.server) ||
		(ev.Source != SourceCab && ev.Source != SourceServer) {
		return Event{}, false
	}
	out := Event{
		Time: ev.Time.UTC().Truncate(time.Millisecond), ID: ev.ID, Source: ev.Source, Kind: ev.Kind,
		Area: spec.area, Sev: spec.sev,
	}
	if out.Time.Year() < 2020 || out.Time.Year() > 2100 {
		return Event{}, false
	}
	if !eventIDRe.MatchString(out.ID) {
		out.ID = newEventID()
	}
	if versionRe.MatchString(ev.Version) {
		out.Version = ev.Version
	}
	if scopeRe.MatchString(ev.Arcade) {
		out.Arcade = ev.Arcade
	}
	if scopeRe.MatchString(ev.Cab) {
		out.Cab = ev.Cab
	}
	if out.Area == "" {
		out.Area = AreaConnection
		if slices.Contains(Areas, ev.Area) {
			out.Area = ev.Area
		}
	}
	if out.Sev == "" {
		out.Sev = SevInfo
	}
	// An event can be more serious than usual, but not less.
	if ev.Sev == SevError || (ev.Sev == SevWarn && out.Sev == SevInfo) {
		out.Sev = ev.Sev
	}
	if ev.Repeats > 0 && ev.Last != nil && !ev.Last.Before(ev.Time) && ev.Last.Sub(ev.Time) <= 24*time.Hour {
		last := ev.Last.UTC().Truncate(time.Millisecond)
		out.Repeats, out.Last = min(ev.Repeats, 1e6), &last
	}
	for _, name := range spec.fields {
		v, present := ev.Fields[name]
		if !present || v == nil || v == "" || (name == "route" && ev.Source != SourceServer) {
			continue
		}
		clean, valid := fieldSpecs[name](v)
		if !valid {
			continue
		}
		if out.Fields == nil {
			out.Fields = F{}
		}
		out.Fields[name] = clean
	}
	if out.Fields != nil && out.Fields["err_text"] != nil && !textApproved(out.Fields["err_src"]) {
		delete(out.Fields, "err_text")
	}
	return out, true
}

// key identifies events that are the same apart from when they happened and how long they took.
func (e Event) key() string {
	same := maps.Clone(e.Fields)
	delete(same, "took_ms")
	delete(same, "waited_ms")
	fields, _ := json.Marshal(same)
	return strings.Join([]string{e.Arcade, e.Cab, e.Kind, string(e.Sev), string(fields)}, "|")
}

func newEventID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// PlayerID scrambles an account ID so that one player's events can be told apart from another's
// without saying who they are. Only the server knows the secret, and the result differs per arcade.
func PlayerID(secret []byte, arcade, userSub string) string {
	if userSub == "" {
		return ""
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("log-player\x00" + arcade + "\x00" + userSub))
	return "p_" + hex.EncodeToString(mac.Sum(nil)[:8])
}
