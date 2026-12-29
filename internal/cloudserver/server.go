package cloudserver

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/kevinmost/stream-cab/internal/auth"
	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
	"github.com/kevinmost/stream-cab/internal/demo"
	"github.com/kevinmost/stream-cab/internal/gamedetect"
	"github.com/kevinmost/stream-cab/internal/tunnel"
	"github.com/kevinmost/stream-cab/internal/updater"
	"github.com/kevinmost/stream-cab/internal/webui"
)

// StaticFS returns the embedded web UI filesystem (rooted at dist/).
func StaticFS() fs.FS {
	return webui.FS()
}

const (
	sessionCookieName      = "stream_cab_session"
	oauthStateCookieName   = "stream_cab_oauth"
	defaultReleaseRepo     = "kevinmost/stream-cab"
	defaultTitlePrefix     = "Cab Clip"
	defaultTimezone        = "UTC"
	robotsTxtBody          = "User-agent: *\nAllow: /$\nAllow: /privacy\nAllow: /terms\nAllow: /favicon.svg\nAllow: /.well-known/security.txt\nDisallow: /\n"
	oauthStateTTL          = 10 * time.Minute
	splitCooldown          = 15 * time.Second
	staleUploadRetryAfter  = 15 * time.Minute
	maxClipTitleRunes      = 100
	inviteTTL              = 14 * 24 * time.Hour
	maxTimelineHLSSegments = 24000 // 24 hours of 4-second segments, and some to spare
	timelineCacheTTL       = 2 * time.Second
	inviteCodeAlphabet     = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
)

var (
	validCabIDRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,48}$`)
	validSegmentIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	safeFilenameRe   = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)
)

// Config holds runtime configuration for the multi-tenant Stream Cab server.
type Config struct {
	PublicBaseURL   string
	SigningSecret   []byte
	SessionTTL      time.Duration
	SecureCookies   bool
	IdlePollSec     int
	ActivePollSec   int
	ActiveWindow    time.Duration
	Logger          *slog.Logger
	ServerVersion string
	ReleaseRepo   string
	CanaryCabID   string
	TunnelRecheck time.Duration // how often a live cab tunnel's token is re-validated
	ContactEmail    string
	CacheDir        string // directory for bounded VPS LRU media cache (empty disables disk caching)
	CacheMaxBytes   int64  // max bytes for VPS LRU media cache (defaults to DefaultCacheMaxBytes)
}

type cachedTimeline struct {
	tl        cloudstore.CabTimeline
	found     bool
	expiresAt time.Time
}

type cachedHLSPlaylist struct {
	gen       uint64
	updatedAt time.Time
	mediaSeq  int64
	epoch     int64
	genCount  int
	body      string
	ok        bool
}

type keyedMutexEntry struct {
	mu   sync.Mutex
	refs int
}

// Server is the single multi-tenant control plane & web UI for Stream Cab.
type Server struct {
	store       cloudstore.Store
	google      *auth.GoogleClient
	cfg         Config
	mux         *http.ServeMux
	handler     http.Handler
	stateMACKey []byte
	tunnels     *tunnel.Hub
	cache       *TunnelCache

	authLimiter           *ipRateLimiter
	directoryLimiter      *ipRateLimiter
	inviteLimiter         *ipRateLimiter
	badDaemonTokenLimiter *ipRateLimiter

	timelineMu    sync.Mutex
	timelineCache map[string]cachedTimeline
	playlistCache map[string]cachedHLSPlaylist
	timelineGen   map[string]uint64
	timelineTTL   time.Duration

	canaryMu            sync.Mutex
	canarySelectedCabID string
	canaryVerified      bool

	autoSaveStampMu   sync.Mutex
	autoSaveStamped   map[string]bool
	autoSaveClaimedMu sync.Mutex
	autoSaveClaimed   map[string]time.Time

	clipLimitMu    sync.Mutex // guards clipLimitLocks
	clipLimitLocks map[string]*keyedMutexEntry
	clipDeletesMu  sync.Mutex
	clipDeletes    map[string][]string // by cab

	demo atomic.Pointer[demo.Bundle] // nil until the public demo's footage is ready
}

// New constructs a multi-tenant Server.
func New(st cloudstore.Store, g *auth.GoogleClient, cfg Config) *Server {
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 90 * 24 * time.Hour
	}
	if cfg.IdlePollSec <= 0 {
		cfg.IdlePollSec = 15
	}
	if cfg.ActivePollSec <= 0 {
		cfg.ActivePollSec = 2
	}
	if cfg.ActiveWindow <= 0 {
		cfg.ActiveWindow = 5 * time.Minute
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if strings.TrimSpace(cfg.ReleaseRepo) == "" {
		cfg.ReleaseRepo = defaultReleaseRepo
	}
	if cfg.TunnelRecheck <= 0 {
		cfg.TunnelRecheck = defaultTunnelRecheck
	}
	if cfg.CacheMaxBytes <= 0 {
		cfg.CacheMaxBytes = DefaultCacheMaxBytes
	}
	cfg.PublicBaseURL = strings.TrimRight(strings.TrimSpace(cfg.PublicBaseURL), "/")
	cfg.ContactEmail = strings.TrimSpace(cfg.ContactEmail)
	if len(cfg.SigningSecret) == 0 {
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			panic("generate signing secret: " + err.Error())
		}
		cfg.SigningSecret = secret
	} else {
		cp := make([]byte, len(cfg.SigningSecret))
		copy(cp, cfg.SigningSecret)
		cfg.SigningSecret = cp
	}

	mac := hmac.New(sha256.New, cfg.SigningSecret)
	_, _ = mac.Write([]byte("oauth-state-cookie-v1"))
	stateKey := mac.Sum(nil)

	var cache *TunnelCache
	if strings.TrimSpace(cfg.CacheDir) != "" {
		var err error
		cache, err = NewTunnelCache(cfg.CacheDir, cfg.CacheMaxBytes, cfg.Logger)
		if err != nil {
			cfg.Logger.Warn("Failed to initialize tunnel disk cache; falling back to direct streaming", "dir", cfg.CacheDir, "err", err)
		}
	}

	s := &Server{
		store:                 st,
		google:                g,
		cfg:                   cfg,
		mux:                   http.NewServeMux(),
		stateMACKey:           stateKey,
		tunnels:               tunnel.NewHub(tunnel.HubConfig{Logger: cfg.Logger}),
		cache:                 cache,
		authLimiter:           newIPRateLimiter(30, 20),
		directoryLimiter:      newIPRateLimiter(60, 30),
		inviteLimiter:         newIPRateLimiter(20, 10),
		badDaemonTokenLimiter: newIPRateLimiter(30, 15),
		timelineCache:         make(map[string]cachedTimeline),
		playlistCache:         make(map[string]cachedHLSPlaylist),
		timelineGen:           make(map[string]uint64),
		timelineTTL:           timelineCacheTTL,
		autoSaveStamped:       make(map[string]bool),
		autoSaveClaimed:       make(map[string]time.Time),
		clipLimitLocks:        make(map[string]*keyedMutexEntry),
		clipDeletes:           make(map[string][]string),
	}
	s.registerRoutes()
	csrf := http.NewCrossOriginProtection()
	csrf.AddInsecureBypassPattern("/daemon/")
	s.handler = csrf.Handler(s.mux)
	return s
}

func (s *Server) lockPlayerClipLimit(cabID, userSub string) func() {
	key := cabID + "\x00" + userSub
	s.clipLimitMu.Lock()
	if s.clipLimitLocks == nil {
		s.clipLimitLocks = make(map[string]*keyedMutexEntry)
	}
	ent := s.clipLimitLocks[key]
	if ent == nil {
		ent = &keyedMutexEntry{}
		s.clipLimitLocks[key] = ent
	}
	ent.refs++
	s.clipLimitMu.Unlock()

	ent.mu.Lock()
	return func() {
		ent.mu.Unlock()
		s.clipLimitMu.Lock()
		ent.refs--
		if ent.refs == 0 {
			delete(s.clipLimitLocks, key)
		}
		s.clipLimitMu.Unlock()
	}
}

func isRequestCanceled(r *http.Request, err error) bool {
	return errors.Is(r.Context().Err(), context.Canceled) || errors.Is(err, context.Canceled)
}

func inviteCodePrefix(kind cloudstore.InviteKind) string {
	switch kind {
	case cloudstore.InviteSuperAdmin:
		return "SA-"
	case cloudstore.InviteArcadeCreate:
		return "AR-"
	case cloudstore.InviteArcadeCoAdmin:
		return "CO-"
	default:
		return "SC-"
	}
}

func generateInviteCode(kind cloudstore.InviteKind) (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	prefix := inviteCodePrefix(kind)
	var out strings.Builder
	out.Grow(len(prefix) + 9)
	out.WriteString(prefix)
	for i := range buf {
		if i == 4 {
			out.WriteByte('-')
		}
		out.WriteByte(inviteCodeAlphabet[int(buf[i])%len(inviteCodeAlphabet)])
	}
	return out.String(), nil
}

func (s *Server) oauthConfigured() bool {
	return clientConfigured(s.google)
}

func clientConfigured(c *auth.GoogleClient) bool {
	return c != nil &&
		strings.TrimSpace(c.ClientID) != "" &&
		strings.TrimSpace(c.ClientSecret) != ""
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.applySecurityHeaders(w)
	s.handler.ServeHTTP(w, r)
}

func (s *Server) applySecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cross-Origin-Opener-Policy", "same-origin-allow-popups")
	w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=()")
	if s.cfg.SecureCookies {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	}

	const csp = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; media-src 'self' blob:; connect-src 'self'; worker-src 'self' blob:; object-src 'none'; form-action 'self'; frame-ancestors 'none'; base-uri 'self'"
	w.Header().Set("Content-Security-Policy", csp)
}

func (s *Server) registerRoutes() {
	sub := webui.FS()

	// Page & static asset routes.
	s.mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		s.serveHTMLWithConfig(w, r, sub, "users.html", s.hubPageConfig(r))
	})
	s.mux.HandleFunc("GET /admin", func(w http.ResponseWriter, r *http.Request) {
		s.serveHTMLWithConfig(w, r, sub, "admin-home.html", s.hubPageConfig(r))
	})
	s.mux.HandleFunc("GET /admin/{$}", func(w http.ResponseWriter, r *http.Request) {
		s.serveHTMLWithConfig(w, r, sub, "admin-home.html", s.hubPageConfig(r))
	})
	s.mux.HandleFunc("GET /super-admin", func(w http.ResponseWriter, r *http.Request) {
		s.serveHTMLWithConfig(w, r, sub, "super-admin.html", s.hubPageConfig(r))
	})
	s.mux.HandleFunc("GET /super-admin/{$}", func(w http.ResponseWriter, r *http.Request) {
		s.serveHTMLWithConfig(w, r, sub, "super-admin.html", s.hubPageConfig(r))
	})
	s.mux.HandleFunc("GET /admin/{slug}", func(w http.ResponseWriter, r *http.Request) {
		slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
		if s.serveDemoPage(w, r, sub, slug, "admin") {
			return
		}
		arcade, err := s.store.GetArcade(r.Context(), slug)
		if err != nil {
			s.serveNotFound(w, slug)
			return
		}
		s.serveHTMLWithConfig(w, r, sub, "index.html", s.arcadePageConfig(r, arcade, "admin"))
	})
	serveArcadePlayer := func(w http.ResponseWriter, r *http.Request) {
		slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
		if s.serveDemoPage(w, r, sub, slug, "player") {
			return
		}
		if cloudstore.IsReservedSlug(slug) {
			s.serveNotFound(w, slug)
			return
		}
		arcade, err := s.store.GetArcade(r.Context(), slug)
		if err != nil {
			s.serveNotFound(w, slug)
			return
		}
		s.serveHTMLWithConfig(w, r, sub, "index.html", s.arcadePageConfig(r, arcade, "player"))
	}
	s.mux.HandleFunc("GET /a/{slug}", serveArcadePlayer)
	s.mux.HandleFunc("GET /a/{slug}/{$}", serveArcadePlayer)
	s.mux.HandleFunc("GET /arcade/{slug}", serveArcadePlayer)
	s.mux.HandleFunc("GET /arcade/{slug}/{$}", serveArcadePlayer)
	s.mux.HandleFunc("GET /privacy", func(w http.ResponseWriter, r *http.Request) {
		s.serveHTMLWithConfig(w, r, sub, "privacy.html", s.hubPageConfig(r))
	})
	s.mux.HandleFunc("GET /terms", func(w http.ResponseWriter, r *http.Request) {
		s.serveHTMLWithConfig(w, r, sub, "terms.html", s.hubPageConfig(r))
	})
	s.mux.HandleFunc("GET /favicon.svg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=86400")
		s.serveEmbedded(w, sub, "favicon.svg", "image/svg+xml")
	})
	s.mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/static/favicon.svg", http.StatusFound)
	})
	s.mux.HandleFunc("GET /robots.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = io.WriteString(w, robotsTxtBody)
	})
	s.mux.HandleFunc("GET /.well-known/security.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		var b strings.Builder
		if s.cfg.ContactEmail != "" {
			fmt.Fprintf(&b, "Contact: mailto:%s\n", s.cfg.ContactEmail)
		} else if s.cfg.ReleaseRepo != "" {
			fmt.Fprintf(&b, "Contact: https://github.com/%s/security/advisories/new\n", s.cfg.ReleaseRepo)
		}
		if base := s.requestBaseURL(r); base != "" {
			fmt.Fprintf(&b, "Canonical: %s/.well-known/security.txt\n", base)
		}
		b.WriteString("Preferred-Languages: en\n")
		expires := time.Now().UTC().AddDate(1, 0, 0).Format(time.RFC3339)
		fmt.Fprintf(&b, "Expires: %s\n", expires)
		_, _ = io.WriteString(w, b.String())
	})
	staticHandler := http.StripPrefix("/static/", http.FileServer(http.FS(sub)))
	s.mux.Handle("GET /static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/static/assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		staticHandler.ServeHTTP(w, r)
	}))
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":               true,
			"version":          s.cfg.ServerVersion,
			"oauth_configured": s.oauthConfigured(),
		})
	})

	// Google OAuth routes (single central client, zero-PII openid sign-in).
	s.registerDemoRoutes()

	s.mux.HandleFunc("GET /auth/google/login", s.handleGoogleLogin)
	s.mux.HandleFunc("GET /auth/google/callback", s.handleGoogleCallback)
	s.mux.HandleFunc("POST /auth/logout", s.handleLogout)
	s.mux.HandleFunc("DELETE /api/account", s.handleDeleteAccount)

	// Public unlisted directory route (single slug lookup only; no list-all endpoint).
	s.mux.HandleFunc("GET /api/directory/{slug}", s.handleDirectoryLookup)

	// Platform / Super-Admin APIs.
	s.mux.HandleFunc("GET /api/platform/me", s.handlePlatformMe)
	s.mux.HandleFunc("GET /api/platform/slug-check", s.handlePlatformSlugCheck)
	s.mux.HandleFunc("POST /api/platform/arcades", s.handlePlatformCreateArcade)
	s.mux.HandleFunc("POST /api/platform/invites", s.handlePlatformCreateInvite)
	s.mux.HandleFunc("DELETE /api/platform/invites/{code}", s.handlePlatformDeleteInvite)
	s.mux.HandleFunc("POST /api/platform/redeem-invite", s.handlePlatformRedeemInvite)
	s.mux.HandleFunc("POST /api/platform/redeem-coadmin", s.handlePlatformRedeemCoAdmin)
	s.mux.HandleFunc("DELETE /api/platform/super-admins/{sub}", s.handlePlatformRemoveSuperAdmin)
	s.mux.HandleFunc("DELETE /api/platform/arcades/{slug}", s.handlePlatformDeleteArcade)

	// Arcade Player APIs (multi-tenant, strictly scoped by slug).
	s.mux.HandleFunc("GET /api/arcades/{slug}/me", s.handleArcadeMe)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/profile", s.handleUpdateArcadeProfile)
	s.mux.HandleFunc("DELETE /api/arcades/{slug}/youtube", s.handleDisconnectArcadeYouTube)
	s.mux.HandleFunc("POST /api/arcades/{slug}/join", s.handleArcadeJoin)
	s.mux.HandleFunc("GET /api/arcades/{slug}/cabs/{cabId}/dvr/timeline", s.handleDVRTimeline)
	s.mux.HandleFunc("GET /api/arcades/{slug}/cabs/{cabId}/dvr/hls/playlist.m3u8", s.handleDVRHLSPlaylist)
	s.mux.HandleFunc("GET /api/arcades/{slug}/cabs/{cabId}/dvr/hls/files/{name}", s.handleDVRHLSFile)
	s.mux.HandleFunc("GET /api/arcades/{slug}/cabs/{cabId}/dvr/chunks/{chunkId}/sprite", s.handleDVRChunkSprite)
	s.mux.HandleFunc("POST /api/arcades/{slug}/cabs/{cabId}/dvr/split", s.handleDVRSplit)
	s.mux.HandleFunc("GET /api/arcades/{slug}/commands/{cmdId}", s.handleGetCommand)
	s.mux.HandleFunc("POST /api/arcades/{slug}/cabs/{cabId}/clips", s.handleCreateClip)
	s.mux.HandleFunc("GET /api/arcades/{slug}/clips/{clipId}/video", s.handleClipVideo)
	s.mux.HandleFunc("GET /api/arcades/{slug}/clips/{clipId}/thumbnail", s.handleClipThumbnail)
	s.mux.HandleFunc("POST /api/arcades/{slug}/clips/{clipId}/upload", s.handleUploadClip)
	s.mux.HandleFunc("DELETE /api/arcades/{slug}/clips/{clipId}", s.handleDeleteClip)
	s.mux.HandleFunc("POST /api/arcades/{slug}/jobs/{jobId}/retry", s.handleRetryJob)
	s.mux.HandleFunc("POST /api/arcades/{slug}/jobs/{jobId}/archive", s.handleSetJobArchived)
	s.mux.HandleFunc("POST /api/arcades/{slug}/jobs/archive-all", s.handleArchiveAllJobs)

	// Arcade Admin APIs (multi-tenant, strictly scoped by slug).
	s.mux.HandleFunc("GET /api/arcades/{slug}/admin/overview", s.handleAdminOverview)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/admin/settings", s.handleAdminUpdateSettings)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/coadmin-invites", s.handleAdminCreateCoAdminInvite)
	s.mux.HandleFunc("DELETE /api/arcades/{slug}/admin/coadmin-invites/{code}", s.handleAdminDeleteCoAdminInvite)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/admins", s.handleAdminAddArcadeAdmin)
	s.mux.HandleFunc("DELETE /api/arcades/{slug}/admin/admins/{userSub}", s.handleAdminRemoveArcadeAdmin)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/cabs", s.handleAdminCreateCab)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/admin/cabs/{cabId}", s.handleAdminUpdateCab)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/cabs/{cabId}/test-detection", s.handleAdminTestCabDetection)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/cabs/{cabId}/restart", s.handleAdminRestartCab)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/admin/cabs/{cabId}/storage", s.handleAdminUpdateCabStorage)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/admin/cabs/{cabId}/recording", s.handleAdminUpdateCabRecording)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/cabs/{cabId}/configure-obs", s.handleAdminConfigureOBS)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/admin/game-tags", s.handleAdminSetGameTag)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/admin/players/{userSub}", s.handleAdminUpdatePlayer)
	s.mux.HandleFunc("DELETE /api/arcades/{slug}/admin/players/{userSub}", s.handleAdminRemovePlayer)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/cabs/{cabId}/rotate-token", s.handleAdminRotateToken)
	s.mux.HandleFunc("DELETE /api/arcades/{slug}/admin/cabs/{cabId}", s.handleAdminDeleteCab)

	// Outbound Cab Daemon APIs (authenticated via per-cab Bearer token).
	s.mux.HandleFunc("POST /daemon/v1/heartbeat", s.handleDaemonHeartbeat)
	s.mux.HandleFunc("GET "+tunnel.Path, s.handleDaemonTunnel)
	s.mux.HandleFunc("POST /daemon/v1/dvr/timeline", s.handleDaemonUploadDVRTimeline)
	s.mux.HandleFunc("POST /daemon/v1/commands/{cmdId}/result", s.handleDaemonCommandResult)
	s.mux.HandleFunc("POST /daemon/v1/commands/{cmdId}", s.handleDaemonCommandResult)
	s.mux.HandleFunc("POST /daemon/v1/clips/reconcile", s.handleDaemonReconcileClips)
	s.mux.HandleFunc("POST /daemon/v1/clips/{clipId}/claim", s.handleDaemonClaimClip)
	s.mux.HandleFunc("POST /daemon/v1/clips/{clipId}/progress", s.handleDaemonClipProgress)
	s.mux.HandleFunc("POST /daemon/v1/jobs/{jobId}/claim", s.handleDaemonClaimJob)
	s.mux.HandleFunc("POST /daemon/v1/jobs/{jobId}/progress", s.handleDaemonJobProgress)
	s.mux.HandleFunc("POST /daemon/v1/jobs/{jobId}/complete", s.handleDaemonJobComplete)
	s.mux.HandleFunc("POST /daemon/v1/jobs/{jobId}/fail", s.handleDaemonJobFail)
}

func (s *Server) requestBaseURL(r *http.Request) string {
	if s.cfg.PublicBaseURL != "" {
		return s.cfg.PublicBaseURL
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	if r.Host != "" {
		return scheme + "://" + r.Host
	}
	return ""
}

func (s *Server) hubPageConfig(r *http.Request) map[string]any {
	base := s.requestBaseURL(r)
	host := r.Host
	if u, err := url.Parse(base); err == nil && u.Host != "" {
		host = u.Host
	}
	return map[string]any{
		"host":           host,
		"base_url":       base,
		"version":        s.cfg.ServerVersion,
		"github_repo":    s.cfg.ReleaseRepo,
		"contact_email":  s.cfg.ContactEmail,
		"demo_available": s.demo.Load() != nil,
	}
}

func (s *Server) arcadePageConfig(r *http.Request, a cloudstore.Arcade, mode string) map[string]any {
	return map[string]any{
		"slug":        a.Slug,
		"name":        a.Name,
		"mode":        mode,
		"base_url":    s.requestBaseURL(r),
		"version":     s.cfg.ServerVersion,
		"github_repo": s.cfg.ReleaseRepo,
	}
}

func (s *Server) serveEmbedded(w http.ResponseWriter, fsys fs.FS, name, ct string) {
	raw, err := fs.ReadFile(fsys, name)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(raw)
}

func (s *Server) serveHTMLWithConfig(w http.ResponseWriter, _ *http.Request, fsys fs.FS, name string, cfg any) {
	raw, err := fs.ReadFile(fsys, name)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	injected := injectPageConfig(raw, cfg)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(injected)
}

func injectPageConfig(raw []byte, cfg any) []byte {
	data, err := json.Marshal(cfg)
	if err != nil {
		return raw
	}
	snippet := []byte(`<script id="stream-cab-config" type="application/json">` + string(data) + `</script>`)
	lower := bytes.ToLower(raw)
	if idx := bytes.Index(lower, []byte("</head>")); idx >= 0 {
		out := make([]byte, 0, len(raw)+len(snippet)+1)
		out = append(out, raw[:idx]...)
		out = append(out, snippet...)
		out = append(out, '\n')
		out = append(out, raw[idx:]...)
		return out
	}
	return append(snippet, raw...)
}

func (s *Server) serveNotFound(w http.ResponseWriter, slug string) {
	safeSlug := html.EscapeString(slug)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusNotFound)
	_, _ = fmt.Fprintf(w, `<!doctype html>
