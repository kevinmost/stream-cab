package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kevinmost/stream-cab/internal/auth"
	"github.com/kevinmost/stream-cab/internal/cloudserver"
	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
	"github.com/kevinmost/stream-cab/internal/demo"
	"github.com/kevinmost/stream-cab/internal/logging"
)

var version = "dev"

func main() {
	logLevel := logging.ParseLevel(os.Getenv("LOG_LEVEL"))
	logger := logging.NewCloudLogger(os.Stdout, logLevel)

	listenAddr := strings.TrimSpace(os.Getenv("LISTEN_ADDR"))
	port := envOr("PORT", "8080")
	publicBaseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("PUBLIC_BASE_URL")), "/")
	if publicBaseURL == "" {
		publicBaseURL = "http://localhost:" + port
	}
	googleClientID := strings.TrimSpace(os.Getenv("GOOGLE_CLIENT_ID"))
	googleClientSecret := strings.TrimSpace(os.Getenv("GOOGLE_CLIENT_SECRET"))
	if googleClientID == "" || googleClientSecret == "" {
		logger.Warn("Google OAuth credentials not configured yet; starting in setup-pending mode")
	}

	dataDir := envOr("DATA_DIR", "./data-server")
	diag, err := cloudserver.OpenDiagnostics(cloudserver.DiagnosticsConfig{
		Dir:      filepath.Join(dataDir, "logs"),
		MaxBytes: envInt64("LOG_STORE_MAX_BYTES", cloudserver.DefaultLogStoreMaxBytes),
		Version:  version,
		Logger:   logger,
	})
	if err != nil {
		logger.Error("Failed to open the diagnostic log; running without it", "err", err)
	}
	defer diag.Close()
	logger = slog.New(diag.Handler(logger.Handler()))

	encKeyHex := strings.TrimSpace(os.Getenv("ENCRYPTION_KEY_HEX"))
	key, err := crypto.LoadOrCreateKey(encKeyHex, filepath.Join(dataDir, "secret.key"))
	if err != nil {
		logger.Error("Failed to initialize token encryption key", "err", err)
		os.Exit(1)
	}
	box, err := crypto.NewBox(key)
	if err != nil {
		logger.Error("Failed to initialize AES-GCM cipher", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	backend := strings.ToLower(strings.TrimSpace(os.Getenv("STORE_BACKEND")))
	gcpProject := strings.TrimSpace(os.Getenv("GCP_PROJECT_ID"))
	if backend == "" {
		if gcpProject != "" {
			backend = "firestore"
		} else {
			backend = "sqlite"
		}
	}

	var st cloudstore.Store
	switch backend {
	case "firestore":
		if gcpProject == "" {
			logger.Error("GCP_PROJECT_ID is required when STORE_BACKEND=firestore")
			os.Exit(1)
		}
		fsDB := strings.TrimSpace(os.Getenv("FIRESTORE_DATABASE_ID"))
		st, err = cloudstore.OpenFirestore(ctx, gcpProject, fsDB, box)
		if err != nil {
			logger.Error("Failed to open Firestore", "err", err)
			os.Exit(1)
		}
	case "sqlite":
		st, err = cloudstore.OpenSQLite(filepath.Join(dataDir, "cloud.db"), box)
		if err != nil {
			logger.Error("Failed to open SQLite store", "err", err)
			os.Exit(1)
		}
	default:
		logger.Error("Unsupported STORE_BACKEND (expected firestore or sqlite)", "backend", backend)
		os.Exit(1)
	}
	st = cloudstore.NewCachedStore(st, cloudstore.CacheConfig{Logger: logger})
	defer st.Close()

	cacheMaxBytes := envInt64("CACHE_MAX_BYTES", cloudserver.DefaultCacheMaxBytes)
	cacheDir := strings.TrimSpace(os.Getenv("CACHE_DIR"))
	if cacheDir == "" {
		cacheDir = filepath.Join(dataDir, "cache")
	}

	secureCookies := strings.HasPrefix(strings.ToLower(publicBaseURL), "https://")
	if v := os.Getenv("COOKIE_SECURE"); v != "" {
		if b, parseErr := strconv.ParseBool(v); parseErr == nil {
			secureCookies = b
		}
	}

	releaseRepo := envOr("GITHUB_REPO", "kevinmost/stream-cab")
	contactEmail := strings.TrimSpace(envOr("CONTACT_EMAIL", os.Getenv("HUB_CONTACT_EMAIL")))
	signingSum := sha256.Sum256(key)

	googleClient := auth.NewGoogleClient(googleClientID, googleClientSecret, publicBaseURL+"/auth/google/callback")
	srv := cloudserver.New(st, googleClient, cloudserver.Config{
		PublicBaseURL: publicBaseURL,
		SigningSecret: signingSum[:],
		SessionTTL:    90 * 24 * time.Hour,
		SecureCookies: secureCookies,
		IdlePollSec:   envInt("DAEMON_IDLE_POLL_SEC", 15),
		ActivePollSec: envInt("DAEMON_ACTIVE_POLL_SEC", 2),
		Logger:        logger,
		ServerVersion: version,
		ReleaseRepo:   releaseRepo,
		CanaryCabID:   strings.TrimSpace(os.Getenv("DAEMON_CANARY_CAB_ID")),
		ContactEmail:  contactEmail,
		CacheDir:      cacheDir,
		CacheMaxBytes: cacheMaxBytes,
		DiskCheckDir:  dataDir,
		Diagnostics:   diag,
	})
	go srv.RunDiagnostics(ctx)

	if _, _, err := srv.EnsureBootstrapSuperAdminInvite(ctx); err != nil {
		logger.Error("Failed to ensure bootstrap super-admin invite", "err", err)
	}

	demoSource := demo.Source{
		Dir:      strings.TrimSpace(os.Getenv("DEMO_ASSETS_DIR")),
		URL:      strings.TrimSpace(os.Getenv("DEMO_ASSETS_URL")),
		SHA256:   strings.TrimSpace(os.Getenv("DEMO_ASSETS_SHA256")),
		CacheDir: filepath.Join(dataDir, "demo"),
	}
	if demoSource.Enabled() {
		go func() {
			if bundle, ok := demoSource.OpenWithRetry(ctx, logger); ok {
				srv.EnableDemo(bundle)
				logger.Info("Public demo is ready", "rev", bundle.Rev, "loop", bundle.LoopDuration().String())
			}
		}()
	}

	httpSrv := &http.Server{
		Addr:              listenAddr + ":" + port,
		Handler:           logging.HTTPMiddleware(logger, srv, srv.RecordHTTPError),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	logger.Info("Stream Cab server listening",
		"version", version,
		"port", port,
		"backend", backend,
		"cache_dir", cacheDir,
		"cache_max_bytes", cacheMaxBytes,
		"public_url", publicBaseURL,
		"log_level", logLevel.String(),
	)

	startExpiredPurgeLoop(ctx, st, logger)
	startOpsServer(ctx, filepath.Join(dataDir, "ops.sock"), srv.OpsHandler(), logger)

	if err := serveWithShutdown(ctx, httpSrv, httpSrv.ListenAndServe, logger, 10*time.Second, srv.CloseTunnels); err != nil {
		logger.Error("HTTP server failed", "err", err)
		os.Exit(1)
	}
}

// startOpsServer answers `mise run logs` on a Unix socket, which only this program's user and root can open.
func startOpsServer(ctx context.Context, path string, handler http.Handler, logger *slog.Logger) {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		logger.Warn("Removing the old ops socket failed", "err", err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		logger.Warn("Opening the ops socket failed; `mise run logs` will not work", "err", err)
		return
	}
	if err := os.Chmod(path, 0o600); err != nil {
		logger.Warn("Restricting the ops socket failed; `mise run logs` will not work", "err", err)
		_ = ln.Close()
		return
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Warn("The ops socket stopped", "err", err)
		}
	}()
}

func startExpiredPurgeLoop(ctx context.Context, st cloudstore.Store, logger *slog.Logger) {
	go func() {
		timer := time.NewTimer(5 * time.Minute)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				purgeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				n, err := st.PurgeExpired(purgeCtx, time.Now().UTC())
				cancel()
				if err != nil && ctx.Err() == nil {
					logger.Warn("PurgeExpired failed", "err", err)
				} else if n > 0 {
					logger.Info("Purged expired records", "count", n)
				}
				timer.Reset(6 * time.Hour)
			}
		}
	}()
}

func serveWithShutdown(
	ctx context.Context,
	httpSrv *http.Server,
	serve func() error,
	logger *slog.Logger,
	timeout time.Duration,
	afterShutdown func(),
) error {
	serveDone := make(chan struct{})
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			if err := httpSrv.Shutdown(shutdownCtx); err != nil && logger != nil {
				logger.Warn("HTTP server shutdown did not complete cleanly", "err", err)
			}
			if afterShutdown != nil {
				afterShutdown()
			}
		case <-serveDone:
		}
	}()

	err := serve()
	close(serveDone)
	if errors.Is(err, http.ErrServerClosed) {
		<-shutdownDone
		return nil
	}
	<-shutdownDone
	return err
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return fallback
}

func envInt64(key string, fallback int64) int64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return fallback
}
