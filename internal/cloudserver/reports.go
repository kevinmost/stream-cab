package cloudserver

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/events"
	"github.com/kevinmost/stream-cab/internal/gamedetect"
)

const (
	maxReportsPerDay   = 5
	maxReportNoteRunes = 500
	// maxReportEventBytes keeps a report far below Firestore's 1 MiB document limit.
	maxReportEventBytes = 300 << 10
	reportCodePrefix    = "SC-"
	reportCodeChars     = 4

	// A report without a clip is about songs around the time the player picked.
	reportTimeSlack = 30 * time.Minute
	// Events from a while before and after the clip often explain what happened to it.
	reportLead = 15 * time.Minute
	reportTail = 45 * time.Minute
)

// reportFacts is what the server knew when a player reported a problem. Like the log, it has no names,
// game tags, scores or titles of clips.
type reportFacts struct {
	ServerVersion string `json:"server_version"`
	CabVersion    string `json:"cab_version,omitempty"`
	OBSVersion    string `json:"obs_version,omitempty"`
	Online        bool   `json:"online"`
	OBSConnected  bool   `json:"obs_connected"`
	RecordingOn   bool   `json:"recording_on"`
	DetectionOn   bool   `json:"detection_on"`
	AutoSaveOn    bool   `json:"auto_save_on"`
	LowSpace      bool   `json:"low_space"`
	LiveHours     int    `json:"live_hours"`
	// LogUpload is whether the cab sends its own events, and LoggingOn whether anything is logged.
	LogUpload bool `json:"log_upload"`
	LoggingOn bool `json:"logging_on"`

	// Player is the scrambled ID of whoever reported the problem.
	Player string `json:"player"`
	// TagLinked is whether they linked a game tag for this cab's game.
	TagLinked bool `json:"tag_linked"`

	Clip *reportClip `json:"clip,omitempty"`
	// Songs and Footage are what the cab last sent about that time.
	Songs   []reportSong `json:"songs"`
	Footage []reportSpan `json:"footage"`
}