<html lang="en" class="dark">
  <head>
    <meta charset="UTF-8" />
    <meta name="viewport" content="width=device-width, initial-scale=1" />
    <meta name="theme-color" content="#0b0e14" />
    <link rel="icon" type="image/svg+xml" href="/static/favicon.svg" />
    <link rel="stylesheet" href="/static/notfound.css" />
    <title>Arcade Not Found — Stream Cab</title>
  </head>
  <body>
    <main class="card">
      <h1>Arcade not found</h1>
      <p>No arcade is registered at <code>/a/%s</code>. Double-check the link with your arcade organizer.</p>
      <a class="btn" href="/">Find your arcade</a>
    </main>
  </body>
</html>`, safeSlug)
}

// --- Auth & membership helpers ---

func (s *Server) superAdminSubs(ctx context.Context) []string {
	subs, err := s.store.ListSuperAdminSubs(ctx)
	if err != nil {
		s.cfg.Logger.Warn("ListSuperAdminSubs failed", "err", err)
		return nil
	}
	return subs
}

func (s *Server) isSuperAdmin(ctx context.Context, sub string) bool {
	target := strings.TrimSpace(sub)
	if target == "" {
		return false
	}
	return slices.ContainsFunc(s.superAdminSubs(ctx), func(id string) bool {
		return strings.TrimSpace(id) == target
	})
}

func (s *Server) isArcadeOwner(ctx context.Context, a cloudstore.Arcade, sub string) bool {
	return a.IsOwner(sub, s.superAdminSubs(ctx))
}

func (s *Server) isArcadeAdmin(ctx context.Context, a cloudstore.Arcade, sub string) bool {
	return a.CanAdmin(sub, s.superAdminSubs(ctx))
}

// EnsureBootstrapSuperAdminInvite ensures an active one-time super_admin bootstrap invite code exists
// and logs it whenever no super-admin is configured in the store.
func (s *Server) EnsureBootstrapSuperAdminInvite(ctx context.Context) (string, bool, error) {
	return s.ensureBootstrapSuperAdminInvite(ctx, true)
}

func (s *Server) ensureBootstrapSuperAdminInvite(ctx context.Context, logIfExisting bool) (string, bool, error) {
	subs, err := s.store.ListSuperAdminSubs(ctx)
	if err != nil {
		return "", false, fmt.Errorf("list super-admins: %w", err)
	}
	if len(subs) > 0 {
		return "", false, nil
	}

	now := time.Now().UTC()
	existing, err := s.store.ListInviteCodes(ctx, cloudstore.InviteSuperAdmin, "")
	if err != nil {
		return "", false, fmt.Errorf("list super-admin invites: %w", err)
	}
	for _, inv := range existing {
		if strings.TrimSpace(inv.RedeemedBySub) == "" && (inv.ExpiresAt.IsZero() || inv.ExpiresAt.After(now)) {
			if logIfExisting {
				s.logBootstrapInvite(inv)
			}
			return inv.Code, false, nil
		}
	}

	inv, err := s.createUniqueInvite(ctx, cloudstore.InviteCode{
		Kind:         cloudstore.InviteSuperAdmin,
		Label:        "Initial bootstrap super-admin",
		CreatedBySub: "system",
	})
	if err != nil {
		return "", false, fmt.Errorf("create bootstrap super-admin invite: %w", err)
	}
	s.logBootstrapInvite(inv)
	return inv.Code, true, nil
}

func (s *Server) logBootstrapInvite(inv cloudstore.InviteCode) {
	adminURL := "/super-admin"
	if s.cfg.PublicBaseURL != "" {
		adminURL = s.cfg.PublicBaseURL + "/super-admin"
	}
	args := []any{
		"bootstrap_invite_code", inv.Code,
		"admin_url", adminURL,
	}
	if !inv.ExpiresAt.IsZero() {
		args = append(args, "expires_at", inv.ExpiresAt.UTC().Format(time.RFC3339))
	}
	s.cfg.Logger.Warn("NO SUPER-ADMIN CONFIGURED — sign in at /super-admin and redeem this one-time bootstrap invite code", args...)
}

var fullAccess = cloudstore.PlayerAccess{Status: cloudstore.AccessApproved, AutoSave: true, LiveView: true}

// playerAccess returns what sub may do in the arcade. Admins always have everything.
func (s *Server) playerAccess(ctx context.Context, arcade cloudstore.Arcade, sub string) cloudstore.PlayerAccess {
	if s.isArcadeAdmin(ctx, arcade, sub) {
		return fullAccess
	}
	p, err := s.store.GetArcadeProfile(ctx, arcade.Slug, sub)
	if err != nil {
		if !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Warn("GetArcadeProfile failed during access check", "arcade", arcade.Slug, "err", err)
		}
		return cloudstore.PlayerAccess{}
	}
	return p.Access
}

func isValidSegmentID(id string) bool {
	return validSegmentIDRe.MatchString(id)
}

func isValidSpriteFilename(name string) bool {
	if name == "" {
		return true
	}
	if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return false
	}
	base, ok := strings.CutSuffix(strings.ToLower(name), ".jpg")
	return ok && isValidSegmentID(base)
}

func slugifyFilename(title string) string {
	s := strings.TrimSpace(title)
	s = safeFilenameRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-_")
	if len(s) > 80 {
		s = strings.Trim(s[:80], "-_")
	}
	if s == "" {
		return "stream-cab-clip"
	}
	return s
}

// --- Release tag pinning & canary rollout ---

func (s *Server) desiredDaemonVersion() string {
	if updater.IsValidTag(s.cfg.ServerVersion) {
		return s.cfg.ServerVersion
	}
	return ""
}

// desiredDaemonVersionForCab returns the server's release tag for the canary cab first,
// holding other cabs on their current version until one cab checks in healthy on the target tag.
func (s *Server) desiredDaemonVersionForCab(cabID, reportedVersion string) string {
	target := s.desiredDaemonVersion()
	if target == "" {
		return ""
	}
	s.canaryMu.Lock()
	defer s.canaryMu.Unlock()

	if reportedVersion == target {
		if !s.canaryVerified {
			s.canaryVerified = true
			s.cfg.Logger.Info("Canary cab verified on target daemon version; opening rollout to all cabs",
				"cab_id", cabID, "target_version", target)
		}
		return target
	}
	if s.canaryVerified {
		return target
	}
	if canary := strings.TrimSpace(s.cfg.CanaryCabID); canary != "" {
		if cabID == canary {
			return target
		}
		return ""
	}
	if s.canarySelectedCabID == "" {
		s.canarySelectedCabID = cabID
		s.cfg.Logger.Info("Selected canary cab for daemon rollout",
			"cab_id", cabID, "target_version", target)
		return target
	}
	if cabID == s.canarySelectedCabID {
		return target
	}
	return ""
}

// --- Google OAuth (single central client, openid-only sign-in) ---

type oauthStatePayload struct {
	Nonce        string `json:"nonce"`
	PKCEVerifier string `json:"pkce_verifier"`
	ReturnTo     string `json:"return_to"`
	ScopeMode    string `json:"scope_mode"` // "signin" or "youtube"
	LinkUserSub  string `json:"link_user_sub,omitempty"`
	ArcadeSlug   string `json:"arcade_slug,omitempty"`
	ExpiresAt    int64  `json:"exp"`
}

func (s *Server) encodeOAuthState(p oauthStatePayload) (string, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, s.stateMACKey)
	_, _ = mac.Write([]byte(encoded))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return encoded + "." + sig, nil
}

func (s *Server) decodeOAuthState(token string) (oauthStatePayload, error) {
	encoded, sigB64, ok := strings.Cut(token, ".")
	if !ok || encoded == "" || sigB64 == "" {
		return oauthStatePayload{}, errors.New("malformed oauth state")
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return oauthStatePayload{}, errors.New("invalid oauth state signature encoding")
	}
	mac := hmac.New(sha256.New, s.stateMACKey)
	_, _ = mac.Write([]byte(encoded))
	if !hmac.Equal(gotSig, mac.Sum(nil)) {
		return oauthStatePayload{}, errors.New("invalid oauth state signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return oauthStatePayload{}, errors.New("invalid oauth state payload encoding")
	}
	var p oauthStatePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return oauthStatePayload{}, errors.New("invalid oauth state payload json")
	}
	if time.Now().UTC().Unix() > p.ExpiresAt {
		return oauthStatePayload{}, errors.New("oauth state expired")
	}
	return p, nil
}

func validateReturnTo(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") {
		return "/"
	}
	if strings.ContainsAny(s, "\\\r\n") {
		return "/"
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "" || u.Host != "" || !strings.HasPrefix(u.Path, "/") {
		return "/"
	}
	return u.RequestURI()
}

func (s *Server) redirectAuthError(w http.ResponseWriter, r *http.Request, returnTo, code string) {
	target := validateReturnTo(returnTo)
	u, err := url.Parse(target)
	if err != nil {
		http.Redirect(w, r, "/?auth_error="+url.QueryEscape(code), http.StatusFound)
		return
	}
	q := u.Query()
	q.Set("auth_error", code)
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.RequestURI(), http.StatusFound)
}

func (s *Server) handleGoogleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.authLimiter.allow(requestClientIP(r)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many sign-in requests. Please wait a minute and try again."})
		return
	}
	q := r.URL.Query()
	returnTo := validateReturnTo(q.Get("return_to"))
	scopeMode := strings.ToLower(strings.TrimSpace(q.Get("scope")))
	if scopeMode == "" {
		scopeMode = "signin"
	}
	if scopeMode != "signin" && scopeMode != "youtube" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid scope parameter (expected signin or youtube)."})
		return
	}
	if !s.oauthConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "Google OAuth credentials are not configured yet. Set GOOGLE_CLIENT_ID and GOOGLE_CLIENT_SECRET.",
		})
		return
	}

	var (
		linkUserSub string
		arcadeSlug  string
	)
	scopes := auth.ScopeSignIn
	forceConsent := false
	if scopeMode == "youtube" {
		u, authed := s.currentUser(r)
		if !authed {
			s.redirectAuthError(w, r, returnTo, "signin_required")
			return
		}
		arcadeSlug = strings.ToLower(strings.TrimSpace(q.Get("arcade")))
		if arcadeSlug == "" {
			if uParsed, parseErr := url.Parse(returnTo); parseErr == nil {
				parts := strings.Split(strings.Trim(uParsed.Path, "/"), "/")
				if len(parts) >= 2 && (parts[0] == "a" || parts[0] == "arcade" || parts[0] == "admin") {
					if cand := strings.ToLower(strings.TrimSpace(parts[1])); cand != "" && !cloudstore.IsReservedSlug(cand) {
						arcadeSlug = cand
					}
				} else if len(parts) >= 1 {
					if cand := strings.ToLower(strings.TrimSpace(parts[0])); cand != "" && !cloudstore.IsReservedSlug(cand) {
						arcadeSlug = cand
					}
				}
			}
		}
		if arcadeSlug == "" || cloudstore.IsReservedSlug(arcadeSlug) {
			s.redirectAuthError(w, r, returnTo, "invalid_arcade")
			return
		}
		if _, err := s.store.GetArcade(r.Context(), arcadeSlug); err != nil {
			if errors.Is(err, cloudstore.ErrNotFound) {
				s.redirectAuthError(w, r, returnTo, "invalid_arcade")
				return
			}
			s.cfg.Logger.Error("GetArcade failed during YouTube OAuth start", "arcade", arcadeSlug, "err", err)
			s.redirectAuthError(w, r, returnTo, "store_failed")
			return
		}
		linkUserSub = u.GoogleSub
		scopes = auth.ScopeYouTubeUploadOnly
		forceConsent = true
	}

	nonce, err := crypto.RandomToken(24)
	if err != nil {
		s.cfg.Logger.Error("Failed to generate OAuth state nonce", "err", err)
		http.Error(w, "failed to start login", http.StatusInternalServerError)
		return
	}
	verifier, err := crypto.RandomToken(32)
	if err != nil {
		s.cfg.Logger.Error("Failed to generate OAuth PKCE verifier", "err", err)
		http.Error(w, "failed to start login", http.StatusInternalServerError)
		return
	}

	cookieVal, err := s.encodeOAuthState(oauthStatePayload{
		Nonce:        nonce,
		PKCEVerifier: verifier,
		ReturnTo:     returnTo,
		ScopeMode:    scopeMode,
		LinkUserSub:  linkUserSub,
		ArcadeSlug:   arcadeSlug,
		ExpiresAt:    time.Now().UTC().Add(oauthStateTTL).Unix(),
	})
	if err != nil {
		s.cfg.Logger.Error("Failed to encode OAuth state cookie", "err", err)
		http.Error(w, "failed to start login", http.StatusInternalServerError)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     oauthStateCookieName,
		Value:    cookieVal,
		Path:     "/auth/google/callback",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(oauthStateTTL.Seconds()),
	})

	http.Redirect(w, r, s.google.AuthCodeURLWithScopes(nonce, verifier, scopes, forceConsent), http.StatusFound)
}

func (s *Server) handleGoogleCallback(w http.ResponseWriter, r *http.Request) {
	var (
		saved    oauthStatePayload
		hasState bool
	)
	if cookie, err := r.Cookie(oauthStateCookieName); err == nil {
		http.SetCookie(w, &http.Cookie{
			Name:     oauthStateCookieName,
			Value:    "",
			Path:     "/auth/google/callback",
			HttpOnly: true,
			Secure:   s.cfg.SecureCookies,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   -1,
		})
		if decoded, decErr := s.decodeOAuthState(cookie.Value); decErr == nil {
			saved = decoded
			hasState = true
		}
	}
	returnTo := validateReturnTo(saved.ReturnTo)

	if errParam := r.URL.Query().Get("error"); errParam != "" {
		s.cfg.Logger.Warn("OAuth callback returned error", "oauth_error", errParam)
		s.redirectAuthError(w, r, returnTo, errParam)
		return
	}
	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")
	if code == "" || state == "" {
		s.cfg.Logger.Warn("OAuth callback missing code or state")
		s.redirectAuthError(w, r, returnTo, "missing_code")
		return
	}
	if !hasState {
		s.cfg.Logger.Warn("OAuth callback missing, invalid, or expired state cookie")
		s.redirectAuthError(w, r, returnTo, "expired_state")
		return
	}
	if saved.Nonce == "" || subtle.ConstantTimeCompare([]byte(saved.Nonce), []byte(state)) != 1 || saved.PKCEVerifier == "" {
		s.cfg.Logger.Warn("OAuth callback state mismatch")
		s.redirectAuthError(w, r, returnTo, "invalid_state")
		return
	}
	if !s.oauthConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "Google OAuth credentials are not configured.",
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	tokens, err := s.google.Exchange(ctx, code, saved.PKCEVerifier)
	if err != nil {
		s.cfg.Logger.Warn("OAuth token exchange failed", "err", err)
		s.redirectAuthError(w, r, returnTo, "exchange_failed")
		return
	}

	if saved.ScopeMode == "youtube" {
		if saved.LinkUserSub == "" || saved.ArcadeSlug == "" {
			s.redirectAuthError(w, r, returnTo, "invalid_state")
			return
		}
		u, authed := s.currentUser(r)
		if !authed || u.GoogleSub != saved.LinkUserSub {
			s.redirectAuthError(w, r, returnTo, "session_mismatch")
			return
		}
		expiry := time.Now().UTC().Add(time.Duration(tokens.ExpiresIn) * time.Second)
		if err := s.store.UpdateArcadeProfileYouTubeTokens(ctx, saved.ArcadeSlug, saved.LinkUserSub, tokens.AccessToken, tokens.RefreshToken, expiry); err != nil {
			s.cfg.Logger.Error("Failed to persist per-arcade YouTube OAuth token", "arcade", saved.ArcadeSlug, "err", err)
			s.redirectAuthError(w, r, returnTo, "store_failed")
			return
		}
		http.Redirect(w, r, returnTo, http.StatusFound)
		return
	}

	info, err := s.google.FetchUserInfo(ctx, tokens.AccessToken)
	if err != nil {
		s.cfg.Logger.Warn("OAuth userinfo failed", "err", err)
		s.redirectAuthError(w, r, returnTo, "userinfo_failed")
		return
	}

	if err := s.store.UpsertUser(ctx, cloudstore.User{
		GoogleSub: info.Sub,
	}); err != nil {
		s.cfg.Logger.Error("Failed to upsert user", "err", err)
		s.redirectAuthError(w, r, returnTo, "store_failed")
		return
	}

	rawSession, err := s.store.CreateSession(ctx, info.Sub, s.cfg.SessionTTL)
	if err != nil {
		s.cfg.Logger.Error("Failed to create session", "err", err)
		s.redirectAuthError(w, r, returnTo, "session_failed")
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    rawSession,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(s.cfg.SessionTTL.Seconds()),
	})
	http.Redirect(w, r, returnTo, http.StatusFound)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		if delErr := s.store.DeleteSession(r.Context(), c.Value); delErr != nil {
			s.cfg.Logger.Warn("DeleteSession failed", "err", delErr)
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) currentUser(r *http.Request) (cloudstore.User, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return cloudstore.User{}, false
	}
	u, err := s.store.GetUserBySession(r.Context(), c.Value, s.cfg.SessionTTL)
	if err != nil {
		return cloudstore.User{}, false
	}
	return u, true
}

// --- Directory & Platform APIs ---

type arcadeSummaryView struct {
	Slug        string    `json:"slug"`
	Name        string    `json:"name"`
	Timezone    string    `json:"timezone"`
	TitlePrefix string    `json:"title_prefix"`
	CreatedAt   time.Time `json:"created_at,omitempty"`
}

func (s *Server) toArcadeSummary(a cloudstore.Arcade) arcadeSummaryView {
	return arcadeSummaryView{
		Slug:        a.Slug,
		Name:        a.Name,
		Timezone:    a.Timezone,
		TitlePrefix: a.TitlePrefix,
		CreatedAt:   a.CreatedAt,
	}
}

func (s *Server) handleDirectoryLookup(w http.ResponseWriter, r *http.Request) {
	if !s.directoryLimiter.allow(requestClientIP(r)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many lookup requests. Please slow down."})
		return
	}
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	if isDemoSlug(slug) && s.demo.Load() != nil {
		writeJSON(w, http.StatusOK, map[string]any{"slug": demoSlug, "name": demoArcadeName})
		return
	}
	if cloudstore.IsReservedSlug(slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found."})
		return
	}
	a, err := s.store.GetArcade(r.Context(), slug)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetArcade failed in directory lookup", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to look up arcade."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"slug": a.Slug,
		"name": a.Name,
	})
}

func (s *Server) handlePlatformMe(w http.ResponseWriter, r *http.Request) {
	superSubs, err := s.store.ListSuperAdminSubs(r.Context())
	if err != nil {
		s.cfg.Logger.Error("ListSuperAdminSubs failed in platform/me", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load platform configuration."})
		return
	}
	needsBootstrap := len(superSubs) == 0
	if needsBootstrap {
		if _, _, bootErr := s.ensureBootstrapSuperAdminInvite(r.Context(), false); bootErr != nil {
			s.cfg.Logger.Warn("ensureBootstrapSuperAdminInvite failed in platform/me", "err", bootErr)
		}
	}

	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{
			"authenticated":    false,
			"oauth_configured": s.oauthConfigured(),
			"needs_bootstrap":  needsBootstrap,
		})
		return
	}

	isSuper := slices.ContainsFunc(superSubs, func(id string) bool {
		return strings.TrimSpace(id) == strings.TrimSpace(u.GoogleSub)
	})
	myArcadesRaw, err := s.store.ListArcadesByAdminSub(r.Context(), u.GoogleSub)
	if err != nil {
		s.cfg.Logger.Error("ListArcadesByAdminSub failed in platform/me", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load arcades."})
		return
	}
	myArcades := make([]arcadeSummaryView, 0, len(myArcadesRaw))
	for _, a := range myArcadesRaw {
		myArcades = append(myArcades, s.toArcadeSummary(a))
	}

	resp := map[string]any{
		"authenticated":    true,
		"oauth_configured": s.oauthConfigured(),
		"needs_bootstrap":  needsBootstrap,
		"user": map[string]any{
			"sub": u.GoogleSub,
		},
		"is_super_admin": isSuper,
		"my_arcades":     myArcades,
	}
	if isSuper {
		allRaw, err := s.store.ListArcades(r.Context())
		if err != nil {
			s.cfg.Logger.Error("ListArcades failed in platform/me", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load all arcades."})
			return
		}
		allArcades := make([]arcadeSummaryView, 0, len(allRaw))
		for _, a := range allRaw {
			allArcades = append(allArcades, s.toArcadeSummary(a))
		}
		resp["all_arcades"] = allArcades
		resp["super_admin_subs"] = superSubs

		createInvites, err := s.store.ListInviteCodes(r.Context(), cloudstore.InviteArcadeCreate, "")
		if err != nil {
			s.cfg.Logger.Error("ListInviteCodes(arcade_create) failed in platform/me", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load invite codes."})
			return
		}
		superInvites, err := s.store.ListInviteCodes(r.Context(), cloudstore.InviteSuperAdmin, "")
		if err != nil {
			s.cfg.Logger.Error("ListInviteCodes(super_admin) failed in platform/me", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load invite codes."})
			return
		}
		invites := make([]cloudstore.InviteCode, 0, len(createInvites)+len(superInvites))
		invites = append(invites, createInvites...)
		invites = append(invites, superInvites...)
		slices.SortFunc(invites, func(a, b cloudstore.InviteCode) int {
			if !a.CreatedAt.Equal(b.CreatedAt) {
				if a.CreatedAt.After(b.CreatedAt) {
					return -1
				}
				return 1
			}
			return strings.Compare(a.Code, b.Code)
		})
		resp["invite_codes"] = invites
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handlePlatformSlugCheck(w http.ResponseWriter, r *http.Request) {
	if !s.directoryLimiter.allow(requestClientIP(r)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many requests. Please slow down."})
		return
	}
	if _, ok := s.currentUser(r); !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	slug, err := validateNewSlug(r.URL.Query().Get("slug"))
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false,
			"error":     err.Error(),
		})
		return
	}
	_, err = s.store.GetArcade(r.Context(), slug)
	if err == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false,
			"error":     "That slug is already taken.",
		})
		return
	}
	if !errors.Is(err, cloudstore.ErrNotFound) {
		s.cfg.Logger.Error("GetArcade failed in slug-check", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to check slug availability."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"available": true})
}

func (s *Server) handlePlatformCreateArcade(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}

	var req struct {
		InviteCode  string `json:"invite_code"`
		Name        string `json:"name"`
		Slug        string `json:"slug"`
		Timezone    string `json:"timezone"`
		TitlePrefix string `json:"title_prefix"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}

	slug, err := validateNewSlug(req.Slug)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	name := strings.TrimSpace(req.Name)
	if len([]rune(name)) < 1 || len([]rune(name)) > 80 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Arcade name must be between 1 and 80 characters."})
		return
	}
	tz := strings.TrimSpace(req.Timezone)
	if tz == "" {
		tz = defaultTimezone
	}
	if _, err := time.LoadLocation(tz); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("Invalid timezone %q.", tz)})
		return
	}
	titlePrefix := strings.TrimSpace(req.TitlePrefix)
	if titlePrefix == "" {
		titlePrefix = defaultTitlePrefix
	}
	if len([]rune(titlePrefix)) > 60 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Title prefix must be 60 characters or fewer."})
		return
	}

	// Pre-check slug availability before redeeming a single-use invite code.
	if _, err := s.store.GetArcade(r.Context(), slug); err == nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "An arcade with that slug already exists."})
		return
	} else if !errors.Is(err, cloudstore.ErrNotFound) {
		s.cfg.Logger.Error("GetArcade failed before create arcade", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to check slug availability."})
		return
	}

	isSuper := s.isSuperAdmin(r.Context(), u.GoogleSub)
	if !isSuper {
		code := strings.ToUpper(strings.TrimSpace(req.InviteCode))
		if code == "" {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "An invite code is required to create an arcade."})
			return
		}
		if _, err := s.store.RedeemInviteCode(r.Context(), code, u.GoogleSub, cloudstore.InviteArcadeCreate, ""); err != nil {
			if errors.Is(err, cloudstore.ErrInviteInvalid) {
				if existing, lookupErr := s.store.GetInviteCode(r.Context(), code); lookupErr == nil {
					switch existing.Kind {
					case cloudstore.InviteSuperAdmin:
						writeJSON(w, http.StatusForbidden, map[string]any{"error": "This is a Super-Admin invite code (SA-) — redeem it at /super-admin."})
						return
					case cloudstore.InviteArcadeCoAdmin:
						writeJSON(w, http.StatusForbidden, map[string]any{"error": "This is an arcade co-admin code (CO-) — redeem it under 'Join as Co-Admin'."})
						return
					}
				}
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "Invalid, expired, or already-used invite code."})
				return
			}
			s.cfg.Logger.Error("RedeemInviteCode failed in create arcade", "slug", slug, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to verify invite code."})
			return
		}
	}

	now := time.Now().UTC()
	arcade := cloudstore.Arcade{
		Slug:        slug,
		Name:        name,
		OwnerSub:    u.GoogleSub,
		AdminSubs:   []string{},
		Timezone:    tz,
		TitlePrefix: titlePrefix,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := s.store.CreateArcade(r.Context(), arcade); err != nil {
		if errors.Is(err, cloudstore.ErrAlreadyExists) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "An arcade with that slug already exists."})
			return
		}
		s.cfg.Logger.Error("CreateArcade failed", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to create arcade."})
		return
	}
	_ = s.resolveArcadeDisplayName(r.Context(), slug, u.GoogleSub, true)
	s.cfg.Logger.Info("Created arcade", "slug", slug)
	writeJSON(w, http.StatusCreated, map[string]any{
		"arcade": s.toArcadeSummary(arcade),
	})
}

