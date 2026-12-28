package cloudserver

import (
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/demo"
	"github.com/kevinmost/stream-cab/internal/gamedetect"
)

// The public demo is a page, a looping playlist and some video files. Its account, cabs and edits
// exist only in the visitor's browser (web/src/demo), so nothing here reads the store or a session.
const (
	demoSlug       = "demo"
	demoAltSlug    = "test" // redirects to demoSlug
	demoArcadeName = "Demo Arcade"
)

// demoFeeds maps each recording to how far it is shifted, in halves of the loop, so that the two
// demo cabs show different moments of the same footage.
var demoFeeds = map[string]int64{"1": 0, "2": 1}

func isDemoSlug(slug string) bool { return slug == demoSlug || slug == demoAltSlug }

// validateNewSlug is cloudstore.ValidateSlug for arcades that do not exist yet. The demo's names
// are refused only here, so that an instance that already uses one of them keeps working.
func validateNewSlug(raw string) (string, error) {
	slug, err := cloudstore.ValidateSlug(raw)
	if err == nil && isDemoSlug(slug) {
		return "", errors.New("slug \"" + slug + "\" is reserved")
	}
	return slug, err
}

// EnableDemo turns on the public demo with the given footage.
func (s *Server) EnableDemo(b *demo.Bundle) { s.demo.Store(b) }

// serveDemoPage handles the demo's page URLs. It returns false if slug is not one of them or the
// demo is off.
func (s *Server) serveDemoPage(w http.ResponseWriter, r *http.Request, fsys fs.FS, slug, mode string) bool {
	if !isDemoSlug(slug) || s.demo.Load() == nil {
		return false
	}
	if slug == demoAltSlug {
		target := "/a/" + demoSlug
		if mode == "admin" {
			target = "/admin/" + demoSlug
		}
		http.Redirect(w, r, target, http.StatusFound)
		return true
	}
	cfg := s.arcadePageConfig(r, cloudstore.Arcade{Slug: demoSlug, Name: demoArcadeName}, mode)
	cfg["demo"] = true
	s.serveHTMLWithConfig(w, r, fsys, "index.html", cfg)
	return true
}

func (s *Server) registerDemoRoutes() {
	handle := func(pattern string, h func(http.ResponseWriter, *http.Request, *demo.Bundle)) {
		s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			b := s.demo.Load()
			if b == nil {
				http.NotFound(w, r)
				return
			}
			h(w, r, b)
		})
	}
	handle("GET /demo/state", s.handleDemoState)
	handle("GET /demo/files/{name}", handleDemoFile)
	handle("GET /demo/hls/{feed}/playlist.m3u8", handleDemoPlaylist)
	handle("GET /demo/hls/{feed}/files/{name}", handleDemoFile)
}

type demoSongView struct {
	cloudstore.DVRSongAnnotation
	// ResultAt replaces the annotation's own with the one that players get.
	ResultAt time.Time `json:"result_at,omitzero"`
	Index    int       `json:"index"`
}

type demoFeedView struct {
	Chunks         []dvrChunkView             `json:"chunks"`
	HLSGenerations []cloudstore.HLSGeneration `json:"hls_generations"`
	HLSPlaylistURL string                     `json:"hls_playlist_url"`
	Annotations    []cloudstore.DVRAnnotation `json:"annotations"`
	Songs          []demoSongView             `json:"songs"`
}

type demoSongClipView struct {
	VideoURL     string `json:"video_url"`
	ThumbnailURL string `json:"thumbnail_url"`
	// Offsets are from the start of the song.
	StartOffsetMs int64 `json:"start_offset_ms"`
	EndOffsetMs   int64 `json:"end_offset_ms"`
	SizeBytes     int64 `json:"size_bytes"`
}

func demoFileURL(b *demo.Bundle, name string) string {
	return "/demo/files/" + url.PathEscape(name) + "?v=" + url.QueryEscape(b.Rev)
}

func demoTimeline(b *demo.Bundle, feed string, now time.Time) (cloudstore.CabTimeline, []demo.TimelineSong, bool) {
	halves, ok := demoFeeds[feed]
	if !ok {
		return cloudstore.CabTimeline{}, nil, false
	}
	tl, songs := b.Timeline(now, b.LoopDuration()*time.Duration(halves)/2)
	return tl, songs, true
}

func demoState(b *demo.Bundle, now time.Time, serverVersion string) map[string]any {
	feeds := make(map[string]demoFeedView, len(demoFeeds))
	for feed := range demoFeeds {
		tl, songs, _ := demoTimeline(b, feed, now)
		v := demoFeedView{
			Chunks:         make([]dvrChunkView, 0, len(tl.Chunks)),
			HLSGenerations: tl.HLSGenerations,
			HLSPlaylistURL: "/demo/hls/" + feed + "/playlist.m3u8?v=" + url.QueryEscape(b.Rev),
			Annotations:    tl.Annotations,
			Songs:          make([]demoSongView, 0, len(songs)),
		}
		if v.Annotations == nil {
			v.Annotations = []cloudstore.DVRAnnotation{}
		}
		for _, ch := range tl.Chunks {
			v.Chunks = append(v.Chunks, dvrChunkView{DVRChunkMeta: ch, SpriteURL: demoFileURL(b, ch.SpriteFile)})
		}
		for _, song := range songs {
			v.Songs = append(v.Songs, demoSongView{DVRSongAnnotation: song.DVRSongAnnotation, ResultAt: song.ResultTime(), Index: song.Index})
		}
		feeds[feed] = v
	}
	clips := make([]*demoSongClipView, len(b.Songs))
	for i, song := range b.Songs {
		if c := song.Clip; c != nil {
			clips[i] = &demoSongClipView{
				VideoURL:      demoFileURL(b, c.VideoFile),
				ThumbnailURL:  demoFileURL(b, c.ThumbnailFile),
				StartOffsetMs: c.StartMs - song.StartMs,
				EndOffsetMs:   c.EndMs - song.StartMs,
				SizeBytes:     c.SizeBytes,
			}
		}
	}
	state := map[string]any{
		"now":             now.UTC(),
		"rev":             b.Rev,
		"server_version":  serverVersion,
		"viewer_tag":      b.ViewerTag,
		"game_type":       b.GameType,
		"supported_games": gamedetect.SupportedGames(),
		"feeds":           feeds,
		"song_clips":      clips,
	}
	if b.DetectionFile != "" {
		state["detection_url"] = demoFileURL(b, b.DetectionFile)
	}
	return state
}

func (s *Server) handleDemoState(w http.ResponseWriter, _ *http.Request, b *demo.Bundle) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, demoState(b, time.Now(), s.cfg.ServerVersion))
}

func handleDemoPlaylist(w http.ResponseWriter, r *http.Request, b *demo.Bundle) {
	tl, _, ok := demoTimeline(b, r.PathValue("feed"), time.Now())
	if !ok {
		http.NotFound(w, r)
		return
	}
	writeHLSPlaylist(w, tl)
}

func handleDemoFile(w http.ResponseWriter, r *http.Request, b *demo.Bundle) {
	name := r.PathValue("name")
	f, err := b.Open(name)
	if errors.Is(err, os.ErrNotExist) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "Could not open the file.", http.StatusInternalServerError)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", demo.ContentType(name))
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeContent(w, r, "", time.Time{}, f)
}