type reportClip struct {
	ID        string    `json:"id"`
	Status    string    `json:"status"`
	AutoSaved bool      `json:"auto_saved"`
	Start     time.Time `json:"start"`
	End       time.Time `json:"end"`
	WantSec   float64   `json:"want_sec"`
	DurSec    float64   `json:"dur_sec"`
	SizeBytes int64     `json:"size_bytes"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type reportSong struct {
	Start    time.Time      `json:"start"`
	End      time.Time      `json:"end"`
	ResultAt time.Time      `json:"result_at,omitzero"`
	Outcome  string         `json:"outcome"`
	Song     string         `json:"song,omitempty"`
	Players  []reportPlayer `json:"players"`
}

type reportPlayer struct {
	Side  string `json:"side,omitempty"`
	Chart string `json:"chart,omitempty"`
	// Tag is "not_read", "not_linked", "linked" or "reporter".
	Tag    string `json:"tag"`
	Scored bool   `json:"scored"`
}

type reportSpan struct {
	Kind  string    `json:"kind"` // recording or live_view
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	Bytes int64     `json:"bytes,omitempty"`
}

func newReportCode() (string, error) {
	var buf [reportCodeChars]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	for i, b := range buf {
		buf[i] = inviteCodeAlphabet[int(b)%len(inviteCodeAlphabet)]
	}
	return reportCodePrefix + string(buf[:]), nil
}

// cleanNote keeps a player's note to plain text on one line.
func cleanNote(raw string) string {
	note := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, raw)
	return strings.Join(strings.Fields(note), " ")
}

// handleCreateReport saves a player's problem report and returns the code that finds it.
func (s *Server) handleCreateReport(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	if msg := s.approvedAccessError(r.Context(), arcade, u.GoogleSub); msg != "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": msg})
		return
	}
	var req struct {
		Problem string `json:"problem"`
		ClipID  string `json:"clip_id"`
		CabID   string `json:"cab_id"`
		// Time is roughly when they played, for a report that is not about a clip.
		Time string `json:"time"`
		Note string `json:"note"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	if !slices.Contains(events.ReportProblems, req.Problem) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Choose what went wrong."})
		return
	}
	note := cleanNote(req.Note)
	if len([]rune(note)) > maxReportNoteRunes {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "The note must be 500 characters or fewer."})
		return
	}

	now := time.Now().UTC()
	rep := cloudstore.ProblemReport{
		ArcadeSlug: arcade.Slug, CabID: req.CabID, UserSub: u.GoogleSub, Problem: req.Problem, Note: note,
		CreatedAt: now, ExpiresAt: now.Add(cloudstore.ReportRetention),
	}
	var clip *cloudstore.Clip
	if req.ClipID != "" {
		found, err := s.store.GetClip(r.Context(), req.ClipID)
		if err != nil || found.UserSub != u.GoogleSub || found.ArcadeSlug != arcade.Slug {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Clip not found."})
			return
		}
		clip = &found
		rep.ClipID, rep.CabID, rep.StartTime, rep.EndTime = found.ID, found.CabID, found.StartTime.UTC(), found.EndTime.UTC()
	} else {
		at, err := parseRFC3339Flexible(req.Time)
		if err != nil || at.After(now.Add(5*time.Minute)) || now.Sub(at) > cloudstore.ReportRetention {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Choose when you played, within the last 14 days."})
			return
		}
		rep.StartTime, rep.EndTime = at.UTC().Add(-reportTimeSlack), at.UTC().Add(reportTimeSlack)
	}
	cab, err := s.store.GetCab(r.Context(), rep.CabID)
	if err != nil || cab.ArcadeSlug != arcade.Slug {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
		return
	}

	unlock := s.lockPlayerClipLimit("_reports", u.GoogleSub)
	defer unlock()
	n, err := s.store.CountProblemReports(r.Context(), u.GoogleSub, now.Add(-24*time.Hour))
	if err != nil {
		s.cfg.Logger.Error("CountProblemReports failed", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save the report."})
		return
	}
	if n >= maxReportsPerDay {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "You already sent 5 reports today. Try again tomorrow."})
		return
	}

	facts, err := json.Marshal(s.reportFacts(r.Context(), cab, clip, rep))
	if err != nil {
		s.cfg.Logger.Error("Describing a problem report failed", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save the report."})
		return
	}
	rep.FactsJSON = string(facts)
	evs, err := s.reportEvents(rep, now)
	if err != nil {
		s.cfg.Logger.Warn("Reading events for a problem report failed", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
	}
	rep.EventsGz = packEvents(evs, rep.StartTime.Add(rep.EndTime.Sub(rep.StartTime)/2), maxReportEventBytes)

	for range 10 {
		if rep.Code, err = newReportCode(); err != nil {
			break
		}
		if err = s.store.CreateProblemReport(r.Context(), rep); !errors.Is(err, cloudstore.ErrAlreadyExists) {
			break
		}
	}
	if err != nil {
		s.cfg.Logger.Error("CreateProblemReport failed", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save the report."})
		return
	}
	s.logCab(cab, events.ReportCreated, events.F{
		"problem": rep.Problem, "clip_id": rep.ClipID, "player": s.playerLogID(arcade.Slug, u.GoogleSub)})
	writeJSON(w, http.StatusCreated, map[string]any{"code": rep.Code, "expires_at": rep.ExpiresAt})
}

func (s *Server) reportFacts(ctx context.Context, cab cloudstore.Cab, clip *cloudstore.Clip, rep cloudstore.ProblemReport) reportFacts {
	f := reportFacts{
		ServerVersion: s.cfg.ServerVersion, CabVersion: cab.DaemonVersion, OBSVersion: cab.OBSVersion,
		Online: cab.Online(rep.CreatedAt), OBSConnected: cab.OBSConnected, RecordingOn: cab.RecordingActive,
		DetectionOn: cab.GameType != "" && cab.OBSCaptureSource != "", AutoSaveOn: !cab.AutoSaveDisabled,
		LiveHours: cab.LiveHours(), LogUpload: cab.LogUpload, LoggingOn: s.cfg.Diagnostics.on(),
		Player: s.playerLogID(rep.ArcadeSlug, rep.UserSub),
		Songs:  []reportSong{}, Footage: []reportSpan{},
	}
	if st := cabStorage(cab); st != nil {
		f.LowSpace = st.LowSpace
	}
	if clip != nil {
		f.Clip = &reportClip{
			ID: clip.ID, Status: string(clip.Status), AutoSaved: clip.AutoSaved, Start: clip.StartTime.UTC(), End: clip.EndTime.UTC(),
			WantSec: clip.EndTime.Sub(clip.StartTime).Seconds(), DurSec: clip.DurationSec, SizeBytes: clip.SizeBytes,
			CreatedAt: clip.CreatedAt.UTC(), UpdatedAt: clip.UpdatedAt.UTC(),
		}
	}
	profiles, err := s.store.ListArcadeProfiles(ctx, rep.ArcadeSlug)
	if err != nil {
		s.cfg.Logger.Warn("ListArcadeProfiles failed during a problem report", "cab_id", cab.ID, "err", err)
		return f // Without the names, song titles cannot be checked.
	}
	var names []string
	myTag := ""
	for _, p := range profiles {
		tag := p.GameTags[cab.GameType]
		names = append(names, p.DisplayName, tag)
		if p.UserSub == rep.UserSub {
			myTag = tag
		}
	}
	f.TagLinked = myTag != ""
	tl, err := s.getCabTimelineCached(ctx, cab.ID)
	if err != nil {
		if !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Warn("Reading the timeline for a problem report failed", "cab_id", cab.ID, "err", err)
		}
		return f
	}
	from, to := rep.StartTime.Add(-reportLead), rep.EndTime.Add(reportLead)
	overlaps := func(start, end time.Time) bool { return start.Before(to) && end.After(from) }
	for _, song := range tl.Songs {
		if !overlaps(song.StartTime, song.EndTime) {
			continue
		}
		out := reportSong{Start: song.StartTime.UTC(), End: song.EndTime.UTC(), ResultAt: song.ResultAt.UTC(), Outcome: outcomeCode(song.Outcome), Players: []reportPlayer{}}
		songNames := names
		for _, p := range resolveAutoSaveSongPlayers(song, tl.Annotations) {
			tag := "not_read"
			if p.RawTag != "" {
				songNames = append(slices.Clip(songNames), p.RawTag)
				tag = "not_linked"
				if gamedetect.TagsMatch(myTag, p.RawTag) {
					tag = "reporter"
				} else if slices.ContainsFunc(profiles, func(prof cloudstore.ArcadeProfile) bool {
					return gamedetect.TagsMatch(prof.GameTags[cab.GameType], p.RawTag)
				}) {
					tag = "linked"
				}
			}
			out.Players = append(out.Players, reportPlayer{Side: sideCode(p.Side), Chart: events.Chart(p.Chart), Tag: tag, Scored: p.Score > 0})
		}
		out.Song = events.SongTitle(song.Title, songNames...)
		f.Songs = append(f.Songs, out)
	}
	for _, ch := range tl.Chunks {
		if overlaps(ch.StartTime, ch.EndTime) {
			f.Footage = append(f.Footage, reportSpan{Kind: "recording", Start: ch.StartTime.UTC(), End: ch.EndTime.UTC(), Bytes: ch.SizeBytes})
		}
	}
	for _, sp := range mergeRecordedSpans(nil, tl.HLSGenerations) {
		if overlaps(sp.start, sp.end) {
			f.Footage = append(f.Footage, reportSpan{Kind: "live_view", Start: sp.start, End: sp.end})
		}
	}
	return f
}

// reportEvents returns the events around a report's time, and all later ones about its clip.
func (s *Server) reportEvents(rep cloudstore.ProblemReport, now time.Time) ([]events.Event, error) {
	d := s.cfg.Diagnostics
	if d == nil {
		return nil, nil
	}
	d.rec.Flush()
	from, to := rep.StartTime.Add(-reportLead), rep.EndTime.Add(reportTail)
	end := to
	if rep.ClipID != "" && now.After(to) {
		end = now
	}
	evs, err := d.timeline(rep.ArcadeSlug, []string{rep.CabID}, from, end)
	return slices.DeleteFunc(evs, func(ev events.Event) bool {
		return ev.Time.After(to) && ev.Fields["clip_id"] != rep.ClipID
	}), err
}

// packEvents compresses events. If they do not fit, it leaves out the ones furthest from middle.
func packEvents(evs []events.Event, middle time.Time, limit int) []byte {
	kept := slices.Clone(evs)
	slices.SortStableFunc(kept, func(a, b events.Event) int {
		return cmp.Compare(a.Time.Sub(middle).Abs(), b.Time.Sub(middle).Abs())
	})
	for {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		err := errors.Join(json.NewEncoder(zw).Encode(kept), zw.Close())
		if err != nil || len(kept) == 0 {
			return nil
		}
		if buf.Len() <= limit {
			return buf.Bytes()
		}
		kept = kept[:min(len(kept)*3/4, len(kept)-1)]
	}
}

func unpackEvents(raw []byte) ([]events.Event, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	var evs []events.Event
	err = json.NewDecoder(io.LimitReader(zr, 64<<20)).Decode(&evs)
	return evs, err
}