func (s *Server) createUniqueInvite(ctx context.Context, inv cloudstore.InviteCode) (cloudstore.InviteCode, error) {
	now := time.Now().UTC()
	inv.CreatedAt = now
	if inv.ExpiresAt.IsZero() {
		inv.ExpiresAt = now.Add(inviteTTL)
	}
	for attempt := 0; attempt < 5; attempt++ {
		code, err := generateInviteCode(inv.Kind)
		if err != nil {
			return cloudstore.InviteCode{}, err
		}
		inv.Code = code
		err = s.store.CreateInviteCode(ctx, inv)
		if err == nil {
			return inv, nil
		}
		if !errors.Is(err, cloudstore.ErrAlreadyExists) {
			return cloudstore.InviteCode{}, err
		}
	}
	return cloudstore.InviteCode{}, errors.New("could not generate unique invite code")
}

func (s *Server) handlePlatformCreateInvite(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isSuperAdmin(r.Context(), u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Super-admin access required."})
		return
	}
	var req struct {
		Kind  string `json:"kind"`
		Label string `json:"label"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	var kind cloudstore.InviteKind
	switch strings.ToLower(strings.TrimSpace(req.Kind)) {
	case "", string(cloudstore.InviteArcadeCreate):
		kind = cloudstore.InviteArcadeCreate
	case string(cloudstore.InviteSuperAdmin):
		kind = cloudstore.InviteSuperAdmin
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid invite kind. Expected arcade_create or super_admin."})
		return
	}
	label := strings.TrimSpace(req.Label)
	if len([]rune(label)) > 80 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invite label must be 80 characters or fewer."})
		return
	}
	inv, err := s.createUniqueInvite(r.Context(), cloudstore.InviteCode{
		Kind:         kind,
		Label:        label,
		CreatedBySub: u.GoogleSub,
	})
	if err != nil {
		s.cfg.Logger.Error("CreateInviteCode failed", "kind", kind, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to create invite code."})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"invite": inv})
}

func (s *Server) handlePlatformDeleteInvite(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isSuperAdmin(r.Context(), u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Super-admin access required."})
		return
	}
	code := strings.ToUpper(strings.TrimSpace(r.PathValue("code")))
	if err := s.store.DeleteInviteCode(r.Context(), code); err != nil {
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Invite code not found."})
			return
		}
		s.cfg.Logger.Error("DeleteInviteCode failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to revoke invite code."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePlatformRedeemInvite(w http.ResponseWriter, r *http.Request) {
	if !s.inviteLimiter.allow(requestClientIP(r)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many invite attempts. Please wait a minute and try again."})
		return
	}
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	var req struct {
		InviteCode   string `json:"invite_code"`
		ExpectedKind string `json:"expected_kind"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	code := strings.ToUpper(strings.TrimSpace(req.InviteCode))
	if code == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invite code is required."})
		return
	}
	expectedKind := strings.ToLower(strings.TrimSpace(req.ExpectedKind))

	inv, err := s.store.GetInviteCode(r.Context(), code)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Invalid, expired, or already-used invite code."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetInviteCode failed during redeem", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to look up invite code."})
		return
	}

	if expectedKind == string(cloudstore.InviteSuperAdmin) && inv.Kind != cloudstore.InviteSuperAdmin {
		switch inv.Kind {
		case cloudstore.InviteArcadeCreate:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "This is an arcade creation code (AR-) — use it at /admin under 'Create a New Arcade'."})
		case cloudstore.InviteArcadeCoAdmin:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "This is an arcade co-admin code (CO-) — use it at /admin under 'Join as Co-Admin'."})
		default:
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "Invalid, expired, or already-used super-admin invite code."})
		}
		return
	}

	switch inv.Kind {
	case cloudstore.InviteSuperAdmin:
		if inv.CreatedBySub == "system" {
			subs, err := s.store.ListSuperAdminSubs(r.Context())
			if err != nil {
				s.cfg.Logger.Error("ListSuperAdminSubs failed during bootstrap redeem", "err", err)
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to verify platform state."})
				return
			}
			if len(subs) > 0 {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "This bootstrap code is no longer valid because a super-admin is already configured."})
				return
			}
		}
		if _, err := s.store.RedeemInviteCode(r.Context(), code, u.GoogleSub, cloudstore.InviteSuperAdmin, ""); err != nil {
			if errors.Is(err, cloudstore.ErrInviteInvalid) {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "Invalid, expired, or already-used invite code."})
				return
			}
			s.cfg.Logger.Error("RedeemInviteCode failed during super-admin redeem", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to redeem invite code."})
			return
		}
		if err := s.store.AddSuperAdmin(r.Context(), u.GoogleSub); err != nil {
			s.cfg.Logger.Error("AddSuperAdmin failed during redeem", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to grant super-admin access."})
			return
		}
		if inv.CreatedBySub == "system" {
			if others, err := s.store.ListInviteCodes(r.Context(), cloudstore.InviteSuperAdmin, ""); err == nil {
				for _, other := range others {
					if other.Code != inv.Code && other.CreatedBySub == "system" && strings.TrimSpace(other.RedeemedBySub) == "" {
						_ = s.store.DeleteInviteCode(r.Context(), other.Code)
					}
				}
			}
		}
		s.cfg.Logger.Info("Redeemed super-admin invite", "bootstrap", inv.CreatedBySub == "system")
		writeJSON(w, http.StatusOK, map[string]any{
			"kind":           cloudstore.InviteSuperAdmin,
			"is_super_admin": true,
		})

	case cloudstore.InviteArcadeCoAdmin:
		arcade, statusCode, errMsg := s.redeemCoAdminCode(r.Context(), code, inv, u.GoogleSub)
		if statusCode != 0 {
			writeJSON(w, statusCode, map[string]any{"error": errMsg})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"kind":   cloudstore.InviteArcadeCoAdmin,
			"arcade": s.toArcadeSummary(arcade),
		})

	case cloudstore.InviteArcadeCreate:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "This is an arcade creation code (AR-) — use it at /admin under 'Create a New Arcade'."})

	default:
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Invalid, expired, or already-used invite code."})
	}
}

func (s *Server) handlePlatformRedeemCoAdmin(w http.ResponseWriter, r *http.Request) {
	if !s.inviteLimiter.allow(requestClientIP(r)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many invite attempts. Please wait a minute and try again."})
		return
	}
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	var req struct {
		InviteCode string `json:"invite_code"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	code := strings.ToUpper(strings.TrimSpace(req.InviteCode))
	if code == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invite code is required."})
		return
	}

	inv, err := s.store.GetInviteCode(r.Context(), code)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Invalid, expired, or already-used invite code."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetInviteCode failed during co-admin redeem", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to look up invite code."})
		return
	}
	arcade, statusCode, errMsg := s.redeemCoAdminCode(r.Context(), code, inv, u.GoogleSub)
	if statusCode != 0 {
		writeJSON(w, statusCode, map[string]any{"error": errMsg})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"arcade": s.toArcadeSummary(arcade),
	})
}

func (s *Server) redeemCoAdminCode(ctx context.Context, code string, inv cloudstore.InviteCode, userSub string) (cloudstore.Arcade, int, string) {
	if inv.Kind == cloudstore.InviteSuperAdmin {
		return cloudstore.Arcade{}, http.StatusBadRequest, "This is a Super-Admin invite code (SA-) — redeem it at /super-admin."
	}
	if inv.Kind == cloudstore.InviteArcadeCreate {
		return cloudstore.Arcade{}, http.StatusBadRequest, "This is an arcade creation code (AR-) — use it under 'Create a New Arcade'."
	}
	if inv.Kind != cloudstore.InviteArcadeCoAdmin || strings.TrimSpace(inv.ArcadeSlug) == "" {
		return cloudstore.Arcade{}, http.StatusForbidden, "This invite code is not a co-admin invite."
	}

	arcade, err := s.store.GetArcade(ctx, inv.ArcadeSlug)
	if errors.Is(err, cloudstore.ErrNotFound) {
		return cloudstore.Arcade{}, http.StatusNotFound, "Target arcade no longer exists."
	}
	if err != nil {
		s.cfg.Logger.Error("GetArcade failed during co-admin redeem", "arcade", inv.ArcadeSlug, "err", err)
		return cloudstore.Arcade{}, http.StatusInternalServerError, "Failed to load arcade."
	}

	if _, err := s.store.RedeemInviteCode(ctx, code, userSub, cloudstore.InviteArcadeCoAdmin, arcade.Slug); err != nil {
		if errors.Is(err, cloudstore.ErrInviteInvalid) {
			return cloudstore.Arcade{}, http.StatusForbidden, "Invalid, expired, or already-used invite code."
		}
		s.cfg.Logger.Error("RedeemInviteCode failed during co-admin redeem", "arcade", arcade.Slug, "err", err)
		return cloudstore.Arcade{}, http.StatusInternalServerError, "Failed to redeem invite code."
	}

	updated, err := s.store.UpdateArcade(ctx, arcade.Slug, func(a *cloudstore.Arcade) error {
		a.AdminSubs = cloudstore.NormalizeIDs(append(a.AdminSubs, userSub))
		return nil
	})
	if err != nil {
		s.cfg.Logger.Error("UpdateArcade failed during co-admin redeem", "arcade", arcade.Slug, "err", err)
		return cloudstore.Arcade{}, http.StatusInternalServerError, "Failed to add co-admin to arcade."
	}
	arcade = updated
	_ = s.resolveArcadeDisplayName(ctx, arcade.Slug, userSub, true)
	s.cfg.Logger.Info("Redeemed co-admin invite", "arcade", arcade.Slug)
	return arcade, 0, ""
}

func (s *Server) handlePlatformRemoveSuperAdmin(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isSuperAdmin(r.Context(), u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Super-admin access required."})
		return
	}
	targetSub := strings.TrimSpace(r.PathValue("sub"))
	if err := s.store.RemoveSuperAdmin(r.Context(), targetSub); err != nil {
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Super-admin not found."})
			return
		}
		if errors.Is(err, cloudstore.ErrLastSuperAdmin) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Cannot remove the last super-admin."})
			return
		}
		s.cfg.Logger.Error("RemoveSuperAdmin failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to remove super-admin."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePlatformDeleteArcade(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	arcade, err := s.store.GetArcade(r.Context(), slug)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetArcade failed on delete", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load arcade."})
		return
	}
	if !s.isArcadeOwner(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Only arcade owners or super-admins can delete an arcade."})
		return
	}

	cabs, err := s.store.ListCabsByArcade(r.Context(), slug)
	if err != nil {
		s.cfg.Logger.Warn("ListCabsByArcade failed while deleting arcade", "slug", slug, "err", err)
	}
	for _, c := range cabs {
		if delErr := s.store.DeleteCab(r.Context(), c.ID); delErr != nil && !errors.Is(delErr, cloudstore.ErrNotFound) {
			s.cfg.Logger.Warn("DeleteCab failed while deleting arcade", "slug", slug, "cab_id", c.ID, "err", delErr)
			continue
		}
		s.tunnels.Disconnect(c.ID)
	}
	if err := s.store.DeleteArcade(r.Context(), slug); err != nil {
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found."})
			return
		}
		s.cfg.Logger.Error("DeleteArcade failed", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to delete arcade."})
		return
	}
	s.cfg.Logger.Info("Deleted arcade", "slug", slug)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Arcade Player APIs ---

var (
	handleAdjectives = []string{
		"Cosmic", "Neon", "Turbo", "Hyper", "Pixel", "Retro", "Sonic", "Amber",
		"Velvet", "Crimson", "Golden", "Silver", "Cobalt", "Stellar", "Rapid", "Lucky",
	}
	handleNouns = []string{
		"Step", "Arrow", "Beat", "Pulse", "Arcade", "Combo", "Groove", "Rhythm",
		"Dash", "Spark", "Drift", "Flash", "Tempo", "Sync", "Chord", "Wave",
	}
)

func generateRandomDisplayName() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	adj := handleAdjectives[int(b[0])%len(handleAdjectives)]
	noun := handleNouns[int(b[1])%len(handleNouns)]
	num := 10 + (int(b[2]) % 90)
	return fmt.Sprintf("%s%s-%d", adj, noun, num)
}

func validateDisplayName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	n := len([]rune(name))
	if n < 1 || n > 40 {
		return "", errors.New("Display name must be between 1 and 40 characters.")
	}
	return name, nil
}

func (s *Server) resolveArcadeDisplayName(ctx context.Context, arcadeSlug, userSub string, autoCreate bool) string {
	slug := strings.ToLower(strings.TrimSpace(arcadeSlug))
	sub := strings.TrimSpace(userSub)
	if slug == "" || sub == "" {
		return ""
	}
	if p, err := s.store.GetArcadeProfile(ctx, slug, sub); err == nil && strings.TrimSpace(p.DisplayName) != "" {
		return strings.TrimSpace(p.DisplayName)
	}
	if autoCreate {
		dn := generateRandomDisplayName()
		if err := s.store.UpsertArcadeProfile(ctx, cloudstore.ArcadeProfile{
			ArcadeSlug:  slug,
			UserSub:     sub,
			DisplayName: dn,
		}); err != nil {
			s.cfg.Logger.Warn("Failed to persist auto-generated arcade display name", "arcade", slug, "err", err)
		}
		return dn
	}
	return ""
}

func (s *Server) setArcadeDisplayName(ctx context.Context, arcadeSlug, userSub, rawName string) (cloudstore.ArcadeProfile, error) {
	name, err := validateDisplayName(rawName)
	if err != nil {
		return cloudstore.ArcadeProfile{}, err
	}
	slug := strings.ToLower(strings.TrimSpace(arcadeSlug))
	sub := strings.TrimSpace(userSub)
	profile := cloudstore.ArcadeProfile{
		ArcadeSlug:  slug,
		UserSub:     sub,
		DisplayName: name,
	}
	if err := s.store.UpsertArcadeProfile(ctx, profile); err != nil {
		return cloudstore.ArcadeProfile{}, err
	}
	return profile, nil
}

type cabView struct {
	ID                string    `json:"id"`
	Name              string    `json:"name"`
	GameType          string    `json:"game_type,omitempty"`
	OBSCaptureSource  string    `json:"obs_capture_source,omitempty"`
	OBSSources        []string  `json:"obs_sources,omitempty"`
	AutoSaveDisabled  bool      `json:"auto_save_disabled,omitempty"`
	LowBitratePreview bool      `json:"low_bitrate_preview,omitempty"`
	Online            bool      `json:"online"`
	OBSConnected      bool      `json:"obs_connected"`
	RecordingActive   bool      `json:"recording_active"`
	SplitSupported    bool      `json:"split_supported"`
	RecordingError    string    `json:"recording_error,omitempty"`
	DVRChunkCount     int       `json:"dvr_chunk_count"`
	DVRRetentionHours int       `json:"dvr_retention_hours"`
	DVRSpanSec        float64   `json:"dvr_span_sec"`
	LastSeenAt        time.Time `json:"last_seen_at"`
	cabLimitsView
}

type dvrAnnotationPlayerView struct {
	Label  string `json:"label"`
	RawTag string `json:"raw_tag"`
	Mapped bool   `json:"mapped"`
	IsMe   bool   `json:"is_me"`
}

type dvrAnnotationView struct {
	StartTime time.Time                 `json:"start_time"`
	EndTime   time.Time                 `json:"end_time"`
	Side      int                       `json:"side,omitempty"`
	Players   []dvrAnnotationPlayerView `json:"players"`
	// BasicMode spans have no Side or Players.
	BasicMode bool `json:"basic_mode,omitempty"`
}

type dvrSongPlayerView struct {
	Label  string `json:"label"`
	RawTag string `json:"raw_tag,omitempty"`
	Side   int    `json:"side,omitempty"`
	Chart  string `json:"chart,omitempty"`
	Score  int    `json:"score,omitempty"`
	Result string `json:"result,omitempty"`
	Plate  string `json:"plate,omitempty"`
	Mapped bool   `json:"mapped"`
	IsMe   bool   `json:"is_me"`
}

type dvrSongView struct {
	StartTime time.Time `json:"start_time"`
	EndTime   time.Time `json:"end_time"`
	// ResultAt is a moment when the song's results are on screen. Absent if they never were.
	ResultAt time.Time           `json:"result_at,omitzero"`
	Outcome  string              `json:"outcome,omitempty"`
	Title    string              `json:"title"`
	Players  []dvrSongPlayerView `json:"players"`
}

type dvrChunkView struct {
	cloudstore.DVRChunkMeta
	SpriteURL string `json:"sprite_url,omitempty"`
}

type clipView struct {
	cloudstore.Clip
	VideoURL     string `json:"video_url,omitempty"`
	DownloadURL  string `json:"download_url,omitempty"`
	ThumbnailURL string `json:"thumbnail_url,omitempty"`
}

type commandView struct {
	ID           string                   `json:"id"`
	ArcadeSlug   string                   `json:"arcade_slug"`
	CabID        string                   `json:"cab_id"`
	Type         string                   `json:"type"`
	Status       cloudstore.CommandStatus `json:"status"`
	StatusDetail string                   `json:"status_detail,omitempty"`
	ErrorMessage string                   `json:"error_message,omitempty"`
	ResultJSON   string                   `json:"result_json,omitempty"`
	CreatedAt    time.Time                `json:"created_at"`
	UpdatedAt    time.Time                `json:"updated_at"`
	ExpiresAt    time.Time                `json:"expires_at"`
}

func toCommandView(c cloudstore.Command) commandView {
	return commandView{
		ID:           c.ID,
		ArcadeSlug:   c.ArcadeSlug,
		CabID:        c.CabID,
		Type:         c.Type,
		Status:       c.Status,
		StatusDetail: c.StatusDetail,
		ErrorMessage: c.ErrorMessage,
		ResultJSON:   c.ResultJSON,
		CreatedAt:    c.CreatedAt,
		UpdatedAt:    c.UpdatedAt,
		ExpiresAt:    c.ExpiresAt,
	}
}

func toCabView(c cloudstore.Cab, now time.Time) cabView {
	return cabView{
		ID:                c.ID,
		Name:              c.Name,
		GameType:          c.GameType,
		OBSCaptureSource:  c.OBSCaptureSource,
		OBSSources:        c.OBSSources,
		AutoSaveDisabled:  c.AutoSaveDisabled,
		LowBitratePreview: c.LowBitratePreview,
		Online:            c.Online(now),
		OBSConnected:      c.OBSConnected,
		RecordingActive:   c.RecordingActive,
		SplitSupported:    c.SplitSupported,
		RecordingError:    c.RecordingError,
		DVRChunkCount:     c.DVRChunkCount,
		DVRRetentionHours: c.DVRRetentionHours,
		DVRSpanSec:        c.DVRSpanSec,
		LastSeenAt:        c.LastSeenAt,
		cabLimitsView:     toCabLimitsView(c, now),
	}
}

func (s *Server) loadArcade(w http.ResponseWriter, r *http.Request) (cloudstore.Arcade, bool) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	if cloudstore.IsReservedSlug(slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found."})
		return cloudstore.Arcade{}, false
	}
	arcade, err := s.store.GetArcade(r.Context(), slug)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found."})
		return cloudstore.Arcade{}, false
	}
	if err != nil {
		if isRequestCanceled(r, err) {
			return cloudstore.Arcade{}, false
		}
		s.cfg.Logger.Error("GetArcade failed", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load arcade."})
		return cloudstore.Arcade{}, false
	}
	return arcade, true
}

func youtubeStatusFromProfile(p cloudstore.ArcadeProfile, now time.Time) (connected bool, needsReconnect bool) {
	if p.YouTubeRefreshToken != "" {
		return true, false
	}
	if p.YouTubeAccessToken != "" && now.Before(p.YouTubeTokenExpiry) {
		return true, false
	}
	if p.YouTubeAccessToken != "" {
		return false, true
	}
	return false, false
}

func (s *Server) youtubeTokenStatus(ctx context.Context, arcadeSlug, googleSub string, now time.Time) (connected bool, needsReconnect bool) {
	p, err := s.store.GetArcadeProfile(ctx, arcadeSlug, googleSub)
	if err != nil {
		return false, false
	}
	return youtubeStatusFromProfile(p, now)
}

func (s *Server) handleArcadeMe(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	arcadeInfo := map[string]any{
		"slug":         arcade.Slug,
		"name":         arcade.Name,
		"timezone":     arcade.Timezone,
		"title_prefix": arcade.TitlePrefix,
	}
	oauthReady := s.oauthConfigured()

	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusOK, map[string]any{
			"authenticated":    false,
			"oauth_configured": oauthReady,
			"arcade":           arcadeInfo,
		})
		return
	}

	now := time.Now().UTC()
	isArcadeAdmin := s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub)
	var ytConnected, needsReconnect bool
	profile, profErr := s.store.GetArcadeProfile(r.Context(), arcade.Slug, u.GoogleSub)
	if profErr == nil {
		ytConnected, needsReconnect = youtubeStatusFromProfile(profile, now)
	} else if !errors.Is(profErr, cloudstore.ErrNotFound) {
		s.cfg.Logger.Warn("GetArcadeProfile failed in handleArcadeMe", "arcade", arcade.Slug, "err", profErr)
	}
	displayName := strings.TrimSpace(profile.DisplayName)
	if isArcadeAdmin && displayName == "" {
		displayName = s.resolveArcadeDisplayName(r.Context(), arcade.Slug, u.GoogleSub, true)
	}

	access := profile.Access
	if isArcadeAdmin {
		access = fullAccess
	}

	cabViews := []cabView{}
	clips := []clipView{}
	userJobs := []cloudstore.Job{}
	if isArcadeAdmin || access.Status == cloudstore.AccessApproved {
		cabs, err := s.store.ListCabsByArcade(r.Context(), arcade.Slug)
		if err != nil {
			if isRequestCanceled(r, err) {
				return
			}
			s.cfg.Logger.Error("ListCabsByArcade failed", "arcade", arcade.Slug, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cabs."})
			return
		}
		cabViews = make([]cabView, 0, len(cabs))
		for _, c := range cabs {
			cabViews = append(cabViews, toCabView(c, now))
		}

		rawClips, err := s.store.ListClipsByUserAndArcade(r.Context(), u.GoogleSub, arcade.Slug, allClipsLimit)
		if err != nil {
			if isRequestCanceled(r, err) {
				return
			}
			s.cfg.Logger.Error("ListClipsByUserAndArcade failed", "arcade", arcade.Slug, "err", err)
			rawClips = nil
		}
		clips = make([]clipView, 0, len(rawClips))
		for _, cl := range rawClips {
			if !cl.ExpiresAt.After(now) {
				continue
			}
			cv := clipView{Clip: cl}
			if cl.Status == cloudstore.ClipStatusReady {
				base := fmt.Sprintf("/api/arcades/%s/clips/%s", url.PathEscape(arcade.Slug), url.PathEscape(cl.ID))
				cv.VideoURL = base + "/video"
				cv.DownloadURL = base + "/video?download=1"
				cv.ThumbnailURL = base + "/thumbnail"
			}
			clips = append(clips, cv)
		}

		jobs, err := s.store.ListJobsByUserAndArcade(r.Context(), u.GoogleSub, arcade.Slug, 100)
		if err != nil {
			if isRequestCanceled(r, err) {
				return
			}
			s.cfg.Logger.Error("ListJobsByUserAndArcade failed", "arcade", arcade.Slug, "err", err)
			jobs = nil
		}
		if jobs != nil {
			userJobs = jobs
		}
	}

	body := map[string]any{
		"authenticated":    true,
		"oauth_configured": oauthReady,
		"arcade":           arcadeInfo,
		"supported_games":  gamedetect.SupportedGames(),
		"user": map[string]any{
			"sub":               u.GoogleSub,
			"display_name":      displayName,
			"is_arcade_admin":   isArcadeAdmin,
			"access":            toAccessView(access),
			"youtube_connected": ytConnected,
			"needs_reconnect":   needsReconnect,
			"game_tags":         profile.GameTags,
		},
		"cabs":  cabViews,
		"clips": clips,
		"jobs":  userJobs,
	}
	if isArcadeAdmin {
		// The rest of the page still works without the requests.
		if profiles, err := s.store.ListArcadeProfiles(r.Context(), arcade.Slug); err != nil {
			s.cfg.Logger.Warn("ListArcadeProfiles failed in handleArcadeMe", "arcade", arcade.Slug, "err", err)
		} else {
			body["access_requests"] = slices.DeleteFunc(s.adminPlayers(r.Context(), arcade, profiles), func(p adminPlayerView) bool {
				return p.Status != string(cloudstore.AccessPending)
			})
		}
	}
	writeJSON(w, http.StatusOK, body)
}

type cabAuthResult struct {
	arcade     cloudstore.Arcade
	user       cloudstore.User
	cab        cloudstore.Cab
	statusCode int
	errMsg     string
	canceled   bool
}

// authorizeLiveView guards everything that shows or uses a cab's recording.
func (s *Server) authorizeLiveView(r *http.Request) cabAuthResult {
	u, ok := s.currentUser(r)
	if !ok {
		return cabAuthResult{statusCode: http.StatusUnauthorized, errMsg: "Please sign in with Google first."}
	}
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	if cloudstore.IsReservedSlug(slug) {
		return cabAuthResult{statusCode: http.StatusNotFound, errMsg: "Arcade not found."}
	}
	arcade, err := s.store.GetArcade(r.Context(), slug)
	if errors.Is(err, cloudstore.ErrNotFound) {
		return cabAuthResult{statusCode: http.StatusNotFound, errMsg: "Arcade not found."}
	}
	if err != nil {
		if isRequestCanceled(r, err) {
			return cabAuthResult{canceled: true}
		}
		s.cfg.Logger.Error("GetArcade failed during cab authorization", "arcade", slug, "err", err)
		return cabAuthResult{statusCode: http.StatusInternalServerError, errMsg: "Failed to load arcade."}
	}

	cabID := r.PathValue("cabId")
	cab, err := s.store.GetCab(r.Context(), cabID)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && cab.ArcadeSlug != arcade.Slug) {
		return cabAuthResult{statusCode: http.StatusNotFound, errMsg: "Cab not found."}
	}
	if err != nil {
		if isRequestCanceled(r, err) {
			return cabAuthResult{canceled: true}
		}
		s.cfg.Logger.Error("GetCab failed during cab authorization", "arcade", arcade.Slug, "cab_id", cabID, "err", err)
		return cabAuthResult{statusCode: http.StatusInternalServerError, errMsg: "Failed to load cab."}
	}

	access := s.playerAccess(r.Context(), arcade, u.GoogleSub)
	if !access.CanLiveView() {
		msg := "Ask this arcade for access first."
		switch access.Status {
		case cloudstore.AccessApproved:
			msg = "Live view is turned off for you at this arcade."
		case cloudstore.AccessPending:
			msg = "Your request is waiting for an arcade admin."
		case cloudstore.AccessBlocked:
			msg = "This arcade has blocked your access."
		}
		return cabAuthResult{statusCode: http.StatusForbidden, errMsg: msg}
	}
	return cabAuthResult{
		arcade:     arcade,
		user:       u,
		cab:        cab,
		statusCode: http.StatusOK,
	}
}

func (s *Server) handleUpdateArcadeProfile(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	var req struct {
		DisplayName *string `json:"display_name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	if req.DisplayName == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Provide display_name to update."})
		return
	}

	profile, err := s.setArcadeDisplayName(r.Context(), arcade.Slug, u.GoogleSub, *req.DisplayName)
	if err != nil {
		if strings.Contains(err.Error(), "Display name must be") {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		s.cfg.Logger.Error("setArcadeDisplayName failed", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update display name."})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"display_name": profile.DisplayName,
	})
}

func (s *Server) revokeYouTubeProfileTokens(ctx context.Context, p cloudstore.ArcadeProfile) {
	if !s.oauthConfigured() {
		return
	}
	tok := p.YouTubeRefreshToken
	if tok == "" {
		tok = p.YouTubeAccessToken
	}
	if tok == "" {
		return
	}
	revokeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.google.RevokeToken(revokeCtx, tok); err != nil {
		s.cfg.Logger.Warn("Failed to revoke YouTube token", "arcade", p.ArcadeSlug, "err", err)
	}
}

func (s *Server) handleDisconnectArcadeYouTube(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	if profile, err := s.store.GetArcadeProfile(r.Context(), arcade.Slug, u.GoogleSub); err == nil {
		s.revokeYouTubeProfileTokens(r.Context(), profile)
	}
	if err := s.store.ClearArcadeProfileYouTubeTokens(r.Context(), arcade.Slug, u.GoogleSub); err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
		s.cfg.Logger.Error("ClearArcadeProfileYouTubeTokens failed", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to disconnect YouTube."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	if profiles, err := s.store.ListArcadeProfilesByUser(r.Context(), u.GoogleSub); err != nil {
		s.cfg.Logger.Warn("ListArcadeProfilesByUser failed during account deletion", "err", err)
	} else {
		for _, p := range profiles {
			s.revokeYouTubeProfileTokens(r.Context(), p)
		}
	}
	deletedClips, err := s.store.DeleteUser(r.Context(), u.GoogleSub)
	if errors.Is(err, cloudstore.ErrOwnsArcades) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "Delete your arcades first before deleting your account."})
		return
	}
	if errors.Is(err, cloudstore.ErrLastSuperAdmin) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "Add another site admin before deleting your account."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("DeleteUser failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to delete account."})
		return
	}
	for _, cl := range deletedClips {
		s.queueClipDelete(cl.CabID, cl.ID)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

type accessView struct {
	Status   string `json:"status"` // none, pending, approved, or blocked
	AutoSave bool   `json:"auto_save"`
	LiveView bool   `json:"live_view"`
}

func toAccessView(a cloudstore.PlayerAccess) accessView {
	v := accessView{Status: string(a.Status), AutoSave: a.CanAutoSave(), LiveView: a.CanLiveView()}
	if v.Status == "" {
		v.Status = "none"
	}
	return v
}

var errPlayerBlocked = errors.New("player is blocked")

func (s *Server) handleArcadeJoin(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	var req struct {
		DisplayName string `json:"display_name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	displayName, err := validateDisplayName(req.DisplayName)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if s.playerAccess(r.Context(), arcade, u.GoogleSub).Status == cloudstore.AccessBlocked {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "This arcade has blocked your access."})
		return
	}
	profile, err := s.setArcadeDisplayName(r.Context(), arcade.Slug, u.GoogleSub, displayName)
	if err != nil {
		s.cfg.Logger.Error("setArcadeDisplayName failed during join", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save display name."})
		return
	}
	access := s.playerAccess(r.Context(), arcade, u.GoogleSub)
	if access.Status != cloudstore.AccessApproved {
		access, err = s.store.UpdateArcadeProfileAccess(r.Context(), arcade.Slug, u.GoogleSub, func(a *cloudstore.PlayerAccess) error {
			switch a.Status {
			case cloudstore.AccessBlocked:
				return errPlayerBlocked
			case "":
				*a = cloudstore.PlayerAccess{Status: cloudstore.AccessPending, RequestedAt: time.Now().UTC()}
			}
			return nil
		})
		if errors.Is(err, errPlayerBlocked) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "This arcade has blocked your access."})
			return
		}
		if err != nil {
			s.cfg.Logger.Error("UpdateArcadeProfileAccess failed during join", "arcade", arcade.Slug, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to send your request."})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"display_name": profile.DisplayName, "access": toAccessView(access)})
}

func (s *Server) handleDVRTimeline(w http.ResponseWriter, r *http.Request) {
	authRes := s.authorizeLiveView(r)
	if authRes.canceled {
		return
	}
	if authRes.statusCode != http.StatusOK {
		writeJSON(w, authRes.statusCode, map[string]any{"error": authRes.errMsg})
		return
	}
	now := time.Now().UTC()
	if err := s.store.TouchCabActivity(r.Context(), authRes.cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil && !isRequestCanceled(r, err) {
		s.cfg.Logger.Warn("TouchCabActivity failed", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "err", err)
	}

	tl, err := s.getCabTimelineCached(r.Context(), authRes.cab.ID)
	if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
		if isRequestCanceled(r, err) {
			return
		}
		s.cfg.Logger.Error("GetCabTimeline failed", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load DVR timeline."})
		return
	}

	chunks := make([]dvrChunkView, 0, len(tl.Chunks))
	for _, ch := range tl.Chunks {
		v := dvrChunkView{DVRChunkMeta: ch}
		if ch.SpriteFile != "" {
			v.SpriteURL = fmt.Sprintf("/api/arcades/%s/cabs/%s/dvr/chunks/%s/sprite",
				url.PathEscape(authRes.arcade.Slug),
				url.PathEscape(authRes.cab.ID),
				url.PathEscape(ch.ID),
			)
			if ch.SpriteRev != "" {
				v.SpriteURL += "?v=" + url.QueryEscape(ch.SpriteRev)
			}
		}
		chunks = append(chunks, v)
	}

	hlsGens := tl.HLSGenerations
	if hlsGens == nil {
		hlsGens = []cloudstore.HLSGeneration{}
	}
	hlsPlaylistURL := ""
	if len(hlsGens) > 0 {
		hlsPlaylistURL = fmt.Sprintf("/api/arcades/%s/cabs/%s/dvr/hls/playlist.m3u8",
			url.PathEscape(authRes.arcade.Slug),
			url.PathEscape(authRes.cab.ID),
		)
		if tl.HLSPlaylistEpoch > 0 {
			hlsPlaylistURL += "?e=" + strconv.FormatInt(tl.HLSPlaylistEpoch, 10)
		}
	}

	var profiles []cloudstore.ArcadeProfile
	if (len(tl.Annotations) > 0 || len(tl.Songs) > 0) && strings.TrimSpace(authRes.cab.GameType) != "" {
		profiles, _ = s.store.ListArcadeProfiles(r.Context(), authRes.arcade.Slug)
	}
	annotations := resolveTimelineAnnotationsWithProfiles(profiles, authRes.cab.GameType, authRes.user.GoogleSub, tl.Annotations)
	songs := resolveTimelineSongsWithProfiles(profiles, authRes.cab.GameType, authRes.user.GoogleSub, tl.Songs)

	cv := toCabView(authRes.cab, now)
	cvForETag := cv
	cvForETag.LastSeenAt = time.Time{}
	etagBytes, _ := json.Marshal(map[string]any{
		"cab":              cvForETag,
		"chunks":           chunks,
		"hls_generations":  hlsGens,
		"hls_playlist_url": hlsPlaylistURL,
		"annotations":      annotations,
		"songs":            songs,
	})
	sum := sha256.Sum256(etagBytes)
	etag := `W/"` + hex.EncodeToString(sum[:8]) + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, no-cache")
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	resp := map[string]any{
		"cab":              cv,
		"chunks":           chunks,
		"hls_generations":  hlsGens,
		"hls_playlist_url": hlsPlaylistURL,
		"annotations":      annotations,
		"songs":            songs,
	}
	writeJSON(w, http.StatusOK, resp)
}

func ifNoneMatchMatches(headerVal, etag string) bool {
	if headerVal == "" || etag == "" {
		return false
	}
	norm := func(tag string) string {
		tag = strings.TrimSpace(tag)
		tag = strings.TrimPrefix(tag, "W/")
		return tag
	}
	target := norm(etag)
	for _, part := range strings.Split(headerVal, ",") {
		cand := strings.TrimSpace(part)
		if cand == "*" || norm(cand) == target {
			return true
		}
	}
	return false
}

func resolveTimelineAnnotations(ctx context.Context, store cloudstore.Store, arcadeSlug, gameType, viewerSub string, raw []cloudstore.DVRAnnotation) []dvrAnnotationView {
	if len(raw) == 0 || strings.TrimSpace(gameType) == "" {
		return []dvrAnnotationView{}
	}
	profiles, _ := store.ListArcadeProfiles(ctx, arcadeSlug)
	return resolveTimelineAnnotationsWithProfiles(profiles, gameType, viewerSub, raw)
}

func resolveTimelineAnnotationsWithProfiles(profiles []cloudstore.ArcadeProfile, gameType, viewerSub string, raw []cloudstore.DVRAnnotation) []dvrAnnotationView {
	if len(raw) == 0 || strings.TrimSpace(gameType) == "" {
		return []dvrAnnotationView{}
	}
	out := make([]dvrAnnotationView, 0, len(raw))
	for _, ann := range raw {
		if ann.BasicMode {
			out = append(out, dvrAnnotationView{
				StartTime: ann.StartTime.UTC(),
				EndTime:   ann.EndTime.UTC(),
				Players:   []dvrAnnotationPlayerView{},
				BasicMode: true,
			})
			continue
		}
		if len(ann.RawTags) == 0 {
			continue
		}
		players := make([]dvrAnnotationPlayerView, 0, len(ann.RawTags))
		for _, rt := range ann.RawTags {
			normTag := gamedetect.NormalizeGameTag(rt)
			if normTag == "" {
				continue
			}
			pv := dvrAnnotationPlayerView{
				Label:  normTag,
				RawTag: normTag,
			}
			for _, p := range profiles {
				cfgTag := p.GameTags[gameType]
				if cfgTag != "" && gamedetect.TagsMatch(cfgTag, normTag) {
					name := strings.TrimSpace(p.DisplayName)
					if name == "" {
						name = normTag
					}
					pv.Label = name
					pv.Mapped = true
					pv.IsMe = p.UserSub == viewerSub
					break
				}
			}
			players = append(players, pv)
		}
		if len(players) > 0 {
			out = append(out, dvrAnnotationView{
				StartTime: ann.StartTime.UTC(),
				EndTime:   ann.EndTime.UTC(),
				Side:      ann.Side,
				Players:   players,
			})
		}
	}
	return out
}

func resolveTimelineSongs(ctx context.Context, store cloudstore.Store, arcadeSlug, gameType, viewerSub string, raw []cloudstore.DVRSongAnnotation) []dvrSongView {
	if len(raw) == 0 || strings.TrimSpace(gameType) == "" {
		return []dvrSongView{}
	}
	profiles, _ := store.ListArcadeProfiles(ctx, arcadeSlug)
	return resolveTimelineSongsWithProfiles(profiles, gameType, viewerSub, raw)
}

func resolveTimelineSongsWithProfiles(profiles []cloudstore.ArcadeProfile, gameType, viewerSub string, raw []cloudstore.DVRSongAnnotation) []dvrSongView {
	if len(raw) == 0 || strings.TrimSpace(gameType) == "" {
		return []dvrSongView{}
	}
	out := make([]dvrSongView, 0, len(raw))
	for _, song := range raw {
		players := make([]dvrSongPlayerView, 0, len(song.Players))
		for _, sp := range song.Players {
			normTag := gamedetect.NormalizeGameTag(sp.RawTag)
			pv := dvrSongPlayerView{
				Label:  normTag,
				RawTag: normTag,
				Side:   sp.Side,
				Chart:  strings.ToUpper(strings.TrimSpace(sp.Chart)),
				Score:  sp.Score,
				Result: sp.Result,
				Plate:  sp.Plate,
			}
			if normTag != "" {
				for _, p := range profiles {
					cfgTag := p.GameTags[gameType]
					if cfgTag != "" && gamedetect.TagsMatch(cfgTag, normTag) {
						name := strings.TrimSpace(p.DisplayName)
						if name == "" {
							name = normTag
						}
						pv.Label = name
						pv.Mapped = true
						pv.IsMe = p.UserSub == viewerSub
						break
					}
				}
			}
			if pv.Label == "" && sp.Side > 0 {
				pv.Label = fmt.Sprintf("P%d", sp.Side)
			}
			players = append(players, pv)
		}
		if strings.TrimSpace(song.Title) != "" || len(players) > 0 || song.Outcome != cloudstore.SongOutcomeFinished {
			out = append(out, dvrSongView{
				StartTime: song.StartTime.UTC(),
				EndTime:   song.EndTime.UTC(),
				ResultAt:  song.ResultTime().UTC(),
				Outcome:   song.Outcome,
				Title:     strings.TrimSpace(song.Title),
				Players:   players,
			})
		}
	}
	return out
}

func (s *Server) getCabTimelineCached(ctx context.Context, cabID string) (cloudstore.CabTimeline, error) {
	now := time.Now()
	s.timelineMu.Lock()
	if ent, ok := s.timelineCache[cabID]; ok && now.Before(ent.expiresAt) {
		s.timelineMu.Unlock()
		if !ent.found {
			return cloudstore.CabTimeline{}, cloudstore.ErrNotFound
		}
		return ent.tl, nil
	}
	gen := s.timelineGen[cabID]
	ttl := s.timelineTTL
	if ttl <= 0 {
		ttl = timelineCacheTTL
	}
	s.timelineMu.Unlock()

	tl, err := s.store.GetCabTimeline(ctx, cabID)
	if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
		return cloudstore.CabTimeline{}, err
	}
	ent := cachedTimeline{
		tl:        tl,
		found:     err == nil,
		expiresAt: time.Now().Add(ttl),
	}
	s.timelineMu.Lock()
	if s.timelineGen[cabID] == gen {
		if s.timelineCache == nil {
			s.timelineCache = make(map[string]cachedTimeline)
		}
		s.timelineCache[cabID] = ent
	}
	s.timelineMu.Unlock()
	if !ent.found {
		return cloudstore.CabTimeline{}, cloudstore.ErrNotFound
	}
	return tl, nil
}

func (s *Server) invalidateCabTimelineCache(cabID string) {
	s.timelineMu.Lock()
	delete(s.timelineCache, cabID)
	delete(s.playlistCache, cabID)
	if s.timelineGen == nil {
		s.timelineGen = make(map[string]uint64)
	}
	s.timelineGen[cabID]++
	s.timelineMu.Unlock()
}

func (s *Server) handleDVRChunkSprite(w http.ResponseWriter, r *http.Request) {
	authRes := s.authorizeLiveView(r)
	if authRes.canceled {
		return
	}
	if authRes.statusCode != http.StatusOK {
		http.Error(w, authRes.errMsg, authRes.statusCode)
		return
	}
	chunkID := r.PathValue("chunkId")
	tl, err := s.getCabTimelineCached(r.Context(), authRes.cab.ID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	for _, ch := range tl.Chunks {
		if ch.ID == chunkID && ch.SpriteFile != "" {
			rev := ""
			cacheControl := "private, max-age=86400, immutable"
			if ch.Live {
				rev = ch.SpriteRev
				if rev == "" {
					rev = r.URL.Query().Get("v")
				}
				cacheControl = "private, max-age=15"
			}
			s.serveCabFileCached(w, r, authRes.cab.ID, tunnel.RootSprites, ch.SpriteFile, rev, "image/jpeg", cacheControl, "")
			return
		}
	}
	http.NotFound(w, r)
}

func (s *Server) handleDVRHLSPlaylist(w http.ResponseWriter, r *http.Request) {
	authRes := s.authorizeLiveView(r)
	if authRes.canceled {
		return
	}
	if authRes.statusCode != http.StatusOK {
		http.Error(w, authRes.errMsg, authRes.statusCode)
		return
	}
	now := time.Now().UTC()
	if err := s.store.TouchCabActivity(r.Context(), authRes.cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil && !isRequestCanceled(r, err) {
		s.cfg.Logger.Warn("TouchCabActivity failed for HLS playlist", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "err", err)
	}

	tl, err := s.getCabTimelineCached(r.Context(), authRes.cab.ID)
	if err != nil || len(tl.HLSGenerations) == 0 {
		http.Error(w, "Live HLS preview is not ready yet.", http.StatusNotFound)
		return
	}
	body, ok := s.getRenderedHLSPlaylistCached(authRes.cab.ID, tl)
	if !ok {
		http.Error(w, "Live HLS preview is not ready yet.", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, body)
}

func (s *Server) getRenderedHLSPlaylistCached(cabID string, tl cloudstore.CabTimeline) (string, bool) {
	s.timelineMu.Lock()
	gen := s.timelineGen[cabID]
	if ent, ok := s.playlistCache[cabID]; ok &&
		ent.gen == gen &&
		ent.updatedAt.Equal(tl.UpdatedAt) &&
		ent.mediaSeq == tl.HLSMediaSequence &&
		ent.epoch == tl.HLSPlaylistEpoch &&
		ent.genCount == len(tl.HLSGenerations) {
		body, valid := ent.body, ent.ok
		s.timelineMu.Unlock()
		return body, valid
	}
	s.timelineMu.Unlock()

	body, ok := renderHLSPlaylist(tl)
	s.timelineMu.Lock()
	if s.timelineGen[cabID] == gen {
		if s.playlistCache == nil {
			s.playlistCache = make(map[string]cachedHLSPlaylist)
		}
		s.playlistCache[cabID] = cachedHLSPlaylist{
			gen:       gen,
			updatedAt: tl.UpdatedAt,
			mediaSeq:  tl.HLSMediaSequence,
			epoch:     tl.HLSPlaylistEpoch,
			genCount:  len(tl.HLSGenerations),
			body:      body,
			ok:        ok,
		}
	}
	s.timelineMu.Unlock()
	return body, ok
}

func writeHLSPlaylist(w http.ResponseWriter, tl cloudstore.CabTimeline) {
	body, ok := renderHLSPlaylist(tl)
	if !ok {
		http.Error(w, "Live HLS preview is not ready yet.", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, body)
}

func renderHLSPlaylist(tl cloudstore.CabTimeline) (string, bool) {
	maxDurSec := 4
	totalSegs := 0
	for _, gen := range tl.HLSGenerations {
		if len(gen.DurationsMs) == 0 {
			continue
		}
		for _, ms := range gen.DurationsMs {
			totalSegs++
			sec := (ms + 999) / 1000
			if sec > maxDurSec {
				maxDurSec = sec
			}
		}
	}
	if totalSegs == 0 {
		return "", false
	}

	mediaSeq := int64(0)
	if tl.HLSPlaylistEpoch > 0 || tl.HLSMediaSequence > 0 {
		mediaSeq = max(tl.HLSMediaSequence, 0)
	}
	discSeq := max(tl.HLSDiscontinuitySequence, 0)

	var b strings.Builder
	b.Grow(totalSegs*48 + 256)
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:7\n")
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", maxDurSec)
	fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n", mediaSeq)
	fmt.Fprintf(&b, "#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", discSeq)
	b.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")

	genWritten := 0
	for _, gen := range tl.HLSGenerations {
		if len(gen.DurationsMs) == 0 || !isValidSegmentID(gen.ID) {
			continue
		}
		if genWritten > 0 {
			b.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		fmt.Fprintf(&b, "#EXT-X-MAP:URI=\"files/init-%s.mp4\"\n", gen.ID)
		if !gen.StartTime.IsZero() {
			fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n", gen.StartTime.UTC().Format(time.RFC3339Nano))
		}
		for i, ms := range gen.DurationsMs {
			fmt.Fprintf(&b, "#EXTINF:%.3f,\n", float64(ms)/1000.0)
			fmt.Fprintf(&b, "files/seg-%s-%06d.m4s\n", gen.ID, gen.FirstSeq+i)
		}
		genWritten++
	}

	return b.String(), true
}

func hlsFileAllowed(gens []cloudstore.HLSGeneration, name string) (contentType string, ok bool) {
	if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return "", false
	}
	if strings.HasPrefix(name, "init-") && strings.HasSuffix(name, ".mp4") {
		genID := strings.TrimSuffix(strings.TrimPrefix(name, "init-"), ".mp4")
		for _, g := range gens {
			if g.ID == genID {
				return "video/mp4", true
			}
		}
		return "", false
	}
	if strings.HasPrefix(name, "seg-") && strings.HasSuffix(name, ".m4s") {
		body := strings.TrimSuffix(strings.TrimPrefix(name, "seg-"), ".m4s")
		idx := strings.LastIndexByte(body, '-')
		if idx <= 0 {
			return "", false
		}
		genID := body[:idx]
		seq, err := strconv.Atoi(body[idx+1:])
		if err != nil || seq < 0 {
			return "", false
		}
		for _, g := range gens {
			if g.ID == genID && seq >= g.FirstSeq && seq < g.FirstSeq+len(g.DurationsMs) {
				return "video/iso.segment", true
			}
		}
	}
	return "", false
}

func (s *Server) handleDVRHLSFile(w http.ResponseWriter, r *http.Request) {
	authRes := s.authorizeLiveView(r)
	if authRes.canceled {
		return
	}
	if authRes.statusCode != http.StatusOK {
		http.Error(w, authRes.errMsg, authRes.statusCode)
		return
	}
	name := r.PathValue("name")
	tl, err := s.getCabTimelineCached(r.Context(), authRes.cab.ID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ct, ok := hlsFileAllowed(tl.HLSGenerations, name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.serveCabFileCached(w, r, authRes.cab.ID, tunnel.RootHLS, name, "", ct, "private, max-age=86400, immutable", "")
}

func (s *Server) handleDVRSplit(w http.ResponseWriter, r *http.Request) {
	authRes := s.authorizeLiveView(r)
	if authRes.canceled {
		return
	}
	if authRes.statusCode != http.StatusOK {
		writeJSON(w, authRes.statusCode, map[string]any{"error": authRes.errMsg})
		return
	}

	now := time.Now().UTC()
	if !authRes.cab.Online(now) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Cab daemon is offline."})
		return
	}
	if !authRes.cab.RecordingActive {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "OBS recording is not active on this cab."})
		return
	}
	if !authRes.cab.LastSplitAt.IsZero() {
		elapsed := now.Sub(authRes.cab.LastSplitAt)
		if elapsed < splitCooldown {
			retryAfter := int((splitCooldown - elapsed + time.Second - 1) / time.Second)
			if retryAfter < 1 {
				retryAfter = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error": fmt.Sprintf("Please wait %d seconds before splitting again.", retryAfter),
			})
			return
		}
	}

	if err := s.store.TouchCabSplit(r.Context(), authRes.cab.ID, now); err != nil {
		s.cfg.Logger.Error("TouchCabSplit failed", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to record split cooldown."})
		return
	}

	cmd := cloudstore.Command{
		ID:             uuid.NewString(),
		ArcadeSlug:     authRes.arcade.Slug,
		CabID:          authRes.cab.ID,
		Type:           "split_now",
		RequestedBySub: authRes.user.GoogleSub,
		Status:         cloudstore.CommandPending,
		StatusDetail:   "Queued — waiting for cab daemon…",
		CreatedAt:      now,
		UpdatedAt:      now,
		ExpiresAt:      now.Add(60 * time.Second),
	}
	if err := s.store.CreateCommand(r.Context(), cmd); err != nil {
		s.cfg.Logger.Error("CreateCommand failed for split_now", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "cmd_id", cmd.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to queue split command."})
		return
	}
	if err := s.store.TouchCabActivity(r.Context(), authRes.cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil && !isRequestCanceled(r, err) {
		s.cfg.Logger.Warn("TouchCabActivity failed after split_now", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "cmd_id", cmd.ID, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"command": toCommandView(cmd)})
}

func (s *Server) handleGetCommand(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	cmdID := r.PathValue("cmdId")
	cmd, err := s.store.GetCommand(r.Context(), cmdID)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && cmd.ArcadeSlug != arcade.Slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Command not found."})
		return
	}
	if err != nil {
		if isRequestCanceled(r, err) {
			return
		}
		s.cfg.Logger.Error("GetCommand failed", "arcade", arcade.Slug, "cmd_id", cmdID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load command."})
		return
	}
	cab, err := s.store.GetCab(r.Context(), cmd.CabID)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && cab.ArcadeSlug != arcade.Slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
		return
	}
	if err != nil {
		if isRequestCanceled(r, err) {
			return
		}
		s.cfg.Logger.Error("GetCab failed in handleGetCommand", "arcade", arcade.Slug, "cab_id", cmd.CabID, "cmd_id", cmd.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cab."})
		return
	}
	if cmd.Type != "split_now" {
		if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
			return
		}
	} else if cmd.RequestedBySub != u.GoogleSub && !s.playerAccess(r.Context(), arcade, u.GoogleSub).CanLiveView() {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "You do not have access to this command."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"command": toCommandView(cmd)})
}

func (s *Server) arcadeLocation(a cloudstore.Arcade) *time.Location {
	if tz := strings.TrimSpace(a.Timezone); tz != "" {
		if loc, err := time.LoadLocation(tz); err == nil {
			return loc
		}
	}
	return time.UTC
}

func (s *Server) arcadeTitlePrefix(a cloudstore.Arcade) string {
	if p := strings.TrimSpace(a.TitlePrefix); p != "" {
		return p
	}
	return defaultTitlePrefix
}

func parseRFC3339Flexible(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, errors.New("timestamp is required")
	}
	return time.Parse(time.RFC3339Nano, s)
}

func validateClipTitle(raw string) (string, error) {
	title := strings.TrimSpace(raw)
	if title == "" {
		return "", errors.New("Title is required.")
	}
	if strings.ContainsAny(title, "<>") {
		return "", errors.New("Title cannot contain '<' or '>' characters.")
	}
	if utf8.RuneCountInString(title) > maxClipTitleRunes {
		return "", errors.New("Title must be 100 characters or fewer.")
	}
	return title, nil
}

func (s *Server) handleCreateClip(w http.ResponseWriter, r *http.Request) {
	authRes := s.authorizeLiveView(r)
	if authRes.canceled {
		return
	}
	if authRes.statusCode != http.StatusOK {
		writeJSON(w, authRes.statusCode, map[string]any{"error": authRes.errMsg})
		return
	}

	var req struct {
		StartTime string `json:"start_time"`
		EndTime   string `json:"end_time"`
		Title     string `json:"title"`
		// ReplaceClipID is the auto-saved clip that the player agreed to lose.
		ReplaceClipID string `json:"replace_clip_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	start, err := parseRFC3339Flexible(req.StartTime)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid start_time (expected RFC3339)."})
		return
	}
	end, err := parseRFC3339Flexible(req.EndTime)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid end_time (expected RFC3339)."})
		return
	}
	if end.Sub(start) < time.Second {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Clip range must be at least 1 second long."})
		return
	}
	if end.Sub(start) > cloudstore.MaxClipDuration {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Clips can be at most 4 hours long."})
		return
	}

	now := time.Now().UTC()
	if !authRes.cab.Online(now) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Cab daemon is offline."})
		return
	}

	rawTitle := strings.TrimSpace(req.Title)
	if rawTitle == "" {
		rawTitle = fmt.Sprintf("%s — %s",
			s.arcadeTitlePrefix(authRes.arcade),
			start.In(s.arcadeLocation(authRes.arcade)).Format("2006-01-02 3:04 PM"),
		)
	}
	title, err := validateClipTitle(rawTitle)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	unlock := s.lockPlayerClipLimit(authRes.cab.ID, authRes.user.GoogleSub)
	defer unlock()
	shelf, err := s.loadClipShelf(r.Context(), authRes.user.GoogleSub, authRes.cab, now)
	if err != nil {
		s.cfg.Logger.Error("Counting clips failed", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to queue clip extraction."})
		return
	}
	var replaced *cloudstore.Clip
	if limit := authRes.cab.ClipLimit(); len(shelf.clips) >= limit {
		replaced = shelf.oldestAutoSaved()
		if replaced == nil {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error_code": "clip_limit",
				"error":      shelf.fullMessage(),
			})
			return
		}
		if req.ReplaceClipID != replaced.ID {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error_code": "clip_limit_replace",
				"error":      fmt.Sprintf("You have %d of %d clips on this cab.", len(shelf.clips), limit),
				"replace":    map[string]any{"id": replaced.ID, "title": replaced.Title, "created_at": replaced.CreatedAt},
			})
			return
		}
	}

	clip := cloudstore.Clip{
		ID:           uuid.NewString(),
		ArcadeSlug:   authRes.arcade.Slug,
		CabID:        authRes.cab.ID,
		CabName:      authRes.cab.Name,
		UserSub:      authRes.user.GoogleSub,
		Title:        title,
		StartTime:    start.UTC(),
		EndTime:      end.UTC(),
		DurationSec:  end.Sub(start).Seconds(),
		Status:       cloudstore.ClipStatusQueued,
		StatusDetail: "Queued — waiting for cab daemon…",
		CreatedAt:    now,
		UpdatedAt:    now,
		ExpiresAt:    now.Add(authRes.cab.ClipRetention()),
	}
	if err := s.store.CreateClip(r.Context(), clip); err != nil {
		s.cfg.Logger.Error("CreateClip failed", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "clip_id", clip.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to queue clip extraction."})
		return
	}
	if replaced != nil {
		if err := s.deleteClip(r.Context(), *replaced); err != nil {
			s.cfg.Logger.Warn("Deleting the replaced clip failed", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "clip_id", replaced.ID, "err", err)
		}
	}
	if err := s.store.TouchCabActivity(r.Context(), authRes.cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed after CreateClip", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "clip_id", clip.ID, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"clip": clip})
}

func (s *Server) approvedAccessError(ctx context.Context, arcade cloudstore.Arcade, userSub string) string {
	access := s.playerAccess(ctx, arcade, userSub)
	if access.Status == cloudstore.AccessApproved {
		return ""
	}
	if access.Status == cloudstore.AccessBlocked {
		return "This arcade has blocked your access."
	}
	return "Arcade access is required."
}

func (s *Server) authorizeClipRead(w http.ResponseWriter, r *http.Request) (cloudstore.Clip, bool) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return cloudstore.Clip{}, false
	}
	u, authed := s.currentUser(r)
	if !authed {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return cloudstore.Clip{}, false
	}
	clip, err := s.store.GetClip(r.Context(), r.PathValue("clipId"))
	now := time.Now().UTC()
	if err != nil || clip.UserSub != u.GoogleSub || clip.ArcadeSlug != arcade.Slug || clip.Status != cloudstore.ClipStatusReady || !now.Before(clip.ExpiresAt) || !isValidSegmentID(clip.ID) {
		http.NotFound(w, r)
		return cloudstore.Clip{}, false
	}
	if msg := s.approvedAccessError(r.Context(), arcade, u.GoogleSub); msg != "" {
		http.Error(w, msg, http.StatusForbidden)
		return cloudstore.Clip{}, false
	}
	return clip, true
}

func (s *Server) handleClipVideo(w http.ResponseWriter, r *http.Request) {
	clip, ok := s.authorizeClipRead(w, r)
	if !ok {
		return
	}

	disposition := ""
	cacheControl := "private, max-age=3600"
	if r.URL.Query().Get("download") == "1" {
		disposition = fmt.Sprintf(`attachment; filename="%s.mp4"`, slugifyFilename(clip.Title))
		cacheControl = "private, no-store"
	}
	s.serveCabFileDirect(w, r, clip.CabID, tunnel.RootClips, clip.ID+".mp4", "video/mp4", cacheControl, disposition)
}

func (s *Server) handleClipThumbnail(w http.ResponseWriter, r *http.Request) {
	clip, ok := s.authorizeClipRead(w, r)
	if !ok {
		return
	}
	s.serveCabFileCached(w, r, clip.CabID, tunnel.RootClips, clip.ID+".jpg", "", "image/jpeg", "private, max-age=86400", "")
}

func (s *Server) handleDeleteClip(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	clipID := r.PathValue("clipId")
	clip, err := s.store.GetClip(r.Context(), clipID)
	if err != nil || clip.UserSub != u.GoogleSub || clip.ArcadeSlug != arcade.Slug {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Clip not found."})
		return
	}
	if msg := s.approvedAccessError(r.Context(), arcade, u.GoogleSub); msg != "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": msg})
		return
	}
	if err := s.deleteClip(r.Context(), clip); err != nil {
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Clip not found."})
			return
		}
		s.cfg.Logger.Error("DeleteClip failed", "arcade", arcade.Slug, "clip_id", clip.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to delete clip."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleUploadClip(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	clip, err := s.store.GetClip(r.Context(), r.PathValue("clipId"))
	if err != nil || clip.UserSub != u.GoogleSub || clip.ArcadeSlug != arcade.Slug {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Clip not found."})
		return
	}
	if msg := s.approvedAccessError(r.Context(), arcade, u.GoogleSub); msg != "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": msg})
		return
	}
	now := time.Now().UTC()
	if !now.Before(clip.ExpiresAt) {
		writeJSON(w, http.StatusGone, map[string]any{"error": "This clip has expired."})
		return
	}
	if clip.Status != cloudstore.ClipStatusReady {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Clip is not ready for YouTube upload yet."})
		return
	}

	var req struct {
		Title string `json:"title"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
			return
		}
	}
	rawTitle := strings.TrimSpace(req.Title)
	if rawTitle == "" {
		rawTitle = clip.Title
	}
	title, err := validateClipTitle(rawTitle)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	if !s.oauthConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Google OAuth is not configured on this server yet."})
		return
	}
	connected, _ := s.youtubeTokenStatus(r.Context(), arcade.Slug, u.GoogleSub, now)
	if !connected {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error_code": "youtube_not_connected",
			"error":      "Connect your YouTube account for this arcade before uploading clips.",
		})
		return
	}
	if _, err := s.google.ValidArcadeYouTubeAccessToken(r.Context(), s.store, arcade.Slug, u.GoogleSub); err != nil {
		s.cfg.Logger.Warn("Failed to validate YouTube token for clip upload", "arcade", arcade.Slug, "cab_id", clip.CabID, "clip_id", clip.ID, "err", err)
		if errors.Is(err, auth.ErrReauthRequired) || errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error_code": "youtube_not_connected",
				"error":      "Your YouTube authorization for this arcade expired. Please reconnect YouTube.",
			})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Could not refresh Google token: " + err.Error()})
		return
	}

	job := cloudstore.Job{
		ID:           uuid.NewString(),
		ArcadeSlug:   arcade.Slug,
		CabID:        clip.CabID,
		CabName:      clip.CabName,
		ClipID:       clip.ID,
		UserSub:      u.GoogleSub,
		Title:        title,
		Status:       cloudstore.JobStatusQueued,
		StatusDetail: "Waiting for cab daemon to upload to YouTube…",
		BytesTotal:   clip.SizeBytes,
		DurationSec:  clip.DurationSec,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := s.store.CreateJob(r.Context(), job); err != nil {
		s.cfg.Logger.Error("CreateJob failed", "arcade", arcade.Slug, "cab_id", clip.CabID, "job_id", job.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to queue YouTube upload."})
		return
	}
	if err := s.store.TouchCabActivity(r.Context(), clip.CabID, now.Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed after CreateJob", "arcade", arcade.Slug, "cab_id", clip.CabID, "job_id", job.ID, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"job": job})
}

func (s *Server) handleRetryJob(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	job, err := s.store.GetJob(r.Context(), r.PathValue("jobId"))
	if err != nil || job.ArcadeSlug != arcade.Slug || job.UserSub != u.GoogleSub {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Upload job not found."})
		return
	}
	if msg := s.approvedAccessError(r.Context(), arcade, u.GoogleSub); msg != "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": msg})
		return
	}
	now := time.Now().UTC()
	isStaleUploading := job.Status == cloudstore.JobStatusUploading && !job.UpdatedAt.IsZero() && now.Sub(job.UpdatedAt) > staleUploadRetryAfter
	if job.Status != cloudstore.JobStatusFailed && !isStaleUploading {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Only failed jobs or stalled uploads (inactive for over 15 minutes) can be retried."})
		return
	}
	if !s.oauthConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Google OAuth is not configured on this server yet."})
		return
	}
	if _, err := s.google.ValidArcadeYouTubeAccessToken(r.Context(), s.store, arcade.Slug, u.GoogleSub); err != nil {
		s.cfg.Logger.Warn("Failed to validate YouTube token for retry", "arcade", arcade.Slug, "cab_id", job.CabID, "job_id", job.ID, "err", err)
		if errors.Is(err, auth.ErrReauthRequired) || errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error_code": "youtube_not_connected",
				"error":      "Your YouTube authorization for this arcade expired. Please reconnect YouTube.",
			})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}

	job.Status = cloudstore.JobStatusQueued
	job.StatusDetail = "Queued for retry…"
	job.BytesUploaded = 0
	job.ErrorCode = ""
	job.ErrorMessage = ""
	job.CanRetry = false
	if err := s.store.UpdateJob(r.Context(), job); err != nil {
		s.cfg.Logger.Error("UpdateJob failed during retry", "arcade", arcade.Slug, "cab_id", job.CabID, "job_id", job.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to retry job."})
		return
	}
	if err := s.store.TouchCabActivity(r.Context(), job.CabID, time.Now().UTC().Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed during retry", "arcade", arcade.Slug, "cab_id", job.CabID, "job_id", job.ID, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"job": job})
}

func (s *Server) handleSetJobArchived(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	job, err := s.store.GetJob(r.Context(), r.PathValue("jobId"))
	if err != nil || job.ArcadeSlug != arcade.Slug || job.UserSub != u.GoogleSub {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Upload job not found."})
		return
	}
	if msg := s.approvedAccessError(r.Context(), arcade, u.GoogleSub); msg != "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": msg})
		return
	}
	var req struct {
		Archived *bool `json:"archived"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req)
	}
	archived := true
	if req.Archived != nil {
		archived = *req.Archived
	}
	if archived && job.Status != cloudstore.JobStatusDone {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Only completed uploads can be archived."})
		return
	}
	job.Archived = archived
	if err := s.store.UpdateJob(r.Context(), job); err != nil {
		s.cfg.Logger.Error("UpdateJob failed during archive toggle", "arcade", arcade.Slug, "job_id", job.ID, "archived", archived, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update upload archive state."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": job})
}

func (s *Server) handleArchiveAllJobs(w http.ResponseWriter, r *http.Request) {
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
	jobs, err := s.store.ListJobsByUserAndArcade(r.Context(), u.GoogleSub, arcade.Slug, 100)
	if err != nil {
		s.cfg.Logger.Error("ListJobsByUserAndArcade failed during archive-all", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to list uploads."})
		return
	}
	archivedCount := 0
	for _, job := range jobs {
		if job.Status != cloudstore.JobStatusDone || job.Archived {
			continue
		}
		job.Archived = true
		if err := s.store.UpdateJob(r.Context(), job); err != nil {
			s.cfg.Logger.Error("UpdateJob failed during archive-all", "arcade", arcade.Slug, "job_id", job.ID, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to archive uploads."})
			return
		}
		archivedCount++
	}
	writeJSON(w, http.StatusOK, map[string]any{"archived_count": archivedCount})
}

// --- Arcade Admin APIs ---

type adminArcadeView struct {
	Slug         string `json:"slug"`
	Name         string `json:"name"`
	Timezone     string `json:"timezone"`
	TitlePrefix  string `json:"title_prefix"`
	CoAdminCount int    `json:"coadmin_count"`
}

func (s *Server) toAdminArcadeView(a cloudstore.Arcade) adminArcadeView {
	return adminArcadeView{
		Slug:         a.Slug,
		Name:         a.Name,
		Timezone:     a.Timezone,
		TitlePrefix:  a.TitlePrefix,
		CoAdminCount: len(cloudstore.NormalizeIDs(a.AdminSubs)),
	}
}

type adminCabView struct {
	ID                string    `json:"id"`
	Name              string    `json:"name"`
	GameType          string    `json:"game_type,omitempty"`
	OBSCaptureSource  string    `json:"obs_capture_source,omitempty"`
	OBSSources        []string  `json:"obs_sources,omitempty"`
	AutoSaveDisabled  bool      `json:"auto_save_disabled,omitempty"`
	LowBitratePreview bool      `json:"low_bitrate_preview,omitempty"`
	Online            bool      `json:"online"`
	OBSConnected      bool      `json:"obs_connected"`
	RecordingActive   bool      `json:"recording_active"`
	SplitSupported    bool      `json:"split_supported"`
	RecordingError    string    `json:"recording_error,omitempty"`
	DVRChunkCount     int       `json:"dvr_chunk_count"`
	DVRRetentionHours int       `json:"dvr_retention_hours"`
	DVRSpanSec        float64   `json:"dvr_span_sec"`
	OBSVersion        string    `json:"obs_version,omitempty"`
	DaemonVersion     string    `json:"daemon_version,omitempty"`
	LastSeenAt        time.Time `json:"last_seen_at"`
	cabLimitsView
	cabControlView
}

type adminPlayerView struct {
	UserSub     string            `json:"user_sub"`
	DisplayName string            `json:"display_name"`
	Role        string            `json:"role"`   // player, admin, owner, or super_admin
	Status      string            `json:"status"` // none, pending, approved, or blocked
	AutoSave    bool              `json:"auto_save"`
	LiveView    bool              `json:"live_view"`
	RequestedAt *time.Time        `json:"requested_at,omitempty"`
	GameTags    map[string]string `json:"game_tags,omitempty"`
}

func arcadeRole(arcade cloudstore.Arcade, sub string, superAdmins []string) string {
	switch {
	case arcade.IsOwner(sub, nil):
		return "owner"
	case arcade.CanAdmin(sub, nil):
		return "admin"
	case arcade.CanAdmin(sub, superAdmins):
		return "super_admin"
	default:
		return "player"
	}
}

func toAdminPlayerView(p cloudstore.ArcadeProfile, role string) adminPlayerView {
	access := p.Access
	if role != "player" {
		access = fullAccess
	}
	av := toAccessView(access)
	v := adminPlayerView{
		UserSub: p.UserSub, DisplayName: strings.TrimSpace(p.DisplayName), Role: role,
		Status: av.Status, AutoSave: av.AutoSave, LiveView: av.LiveView, GameTags: p.GameTags,
	}
	if !p.Access.RequestedAt.IsZero() {
		v.RequestedAt = &p.Access.RequestedAt
	}
	if v.DisplayName == "" {
		v.DisplayName = "Unnamed player"
	}
	return v
}

// adminPlayers lists everyone an admin can manage. People who only opened the page are left out.
func (s *Server) adminPlayers(ctx context.Context, arcade cloudstore.Arcade, profiles []cloudstore.ArcadeProfile) []adminPlayerView {
	superAdmins := s.superAdminSubs(ctx)
	out := []adminPlayerView{}
	listed := map[string]bool{}
	for _, p := range profiles {
		v := toAdminPlayerView(p, arcadeRole(arcade, p.UserSub, superAdmins))
		listed[p.UserSub] = true
		if v.Role != "player" || v.Status != "none" || len(v.GameTags) > 0 {
			out = append(out, v)
		}
	}
	for _, sub := range cloudstore.NormalizeIDs(append([]string{arcade.OwnerSub}, arcade.AdminSubs...)) {
		if !listed[sub] {
			out = append(out, toAdminPlayerView(cloudstore.ArcadeProfile{UserSub: sub}, arcadeRole(arcade, sub, superAdmins)))
		}
	}
	return out
}

type adminUnmappedTagView struct {
	GameType   string    `json:"game_type"`
	Tag        string    `json:"tag"`
	LastSeenAt time.Time `json:"last_seen_at"`
	CabName    string    `json:"cab_name"`
}

func (s *Server) handleAdminOverview(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Admin access required."})
		return
	}

	cabs, err := s.store.ListCabsByArcade(r.Context(), arcade.Slug)
	if err != nil {
		if isRequestCanceled(r, err) {
			return
		}
		s.cfg.Logger.Error("ListCabsByArcade failed in admin overview", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cabs."})
		return
	}

	_ = s.resolveArcadeDisplayName(r.Context(), arcade.Slug, u.GoogleSub, true)
	profiles, err := s.store.ListArcadeProfiles(r.Context(), arcade.Slug)
	if err != nil {
		if isRequestCanceled(r, err) {
			return
		}
		s.cfg.Logger.Error("ListArcadeProfiles failed in admin overview", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load players."})
		return
	}
	now := time.Now().UTC()
	activeUntil := now.Add(s.cfg.ActiveWindow)

	adminCabs := make([]adminCabView, 0)
	unmappedByKey := map[string]adminUnmappedTagView{}
	for _, c := range cabs {
		if err := s.store.TouchCabActivity(r.Context(), c.ID, activeUntil); err != nil && !isRequestCanceled(r, err) {
			s.cfg.Logger.Warn("TouchCabActivity failed in admin overview", "arcade", arcade.Slug, "cab_id", c.ID, "err", err)
		}
		if c.GameType != "" {
			if tl, tlErr := s.store.GetCabTimeline(r.Context(), c.ID); tlErr == nil {
				for _, ann := range tl.Annotations {
					for _, rt := range ann.RawTags {
						normTag := gamedetect.NormalizeGameTag(rt)
						if normTag == "" {
							continue
						}
						matched := false
						for _, p := range profiles {
							if cfgTag := p.GameTags[c.GameType]; cfgTag != "" && gamedetect.TagsMatch(cfgTag, normTag) {
								matched = true
								break
							}
						}
						if matched {
							continue
						}
						key := c.GameType + "|" + normTag
						existing, ok := unmappedByKey[key]
						if !ok || ann.EndTime.After(existing.LastSeenAt) {
							unmappedByKey[key] = adminUnmappedTagView{
								GameType:   c.GameType,
								Tag:        normTag,
								LastSeenAt: ann.EndTime.UTC(),
								CabName:    c.Name,
							}
						}
					}
				}
			}
		}
		adminCabs = append(adminCabs, adminCabView{
			ID:                c.ID,
			Name:              c.Name,
			GameType:          c.GameType,
			OBSCaptureSource:  c.OBSCaptureSource,
			OBSSources:        c.OBSSources,
			AutoSaveDisabled:  c.AutoSaveDisabled,
			LowBitratePreview: c.LowBitratePreview,
			Online:            c.Online(now),
			OBSConnected:      c.OBSConnected,
			RecordingActive:   c.RecordingActive,
			SplitSupported:    c.SplitSupported,
			RecordingError:    c.RecordingError,
			DVRChunkCount:     c.DVRChunkCount,
			DVRRetentionHours: c.DVRRetentionHours,
			DVRSpanSec:        c.DVRSpanSec,
			OBSVersion:        c.OBSVersion,
			DaemonVersion:     c.DaemonVersion,
			LastSeenAt:        c.LastSeenAt,
			cabLimitsView:     toCabLimitsView(c, now),
			cabControlView:    toCabControlView(c),
		})
	}

	recentUnmapped := make([]adminUnmappedTagView, 0, len(unmappedByKey))
	for _, item := range unmappedByKey {
		recentUnmapped = append(recentUnmapped, item)
	}
	sort.Slice(recentUnmapped, func(i, j int) bool {
		return recentUnmapped[i].LastSeenAt.After(recentUnmapped[j].LastSeenAt)
	})

	isArcadeOwner := s.isArcadeOwner(r.Context(), arcade, u.GoogleSub)
	invites := []cloudstore.InviteCode{}
	if isArcadeOwner {
		loaded, err := s.store.ListInviteCodes(r.Context(), cloudstore.InviteArcadeCoAdmin, arcade.Slug)
		if err != nil {
			s.cfg.Logger.Warn("ListInviteCodes failed in admin overview", "arcade", arcade.Slug, "err", err)
		} else if loaded != nil {
			invites = loaded
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"arcade":                 s.toAdminArcadeView(arcade),
		"is_arcade_owner":        isArcadeOwner,
		"server_version":         s.cfg.ServerVersion,
		"desired_daemon_version": s.desiredDaemonVersion(),
		"public_url":             s.cfg.PublicBaseURL,
		"supported_games":        gamedetect.SupportedGames(),
		"players":                s.adminPlayers(r.Context(), arcade, profiles),
		"recent_unmapped_tags":   recentUnmapped,
		"coadmin_invites":        invites,
		"cabs":                   adminCabs,
	})
}

func (s *Server) handleAdminAddArcadeAdmin(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeOwner(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Only the arcade owner can manage arcade admins."})
		return
	}
	var req struct {
		UserSub string `json:"user_sub"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	targetSub := strings.TrimSpace(req.UserSub)
	if targetSub == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "user_sub is required."})
		return
	}
	if targetSub != strings.TrimSpace(arcade.OwnerSub) {
		if _, err := s.store.UpdateArcade(r.Context(), arcade.Slug, func(a *cloudstore.Arcade) error {
			a.AdminSubs = cloudstore.NormalizeIDs(append(a.AdminSubs, targetSub))
			return nil
		}); err != nil {
			s.cfg.Logger.Error("UpdateArcade failed adding admin", "arcade", arcade.Slug, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to add arcade admin."})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminRemoveArcadeAdmin(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeOwner(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Only the arcade owner can manage arcade admins."})
		return
	}
	targetSub := strings.TrimSpace(r.PathValue("userSub"))
	if targetSub == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "user_sub is required."})
		return
	}
	if targetSub == strings.TrimSpace(arcade.OwnerSub) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Cannot remove the arcade owner."})
		return
	}
	if _, err := s.store.UpdateArcade(r.Context(), arcade.Slug, func(a *cloudstore.Arcade) error {
		next := make([]string, 0, len(a.AdminSubs))
		for _, sub := range cloudstore.NormalizeIDs(a.AdminSubs) {
			if sub != targetSub {
				next = append(next, sub)
			}
		}
		a.AdminSubs = next
		return nil
	}); err != nil {
		s.cfg.Logger.Error("UpdateArcade failed removing admin", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to remove arcade admin."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminUpdateSettings(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return
	}

	var req struct {
		Name        string  `json:"name"`
		Timezone    string  `json:"timezone"`
		TitlePrefix *string `json:"title_prefix"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}

	var (
		newName   string
		newTZ     string
		newPrefix *string
	)
	if name := strings.TrimSpace(req.Name); name != "" {
		if len([]rune(name)) > 80 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Arcade name must be 80 characters or fewer."})
			return
		}
		newName = name
	}
	if tz := strings.TrimSpace(req.Timezone); tz != "" {
		if _, err := time.LoadLocation(tz); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("Invalid timezone %q.", tz)})
			return
		}
		newTZ = tz
	}
	if req.TitlePrefix != nil {
		prefix := strings.TrimSpace(*req.TitlePrefix)
		if prefix == "" {
			prefix = defaultTitlePrefix
		}
		if len([]rune(prefix)) > 60 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Title prefix must be 60 characters or fewer."})
			return
		}
		newPrefix = &prefix
	}

	updated, err := s.store.UpdateArcade(r.Context(), arcade.Slug, func(a *cloudstore.Arcade) error {
		if newName != "" {
			a.Name = newName
		}
		if newTZ != "" {
			a.Timezone = newTZ
		}
		if newPrefix != nil {
			a.TitlePrefix = *newPrefix
		}
		return nil
	})
	if err != nil {
		s.cfg.Logger.Error("UpdateArcade failed in update settings", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save arcade settings."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"arcade": s.toAdminArcadeView(updated),
	})
}

func (s *Server) handleAdminCreateCoAdminInvite(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeOwner(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Only the arcade owner can manage arcade admins."})
		return
	}
	var req struct {
		Label string `json:"label"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	label := strings.TrimSpace(req.Label)
	if len([]rune(label)) > 80 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invite label must be 80 characters or fewer."})
		return
	}
	inv, err := s.createUniqueInvite(r.Context(), cloudstore.InviteCode{
		Kind:         cloudstore.InviteArcadeCoAdmin,
		ArcadeSlug:   arcade.Slug,
		Label:        label,
		CreatedBySub: u.GoogleSub,
	})
	if err != nil {
		s.cfg.Logger.Error("CreateInviteCode failed for co-admin", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to create co-admin invite."})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"invite": inv})
}

func (s *Server) handleAdminDeleteCoAdminInvite(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeOwner(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Only the arcade owner can manage arcade admins."})
		return
	}
	code := strings.ToUpper(strings.TrimSpace(r.PathValue("code")))
	inv, err := s.store.GetInviteCode(r.Context(), code)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && (inv.Kind != cloudstore.InviteArcadeCoAdmin || !strings.EqualFold(inv.ArcadeSlug, arcade.Slug))) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Invite code not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetInviteCode failed on co-admin delete", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load invite code."})
		return
	}
	if err := s.store.DeleteInviteCode(r.Context(), code); err != nil {
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Invite code not found."})
			return
		}
		s.cfg.Logger.Error("DeleteInviteCode failed for co-admin", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to revoke co-admin invite."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminCreateCab(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return
	}

	var req struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		s.cfg.Logger.Warn("Invalid JSON in create cab", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	req.ID = strings.ToLower(strings.TrimSpace(req.ID))
	req.Name = strings.TrimSpace(req.Name)
	if !validCabIDRe.MatchString(req.ID) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Cab ID must be 2–49 lowercase letters, numbers, or hyphens (e.g. club-cab-1)."})
		return
	}
	if req.Name == "" {
		req.Name = req.ID
	}
	if _, err := s.store.GetCab(r.Context(), req.ID); err == nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "A cab with that ID already exists."})
		return
	} else if !errors.Is(err, cloudstore.ErrNotFound) {
		s.cfg.Logger.Error("GetCab failed on create check", "arcade", arcade.Slug, "cab_id", req.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to check cab ID."})
		return
	}

	rawToken, err := crypto.RandomToken(32)
	if err != nil {
		s.cfg.Logger.Error("Failed to generate cab token", "arcade", arcade.Slug, "cab_id", req.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to generate cab token."})
		return
	}

	cab := cloudstore.Cab{
		ID:              req.ID,
		ArcadeSlug:      arcade.Slug,
		Name:            req.Name,
		DaemonTokenHash: crypto.HashToken(rawToken),
	}
	if err := s.store.UpsertCab(r.Context(), cab); err != nil {
		s.cfg.Logger.Error("UpsertCab failed on create", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save cab."})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"cab":       cab,
		"cab_token": rawToken,
	})
}

func (s *Server) authorizeCabAdmin(w http.ResponseWriter, r *http.Request) (cloudstore.Arcade, cloudstore.Cab, bool) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return cloudstore.Arcade{}, cloudstore.Cab{}, false
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return arcade, cloudstore.Cab{}, false
	}
	cabID := r.PathValue("cabId")
	cab, err := s.store.GetCab(r.Context(), cabID)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && cab.ArcadeSlug != arcade.Slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
		return arcade, cloudstore.Cab{}, false
	}
	if err != nil {
		s.cfg.Logger.Error("GetCab failed during cab admin auth", "arcade", arcade.Slug, "cab_id", cabID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cab."})
		return arcade, cloudstore.Cab{}, false
	}
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return arcade, cab, false
	}
	return arcade, cab, true
}

func (s *Server) handleAdminUpdateCab(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeCabAdmin(w, r)
	if !ok {
		return
	}
	var req struct {
		Name              string  `json:"name"`
		GameType          *string `json:"game_type"`
		OBSCaptureSource  *string `json:"obs_capture_source"`
		AutoSaveDisabled  *bool   `json:"auto_save_disabled"`
		LowBitratePreview *bool   `json:"low_bitrate_preview"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		s.cfg.Logger.Warn("Invalid JSON in update cab", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	// Save only the submitted fields: cab may be stale by now, and writing it back whole could undo
	// a concurrent setting change or restore a rotated token.
	settings := cloudstore.CabSettings{
		AutoSaveDisabled:  req.AutoSaveDisabled,
		LowBitratePreview: req.LowBitratePreview,
	}
	if name := strings.TrimSpace(req.Name); name != "" {
		if len([]rune(name)) > 80 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Cab name must be 80 characters or fewer."})
			return
		}
		cab.Name = name
		settings.Name = &name
	}
	if req.GameType != nil {
		gt := strings.ToLower(strings.TrimSpace(*req.GameType))
		if !gamedetect.IsValidGameType(gt) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Unsupported game detection profile."})
			return
		}
		cab.GameType = gt
		settings.GameType = &gt
	}
	if req.OBSCaptureSource != nil {
		src := strings.TrimSpace(*req.OBSCaptureSource)
		if len([]rune(src)) > 128 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "OBS capture source name must be 128 characters or fewer."})
			return
		}
		cab.OBSCaptureSource = src
		settings.OBSCaptureSource = &src
	}
	if req.AutoSaveDisabled != nil {
		cab.AutoSaveDisabled = *req.AutoSaveDisabled
	}
	if req.LowBitratePreview != nil {
		cab.LowBitratePreview = *req.LowBitratePreview
	}
	err := s.store.UpdateCabSettings(r.Context(), cab.ID, settings)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("UpdateCabSettings failed", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update cab."})
		return
	}
	// The save already succeeded, so a failed re-read falls back to the loaded cab plus the edits.
	if stored, err := s.store.GetCab(r.Context(), cab.ID); err != nil {
		s.cfg.Logger.Warn("GetCab failed after update", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
	} else {
		cab = stored
	}
	writeJSON(w, http.StatusOK, map[string]any{"cab": cab})
}

func (s *Server) handleAdminTestCabDetection(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeCabAdmin(w, r)
	if !ok {
		return
	}
	u, _ := s.currentUser(r)
	now := time.Now().UTC()
	if !cab.Online(now) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Cab daemon is offline."})
		return
	}
	if !cab.OBSConnected {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "OBS is not connected on this cab."})
		return
	}
	if cab.GameType == "" || cab.OBSCaptureSource == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Select both a game profile and an OBS capture source first."})
		return
	}
	cmd := cloudstore.Command{
		ID:             uuid.NewString(),
		ArcadeSlug:     arcade.Slug,
		CabID:          cab.ID,
		Type:           "test_detection",
		RequestedBySub: u.GoogleSub,
		Status:         cloudstore.CommandPending,
		StatusDetail:   "Waiting for cab daemon to sample OBS source…",
		CreatedAt:      now,
		UpdatedAt:      now,
		ExpiresAt:      now.Add(45 * time.Second),
	}
	if err := s.store.CreateCommand(r.Context(), cmd); err != nil {
		s.cfg.Logger.Error("CreateCommand failed for test_detection", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to queue detection test."})
		return
	}
	if err := s.store.TouchCabActivity(r.Context(), cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil && !isRequestCanceled(r, err) {
		s.cfg.Logger.Warn("TouchCabActivity failed for test_detection", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"command": toCommandView(cmd)})
}

func (s *Server) handleAdminRestartCab(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeCabAdmin(w, r)
	if !ok {
		return
	}
	u, _ := s.currentUser(r)
	now := time.Now().UTC()
	if !cab.Online(now) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Cab daemon is offline."})
		return
	}
	pending, err := s.store.ListPendingCommandsByCab(r.Context(), cab.ID, now)
	if err != nil {
		s.cfg.Logger.Error("ListPendingCommandsByCab failed for restart", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to check pending commands."})
		return
	}
	for _, existing := range pending {
		if existing.Type == "restart" && existing.Status == cloudstore.CommandPending && (existing.ExpiresAt.IsZero() || !now.After(existing.ExpiresAt)) {
			s.cfg.Logger.Info("Reusing pending cab daemon restart",
				"arcade", arcade.Slug,
				"cab_id", cab.ID,
				"cmd_id", existing.ID,
				"requested_by_sub", u.GoogleSub,
			)
			if err := s.store.TouchCabActivity(r.Context(), cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil && !isRequestCanceled(r, err) {
				s.cfg.Logger.Warn("TouchCabActivity failed for restart", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
			}
			writeJSON(w, http.StatusAccepted, map[string]any{"command": toCommandView(existing)})
			return
		}
	}
	cmd := cloudstore.Command{
		ID:             uuid.NewString(),
		ArcadeSlug:     arcade.Slug,
		CabID:          cab.ID,
		Type:           "restart",
		RequestedBySub: u.GoogleSub,
		Status:         cloudstore.CommandPending,
		StatusDetail:   "Waiting for cab daemon to start restart…",
		CreatedAt:      now,
		UpdatedAt:      now,
		ExpiresAt:      now.Add(45 * time.Second),
	}
	if err := s.store.CreateCommand(r.Context(), cmd); err != nil {
		s.cfg.Logger.Error("CreateCommand failed for restart", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to queue cab restart."})
		return
	}
	s.cfg.Logger.Info("Queued cab daemon restart",
		"arcade", arcade.Slug,
		"cab_id", cab.ID,
		"cmd_id", cmd.ID,
		"requested_by_sub", u.GoogleSub,
	)
	if err := s.store.TouchCabActivity(r.Context(), cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil && !isRequestCanceled(r, err) {
		s.cfg.Logger.Warn("TouchCabActivity failed for restart", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"command": toCommandView(cmd)})
}

func (s *Server) handleAdminSetGameTag(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return
	}
	var req struct {
		UserSub  string `json:"user_sub"`
		GameType string `json:"game_type"`
		Tag      string `json:"tag"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	userSub := strings.TrimSpace(req.UserSub)
	gameType := strings.ToLower(strings.TrimSpace(req.GameType))
	if userSub == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "user_sub is required."})
		return
	}
	if gameType == "" || !gamedetect.IsValidGameType(gameType) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Unsupported game_type."})
		return
	}
	tag := gamedetect.NormalizeGameTag(req.Tag)
	if len([]rune(tag)) > 32 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Game tag must be 32 characters or fewer."})
		return
	}
	if err := s.store.SetArcadeProfileGameTag(r.Context(), arcade.Slug, userSub, gameType, tag); err != nil {
		s.cfg.Logger.Error("SetArcadeProfileGameTag failed", "arcade", arcade.Slug, "user_sub", userSub, "game_type", gameType, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save game tag mapping."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tag": tag})
}

// authorizePlayerAdmin loads the arcade and the player named in the path. Admins have full access
// already, so their entries cannot be changed until they stop being admins.
func (s *Server) authorizePlayerAdmin(w http.ResponseWriter, r *http.Request) (cloudstore.Arcade, string, bool) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return arcade, "", false
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return arcade, "", false
	}
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return arcade, "", false
	}
	sub := strings.TrimSpace(r.PathValue("userSub"))
	if s.isArcadeAdmin(r.Context(), arcade, sub) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Remove their admin role first."})
		return arcade, "", false
	}
	return arcade, sub, true
}

var errPlayerNotApproved = errors.New("player is not approved")

func (s *Server) handleAdminUpdatePlayer(w http.ResponseWriter, r *http.Request) {
	arcade, sub, ok := s.authorizePlayerAdmin(w, r)
	if !ok {
		return
	}
	var req struct {
		Status   cloudstore.AccessStatus `json:"status"`
		AutoSave *bool                   `json:"auto_save"`
		LiveView *bool                   `json:"live_view"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	if req.Status != "" && req.Status != cloudstore.AccessApproved && req.Status != cloudstore.AccessBlocked {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Status must be approved or blocked."})
		return
	}
	_, err := s.store.UpdateArcadeProfileAccess(r.Context(), arcade.Slug, sub, func(a *cloudstore.PlayerAccess) error {
		if req.Status != "" && req.Status != a.Status {
			a.Status = req.Status
			// New players can save their own songs but cannot watch the cabs.
			a.AutoSave, a.LiveView = req.Status == cloudstore.AccessApproved, false
		}
		if a.Status != cloudstore.AccessApproved && (req.AutoSave != nil || req.LiveView != nil) {
			return errPlayerNotApproved
		}
		if req.AutoSave != nil {
			a.AutoSave = *req.AutoSave
		}
		if req.LiveView != nil {
			a.LiveView = *req.LiveView
		}
		return nil
	})
	switch {
	case errors.Is(err, cloudstore.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Player not found."})
		return
	case errors.Is(err, errPlayerNotApproved):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Approve this player first."})
		return
	case err != nil:
		s.cfg.Logger.Error("UpdateArcadeProfileAccess failed", "arcade", arcade.Slug, "user_sub", sub, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update player."})
		return
	}
	p, err := s.store.GetArcadeProfile(r.Context(), arcade.Slug, sub)
	if err != nil {
		s.cfg.Logger.Error("GetArcadeProfile failed after player update", "arcade", arcade.Slug, "user_sub", sub, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load player."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"player": toAdminPlayerView(p, "player")})
}

// handleAdminRemovePlayer takes away a player's access and linked game tags. They keep their name
// and clips, and may ask to join again.
func (s *Server) handleAdminRemovePlayer(w http.ResponseWriter, r *http.Request) {
	arcade, sub, ok := s.authorizePlayerAdmin(w, r)
	if !ok {
		return
	}
	_, err := s.store.UpdateArcadeProfileAccess(r.Context(), arcade.Slug, sub, func(a *cloudstore.PlayerAccess) error {
		*a = cloudstore.PlayerAccess{}
		return nil
	})
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Player not found."})
		return
	}
	var p cloudstore.ArcadeProfile
	if err == nil {
		p, err = s.store.GetArcadeProfile(r.Context(), arcade.Slug, sub)
	}
	for gameType := range p.GameTags {
		if err == nil {
			err = s.store.SetArcadeProfileGameTag(r.Context(), arcade.Slug, sub, gameType, "")
		}
	}
	if err != nil {
		s.cfg.Logger.Error("Removing player failed", "arcade", arcade.Slug, "user_sub", sub, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to remove player."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminRotateToken(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeCabAdmin(w, r)
	if !ok {
		return
	}
	rawToken, err := crypto.RandomToken(32)
	if err != nil {
		s.cfg.Logger.Error("Failed to generate rotated cab token", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to generate token."})
		return
	}
	err = s.store.SetCabTokenHash(r.Context(), cab.ID, crypto.HashToken(rawToken))
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("SetCabTokenHash failed on rotate token", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to rotate token."})
		return
	}
	s.tunnels.Disconnect(cab.ID)
	writeJSON(w, http.StatusOK, map[string]any{"cab_token": rawToken})
}

func (s *Server) handleAdminDeleteCab(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return
	}
	cabID := r.PathValue("cabId")
	cab, err := s.store.GetCab(r.Context(), cabID)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && cab.ArcadeSlug != arcade.Slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetCab failed on delete", "arcade", arcade.Slug, "cab_id", cabID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cab."})
		return
	}
	if err := s.store.DeleteCab(r.Context(), cabID); err != nil {
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
			return
		}
		s.cfg.Logger.Error("DeleteCab failed", "arcade", arcade.Slug, "cab_id", cabID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to delete cab."})
		return
	}
	s.tunnels.Disconnect(cabID)
	s.cfg.Logger.Info("Deleted cab", "arcade", arcade.Slug, "cab_id", cabID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Outbound Cab Daemon APIs ---

func (s *Server) authenticateDaemon(w http.ResponseWriter, r *http.Request) (cloudstore.Cab, bool) {
	fail := func() (cloudstore.Cab, bool) {
		if !s.badDaemonTokenLimiter.allow(requestClientIP(r)) {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many failed authentication attempts."})
			return cloudstore.Cab{}, false
		}
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token."})
		return cloudstore.Cab{}, false
	}
	hdr := r.Header.Get("Authorization")
	token, ok := strings.CutPrefix(hdr, "Bearer ")
	if !ok || strings.TrimSpace(token) == "" {
		s.cfg.Logger.Warn("Daemon request missing Bearer token", "path", r.URL.Path)
		return fail()
	}
	cab, err := s.store.GetCabByTokenHash(r.Context(), crypto.HashToken(strings.TrimSpace(token)))
	if err != nil {
		if !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetCabByTokenHash failed", "path", r.URL.Path, "err", err)
		} else {
			s.cfg.Logger.Warn("Daemon authentication failed: unknown cab token", "path", r.URL.Path)
		}
		return fail()
	}
	return cab, true
}

func (s *Server) handleDaemonHeartbeat(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(w, r)
	if !ok {
		return
	}

	var hb cloudstore.CabHeartbeat
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&hb); err != nil && !errors.Is(err, io.EOF) {
		s.cfg.Logger.Warn("Failed to decode daemon heartbeat body", "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	now := time.Now().UTC()
	hb.SeenAt = now
	if err := s.store.UpdateCabHeartbeat(r.Context(), cab.ID, hb); err != nil {
		s.cfg.Logger.Warn("UpdateCabHeartbeat failed", "cab_id", cab.ID, "err", err)
	}
	if n, err := s.store.RequeueStaleExtractingClips(r.Context(), cab.ID, now.Add(-staleUploadRetryAfter), now); err != nil {
		s.cfg.Logger.Warn("RequeueStaleExtractingClips failed", "cab_id", cab.ID, "err", err)
	} else if n > 0 {
		s.cfg.Logger.Info("Re-queued stale extracting clips", "cab_id", cab.ID, "count", n)
	}

	pendingCmds, err := s.store.ListPendingCommandsByCab(r.Context(), cab.ID, now)
	if err != nil {
		s.cfg.Logger.Warn("ListPendingCommandsByCab failed", "cab_id", cab.ID, "err", err)
		pendingCmds = nil
	}
	if pendingCmds == nil {
		pendingCmds = []cloudstore.Command{}
	}
	pendingClips, err := s.store.ListPendingClipsByCab(r.Context(), cab.ID, 5)
	if err != nil {
		s.cfg.Logger.Warn("ListPendingClipsByCab failed", "cab_id", cab.ID, "err", err)
		pendingClips = nil
	}
	if pendingClips == nil {
		pendingClips = []cloudstore.Clip{}
	}
	pendingJobs, err := s.store.ListPendingJobsByCab(r.Context(), cab.ID, 5)
	if err != nil {
		s.cfg.Logger.Warn("ListPendingJobsByCab failed", "cab_id", cab.ID, "err", err)
		pendingJobs = nil
	}
	if pendingJobs == nil {
		pendingJobs = []cloudstore.Job{}
	}

	nextPoll := s.cfg.IdlePollSec
	if now.Before(cab.ActiveUntil) || len(pendingCmds) > 0 || len(pendingClips) > 0 || len(pendingJobs) > 0 {
		nextPoll = s.cfg.ActivePollSec
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"cab_id":              cab.ID,
		"cab_name":            cab.Name,
		"game_type":           cab.GameType,
		"obs_capture_source":  cab.OBSCaptureSource,
		"tunnel_enabled":      true, // kept for backwards compatibility with pre-0.6.21 daemons
		"low_bitrate_preview": cab.LowBitratePreview,
		// Zero or null until an admin saves a value.
		"live_retention_hours": cab.LiveRetentionHours,
		"split_minutes":        cab.SplitMinutes,
		"keep_recording":       cab.KeepRecording,
		"delete_clip_ids":      s.takeClipDeletes(cab.ID),
		"next_poll_sec":        nextPoll,
		"has_viewers":          now.Before(cab.ActiveUntil),
		"server_version":       s.cfg.ServerVersion,
		"desired_version":      s.desiredDaemonVersionForCab(cab.ID, hb.DaemonVersion),
		"release_repo":         s.cfg.ReleaseRepo,
		"pending_commands":     pendingCmds,
		"pending_clips":        pendingClips,
		"pending_jobs":         pendingJobs,
	})
}

type daemonChunkInput struct {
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

func (s *Server) handleDaemonUploadDVRTimeline(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(w, r)
	if !ok {
		return
	}
	var req struct {
		Chunks                   []daemonChunkInput             `json:"chunks"`
		HLSGenerations           []cloudstore.HLSGeneration     `json:"hls_generations,omitempty"`
		HLSMediaSequence         int64                          `json:"hls_media_sequence,omitempty"`
		HLSDiscontinuitySequence int64                          `json:"hls_discontinuity_sequence,omitempty"`
		HLSPlaylistEpoch         int64                          `json:"hls_playlist_epoch,omitempty"`
		Annotations              []cloudstore.DVRAnnotation     `json:"annotations,omitempty"`
		Songs                    []cloudstore.DVRSongAnnotation `json:"songs,omitempty"`
	}
	var bodyReader io.Reader = io.LimitReader(r.Body, 4<<20)
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Content-Encoding")), "gzip") {
		gz, err := gzip.NewReader(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid gzip body."})
			return
		}
		defer gz.Close()
		bodyReader = io.LimitReader(gz, 8<<20)
	}
	if err := json.NewDecoder(bodyReader).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	chunks := make([]cloudstore.DVRChunkMeta, 0, len(req.Chunks))
	for _, in := range req.Chunks {
		id := strings.TrimSpace(in.ID)
		if !isValidSegmentID(id) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid chunk ID in timeline."})
			return
		}
		spriteFile := strings.TrimSpace(in.SpriteFile)
		if !isValidSpriteFilename(spriteFile) {
			s.cfg.Logger.Warn("Rejected invalid sprite filename from daemon", "cab_id", cab.ID, "arcade", cab.ArcadeSlug)
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid sprite_file name."})
			return
		}
		spriteRev := strings.TrimSpace(in.SpriteRev)
		if len(spriteRev) > 32 {
			spriteRev = spriteRev[:32]
		}
		waveformPeaks := strings.TrimSpace(in.WaveformPeaks)
		waveformIntervalMs := in.WaveformIntervalMs
		if len(waveformPeaks) > 8192 {
			waveformPeaks = ""
			waveformIntervalMs = 0
		} else if waveformPeaks != "" && waveformIntervalMs <= 0 {
			waveformIntervalMs = 500
		}
		chunks = append(chunks, cloudstore.DVRChunkMeta{
			ID:                 id,
			Filename:           in.Filename,
			StartTime:          in.StartTime.UTC(),
			EndTime:            in.EndTime.UTC(),
			DurationSec:        in.DurationSec,
			SizeBytes:          in.SizeBytes,
			SpriteFile:         spriteFile,
			SpriteRev:          spriteRev,
			Live:               in.Live,
			SpriteCols:         in.SpriteCols,
			SpriteRows:         in.SpriteRows,
			SpriteTileW:        in.SpriteTileW,
			SpriteTileH:        in.SpriteTileH,
			SpriteIntervalSec:  in.SpriteIntervalSec,
			SpriteFrames:       in.SpriteFrames,
			WaveformPeaks:      waveformPeaks,
			WaveformIntervalMs: waveformIntervalMs,
		})
	}
	hlsMediaSeq := max(req.HLSMediaSequence, 0)
	hlsDiscSeq := max(req.HLSDiscontinuitySequence, 0)
	hlsPlaylistEpoch := max(req.HLSPlaylistEpoch, 0)
	var hlsGens []cloudstore.HLSGeneration
	if len(req.HLSGenerations) > 0 {
		for _, g := range req.HLSGenerations {
			id := strings.TrimSpace(g.ID)
			if !isValidSegmentID(id) || g.FirstSeq < 0 || len(g.DurationsMs) == 0 {
				continue
			}
			durs := make([]int, len(g.DurationsMs))
			for i, ms := range g.DurationsMs {
				if ms <= 0 || ms > 120_000 {
					ms = 4000
				}
				durs[i] = ms
			}
			hlsGens = append(hlsGens, cloudstore.HLSGeneration{
				ID:          id,
				StartTime:   g.StartTime.UTC(),
				FirstSeq:    g.FirstSeq,
				DurationsMs: durs,
			})
		}
		var droppedSegs, droppedDiscs int64
		hlsGens, droppedSegs, droppedDiscs = capHLSGenerations(hlsGens, maxTimelineHLSSegments)
		hlsMediaSeq += droppedSegs
		hlsDiscSeq += droppedDiscs
	}
	var annotations []cloudstore.DVRAnnotation
	if len(req.Annotations) > 0 {
		rawAnns := req.Annotations
		if len(rawAnns) > 500 {
			rawAnns = rawAnns[len(rawAnns)-500:]
		}
		for _, a := range rawAnns {
			if a.StartTime.IsZero() || a.EndTime.IsZero() || (len(a.RawTags) == 0 && !a.BasicMode) {
				continue
			}
			tags := make([]string, 0, min(4, len(a.RawTags)))
			for _, rt := range a.RawTags {
				if len(tags) >= 4 {
					break
				}
				if norm := gamedetect.NormalizeGameTag(rt); norm != "" && len([]rune(norm)) <= 32 {
					tags = append(tags, norm)
				}
			}
			if a.BasicMode {
				tags = nil
			} else if len(tags) == 0 {
				continue
			}
			start := a.StartTime.UTC()
			end := a.EndTime.UTC()
			if end.Before(start) {
				end = start
			}
			side := a.Side
			if a.BasicMode || (side != 1 && side != 2) {
				side = 0
			}
			annotations = append(annotations, cloudstore.DVRAnnotation{
				StartTime: start,
				EndTime:   end,
				Side:      side,
				RawTags:   tags,
				BasicMode: a.BasicMode,
			})
		}
	}
	var songs []cloudstore.DVRSongAnnotation
	if len(req.Songs) > 0 {
		rawSongs := req.Songs
		if len(rawSongs) > 500 {
			rawSongs = rawSongs[len(rawSongs)-500:]
		}
		for _, sng := range rawSongs {
			if sng.StartTime.IsZero() || sng.EndTime.IsZero() {
				continue
			}
			title := strings.TrimSpace(sng.Title)
			if r := []rune(title); len(r) > 120 {
				title = string(r[:120])
			}
			players := make([]cloudstore.DVRSongPlayer, 0, min(2, len(sng.Players)))
			for _, sp := range sng.Players {
				if len(players) >= 2 {
					break
				}
				normTag := gamedetect.NormalizeGameTag(sp.RawTag)
				if len([]rune(normTag)) > 32 {
					normTag = ""
				}
				chart := strings.ToUpper(strings.TrimSpace(sp.Chart))
				if len([]rune(chart)) > 16 {
					chart = ""
				}
				score := sp.Score
				if score < 0 || score > 1_000_000 {
					score = 0
				}
				result := sp.Result
				if result != cloudstore.PlayerPassed && result != cloudstore.PlayerFailed {
					result = ""
				}
				plate := sp.Plate
				if !gamedetect.IsPlate(plate) {
					plate = ""
				}
				side := sp.Side
				if side != 1 && side != 2 {
					side = 0
				}
				if normTag == "" && chart == "" && score == 0 {
					continue
				}
				players = append(players, cloudstore.DVRSongPlayer{
					RawTag: normTag,
					Side:   side,
					Chart:  chart,
					Score:  score,
					Result: result,
					Plate:  plate,
				})
			}
			outcome := sng.Outcome
			if outcome != cloudstore.SongOutcomeFailed && outcome != cloudstore.SongOutcomeEndedEarly {
				outcome = cloudstore.SongOutcomeFinished
			}
			if title == "" && len(players) == 0 && outcome == cloudstore.SongOutcomeFinished {
				continue
			}
			start := sng.StartTime.UTC()
			end := sng.EndTime.UTC()
			if end.Before(start) {
				end = start
			}
			resultAt := sng.ResultAt.UTC()
			if resultAt.Before(start) || resultAt.After(end) {
				resultAt = time.Time{}
			}
			songs = append(songs, cloudstore.DVRSongAnnotation{
				StartTime: start,
				EndTime:   end,
				ResultAt:  resultAt,
				TailSec:   min(max(sng.TailSec, 0), end.Sub(start).Seconds()),
				Outcome:   outcome,
				Title:     title,
				Players:   players,
			})
		}
	}
	tl := cloudstore.CabTimeline{
		CabID:                    cab.ID,
		ArcadeSlug:               cab.ArcadeSlug,
		Chunks:                   chunks,
		HLSGenerations:           hlsGens,
		HLSMediaSequence:         hlsMediaSeq,
		HLSDiscontinuitySequence: hlsDiscSeq,
		HLSPlaylistEpoch:         hlsPlaylistEpoch,
		Annotations:              annotations,
		Songs:                    songs,
		UpdatedAt:                time.Now().UTC(),
	}
	if err := s.store.UpsertCabTimeline(r.Context(), tl); err != nil {
		if isRequestCanceled(r, err) {
			return
		}
		s.cfg.Logger.Error("UpsertCabTimeline failed", "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save DVR timeline."})
		return
	}
	s.invalidateCabTimelineCache(cab.ID)
	s.processAutoSaveSongs(r.Context(), cab, tl, tl.UpdatedAt)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(chunks)})
}

// capHLSGenerations keeps the newest maxSegs segments across gens, returning the trimmed slice
// plus how many segments and inter-generation discontinuities were dropped from the front.
func capHLSGenerations(gens []cloudstore.HLSGeneration, maxSegs int) ([]cloudstore.HLSGeneration, int64, int64) {
	if maxSegs <= 0 || len(gens) == 0 {
		return gens, 0, 0
	}
	totalSegs := 0
	for _, g := range gens {
		totalSegs += len(g.DurationsMs)
	}
	if totalSegs <= maxSegs {
		return gens, 0, 0
	}
	toDrop := totalSegs - maxSegs
	var droppedSegs, droppedDiscs int64
	i := 0
	for i < len(gens) && toDrop > 0 {
		g := gens[i]
		if len(g.DurationsMs) <= toDrop {
			toDrop -= len(g.DurationsMs)
			droppedSegs += int64(len(g.DurationsMs))
			droppedDiscs++
			i++
			continue
		}
		var droppedMs int64
		for _, ms := range g.DurationsMs[:toDrop] {
			droppedMs += int64(ms)
		}
		g.FirstSeq += toDrop
		g.DurationsMs = g.DurationsMs[toDrop:]
		if !g.StartTime.IsZero() && droppedMs > 0 {
			g.StartTime = g.StartTime.Add(time.Duration(droppedMs) * time.Millisecond).UTC()
		}
		gens[i] = g
		droppedSegs += int64(toDrop)
		toDrop = 0
	}
	return gens[i:], droppedSegs, droppedDiscs
}

func (s *Server) handleDaemonCommandResult(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(w, r)
	if !ok {
		return
	}
	cmdID := r.PathValue("cmdId")
	cmd, err := s.store.GetCommand(r.Context(), cmdID)
	if err != nil || cmd.CabID != cab.ID {
		if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetCommand failed during daemon command result", "cab_id", cab.ID, "cmd_id", cmdID, "err", err)
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Command not found."})
		return
	}
	var req struct {
		Status       cloudstore.CommandStatus `json:"status"`
		StatusDetail string                   `json:"status_detail"`
		ErrorMessage string                   `json:"error_message"`
		ResultJSON   string                   `json:"result_json"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 512<<10)).Decode(&req); err != nil {
		s.cfg.Logger.Warn("Invalid JSON in daemon command result", "cab_id", cab.ID, "cmd_id", cmd.ID, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	cmd.Status = req.Status
	detail := strings.TrimSpace(req.StatusDetail)
	if detail == "" {
		switch req.Status {
		case cloudstore.CommandRunning:
			detail = "Running command…"
		case cloudstore.CommandDone:
			switch cmd.Type {
			case "test_detection":
				detail = "Detection test completed."
			case configureOBSCommandType:
				detail = "OBS settings changed."
			case "restart":
				detail = "Restart started; the cab daemon should reconnect shortly."
			default:
				detail = "Live chunk flushed to timeline."
			}
		case cloudstore.CommandFailed:
			detail = req.ErrorMessage
		}
	}
	cmd.StatusDetail = detail
	cmd.ErrorMessage = req.ErrorMessage
	if len(req.ResultJSON) <= 500<<10 {
		if cmd.Type == "test_detection" {
			cmd.ResultJSON = sanitizeTestDetectionResultJSON(req.ResultJSON)
		} else {
			cmd.ResultJSON = req.ResultJSON
		}
	}
	if cmd.Status == cloudstore.CommandFailed {
		s.cfg.Logger.Warn("Cab command reported failed", "cab_id", cab.ID, "cmd_id", cmd.ID, "error_message", cmd.ErrorMessage)
	}
	if err := s.store.UpdateCommand(r.Context(), cmd); err != nil {
		s.cfg.Logger.Error("UpdateCommand failed during daemon command result", "cab_id", cab.ID, "cmd_id", cmd.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update command."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func isSafeImageDataURL(s string) bool {
	if s == "" {
		return true
	}
	return strings.HasPrefix(s, "data:image/jpeg;base64,") || strings.HasPrefix(s, "data:image/png;base64,")
}

func sanitizeTestDetectionResultJSON(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return ""
	}
	if v, ok := obj["frame_data_url"].(string); ok && !isSafeImageDataURL(v) {
		obj["frame_data_url"] = ""
	}
	if regs, ok := obj["regions"].([]any); ok {
		for _, item := range regs {
			if reg, ok := item.(map[string]any); ok {
				if v, ok := reg["image_data_url"].(string); ok && !isSafeImageDataURL(v) {
					reg["image_data_url"] = ""
				}
			}
		}
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return ""
	}
	return string(out)
}

func (s *Server) handleDaemonClaimClip(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(w, r)
	if !ok {
		return
	}
	clipID := r.PathValue("clipId")
	clip, err := s.store.GetClip(r.Context(), clipID)
	if err != nil || clip.CabID != cab.ID {
		if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetClip failed during daemon claim", "cab_id", cab.ID, "clip_id", clipID, "err", err)
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Clip not found."})
		return
	}
	if clip.Status != cloudstore.ClipStatusQueued {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "Clip is not queued."})
		return
	}
	clip.Status = cloudstore.ClipStatusExtracting
	clip.StatusDetail = "Claimed by cab daemon · preparing extraction…"
	if err := s.store.UpdateClip(r.Context(), clip); err != nil {
		s.cfg.Logger.Error("UpdateClip failed during daemon claim", "cab_id", cab.ID, "clip_id", clip.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to claim clip."})
		return
	}
	resp := map[string]any{
		"clip_id":    clip.ID,
		"start_time": clip.StartTime,
		"end_time":   clip.EndTime,
		"title":      clip.Title,
	}
	tl, err := s.getCabTimelineCached(r.Context(), cab.ID)
	if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
		s.cfg.Logger.Warn("Reading the timeline for a clip thumbnail failed", "cab_id", cab.ID, "clip_id", clip.ID, "err", err)
	}
	if at := lastResultTime(tl.Songs, clip.StartTime, clip.EndTime); !at.IsZero() {
		resp["thumbnail_at"] = at
	}
	writeJSON(w, http.StatusOK, resp)
}

// lastResultTime returns when the last results shown between start and end are on screen, or
// zero if there are none.
func lastResultTime(songs []cloudstore.DVRSongAnnotation, start, end time.Time) time.Time {
	var last time.Time
	for _, song := range songs {
		if at := song.ResultTime(); !at.Before(start) && at.Before(end) && at.After(last) {
			last = at
		}
	}
	return last
}

func (s *Server) handleDaemonClipProgress(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(w, r)
	if !ok {
		return
	}
	clipID := r.PathValue("clipId")
	clip, err := s.store.GetClip(r.Context(), clipID)
	if err != nil || clip.CabID != cab.ID {
		if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetClip failed during daemon progress", "cab_id", cab.ID, "clip_id", clipID, "err", err)
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Clip not found."})
		return
	}

	var req struct {
		Status        cloudstore.ClipStatus `json:"status"`
		StatusDetail  string                `json:"status_detail"`
		BytesUploaded int64                 `json:"bytes_uploaded"`
		SizeBytes     int64                 `json:"size_bytes"`
		DurationSec   float64               `json:"duration_sec"`
		ErrorMessage  string                `json:"error_message"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}

	if req.Status == cloudstore.ClipStatusQueued {
		if clip.Status == cloudstore.ClipStatusReady || clip.Status == cloudstore.ClipStatusFailed {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "Cannot requeue a completed or failed clip."})
			return
		}
		if clip.Status == cloudstore.ClipStatusExtracting || clip.Status == cloudstore.ClipStatusUploading {
			clip.BytesUploaded = 0
			clip.ErrorMessage = ""
		}
	}
	if req.Status != "" {
		clip.Status = req.Status
	}
	if req.StatusDetail != "" {
		clip.StatusDetail = req.StatusDetail
	}
	if req.BytesUploaded > 0 {
		clip.BytesUploaded = req.BytesUploaded
	}
	if req.SizeBytes > 0 {
		clip.SizeBytes = req.SizeBytes
	}
	if req.DurationSec > 0 {
		clip.DurationSec = req.DurationSec
	}
	if req.ErrorMessage != "" {
		clip.ErrorMessage = req.ErrorMessage
	}
	if clip.Status == cloudstore.ClipStatusReady && clip.ExpiresAt.IsZero() {
		clip.ExpiresAt = time.Now().UTC().Add(cab.ClipRetention())
	}
	if clip.Status == cloudstore.ClipStatusFailed {
		s.cfg.Logger.Warn("Clip extraction reported failed by cab daemon", "cab_id", cab.ID, "clip_id", clip.ID, "error_message", clip.ErrorMessage)
	}
	if err := s.store.UpdateClip(r.Context(), clip); err != nil {
		s.cfg.Logger.Error("UpdateClip failed during daemon progress", "cab_id", cab.ID, "clip_id", clip.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update clip."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDaemonClaimJob(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(w, r)
	if !ok {
		return
	}

	jobID := r.PathValue("jobId")
	job, err := s.store.GetJob(r.Context(), jobID)
	if err != nil || job.CabID != cab.ID {
		if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetJob failed during daemon claim", "cab_id", cab.ID, "job_id", jobID, "err", err)
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Job not found."})
		return
	}
	if job.Status != cloudstore.JobStatusQueued {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "Job is not queued."})
		return
	}
	if !s.oauthConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Google OAuth is not configured on this server yet."})
		return
	}

	accessToken, err := s.google.ValidArcadeYouTubeAccessToken(r.Context(), s.store, job.ArcadeSlug, job.UserSub)
	if err != nil {
		s.cfg.Logger.Warn("Failed to mint YouTube access token for daemon claim", "arcade", cab.ArcadeSlug, "cab_id", cab.ID, "job_id", job.ID, "err", err)
		job.Status = cloudstore.JobStatusFailed
		if errors.Is(err, auth.ErrReauthRequired) || errors.Is(err, cloudstore.ErrNotFound) {
			job.ErrorCode = "youtube_not_connected"
			job.ErrorMessage = "Your YouTube authorization for this arcade expired or was revoked. Reconnect YouTube and tap Retry."
		} else {
			job.ErrorCode = "auth_error"
			job.ErrorMessage = "Could not refresh Google access token: " + err.Error()
		}
		if updErr := s.store.UpdateJob(r.Context(), job); updErr != nil {
			s.cfg.Logger.Error("UpdateJob failed after token error", "cab_id", cab.ID, "job_id", job.ID, "err", updErr)
		}
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": job.ErrorMessage})
		return
	}

	job.Status = cloudstore.JobStatusUploading
	job.StatusDetail = "Claimed by cab daemon · uploading to YouTube…"
	if err := s.store.UpdateJob(r.Context(), job); err != nil {
		s.cfg.Logger.Error("UpdateJob failed during daemon claim", "cab_id", cab.ID, "job_id", job.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to claim job."})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"job_id":       job.ID,
		"clip_id":      job.ClipID,
		"title":        job.Title,
		"access_token": accessToken,
	})
}

func (s *Server) handleDaemonJobProgress(w http.ResponseWriter, r *http.Request) {
	s.updateDaemonJob(w, r, "")
}

func (s *Server) handleDaemonJobComplete(w http.ResponseWriter, r *http.Request) {
	s.updateDaemonJob(w, r, cloudstore.JobStatusDone)
}

func (s *Server) handleDaemonJobFail(w http.ResponseWriter, r *http.Request) {
	s.updateDaemonJob(w, r, cloudstore.JobStatusFailed)
}

func (s *Server) updateDaemonJob(w http.ResponseWriter, r *http.Request, forcedStatus cloudstore.JobStatus) {
	cab, ok := s.authenticateDaemon(w, r)
	if !ok {
		return
	}
	jobID := r.PathValue("jobId")
	job, err := s.store.GetJob(r.Context(), jobID)
	if err != nil || job.CabID != cab.ID {
		if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetJob failed during daemon update", "cab_id", cab.ID, "job_id", jobID, "err", err)
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Job not found."})
		return
	}

	var req struct {
		Status         cloudstore.JobStatus `json:"status"`
		StatusDetail   string               `json:"status_detail"`
		BytesUploaded  int64                `json:"bytes_uploaded"`
		BytesTotal     int64                `json:"bytes_total"`
		DurationSec    float64              `json:"duration_sec"`
		YouTubeVideoID string               `json:"youtube_video_id"`
		ErrorCode      string               `json:"error_code"`
		ErrorMessage   string               `json:"error_message"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		s.cfg.Logger.Warn("Invalid JSON in daemon job update", "cab_id", cab.ID, "job_id", job.ID, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}

	if forcedStatus != "" {
		job.Status = forcedStatus
	} else if req.Status != "" {
		job.Status = req.Status
	}
	if req.StatusDetail != "" || forcedStatus == "" {
		job.StatusDetail = req.StatusDetail
	}
	if req.BytesUploaded > 0 || forcedStatus == "" {
		job.BytesUploaded = req.BytesUploaded
	}
	if req.BytesTotal > 0 {
		job.BytesTotal = req.BytesTotal
	}
	if req.DurationSec > 0 {
		job.DurationSec = req.DurationSec
	}
	if req.YouTubeVideoID != "" {
		job.YouTubeVideoID = req.YouTubeVideoID
	}
	if req.ErrorCode != "" || forcedStatus == "" {
		job.ErrorCode = req.ErrorCode
	}
	if req.ErrorMessage != "" || forcedStatus == "" {
		job.ErrorMessage = req.ErrorMessage
	}

	if job.Status == cloudstore.JobStatusFailed {
		s.cfg.Logger.Warn("Upload job reported failed by cab daemon", "cab_id", cab.ID, "job_id", job.ID, "error_code", job.ErrorCode, "error_message", job.ErrorMessage)
	}

	if err := s.store.UpdateJob(r.Context(), job); err != nil {
		s.cfg.Logger.Error("UpdateJob failed during daemon update", "cab_id", cab.ID, "job_id", job.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update job."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
