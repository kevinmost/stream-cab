package cloudserver

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/tunnel"
)

func fakeTunnelFile(data []byte) *tunnel.File {
	return &tunnel.File{
		ReadCloser: io.NopCloser(bytes.NewReader(data)),
		Offset:     0,
		Length:     int64(len(data)),
		Size:       int64(len(data)),
		ModTime:    time.Now().UTC().Truncate(time.Second),
	}
}

func TestTunnelCacheSingleflightAndHit(t *testing.T) {
	cache, err := NewTunnelCache(t.TempDir(), 1<<20, nil)
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("abcd"), 1024)
	var fetches atomic.Int32
	gate := make(chan struct{})

	const callers = 8
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, _, err := cache.OpenOrFetch(context.Background(), "cab/hls/seg-1.m4s", func(ctx context.Context) (*tunnel.File, error) {
				fetches.Add(1)
				<-gate
				return fakeTunnelFile(payload), nil
			})
			if err != nil {
				errs <- err
				return
			}
			defer f.Close()
			got, err := io.ReadAll(f)
			if err != nil {
				errs <- err
				return
			}
			if !bytes.Equal(got, payload) {
				errs <- errors.New("payload mismatch")
			}
		}()
	}
	time.Sleep(30 * time.Millisecond)
	close(gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if fetches.Load() != 1 {
		t.Fatalf("upstream fetches = %d, want 1 (singleflight)", fetches.Load())
	}

	// Second call hits cache directly with zero upstream calls.
	f, _, err := cache.OpenOrFetch(context.Background(), "cab/hls/seg-1.m4s", func(ctx context.Context) (*tunnel.File, error) {
		fetches.Add(1)
		return fakeTunnelFile(payload), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if fetches.Load() != 1 {
		t.Fatalf("cache hit triggered upstream fetch: total=%d", fetches.Load())
	}
}

func TestTunnelCacheLRUEvictionAndReload(t *testing.T) {
	dir := t.TempDir()
	cache, err := NewTunnelCache(dir, 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Each file is 40 bytes (<= maxObjSize of 50 bytes).
	p1 := bytes.Repeat([]byte("1"), 40)
	p2 := bytes.Repeat([]byte("2"), 40)
	p3 := bytes.Repeat([]byte("3"), 40)

	fetch := func(key string, data []byte) {
		t.Helper()
		f, _, err := cache.OpenOrFetch(context.Background(), key, func(ctx context.Context) (*tunnel.File, error) {
			return fakeTunnelFile(data), nil
		})
		if err != nil {
			t.Fatalf("OpenOrFetch(%s): %v", key, err)
		}
		_ = f.Close()
	}

	fetch("k1", p1)
	fetch("k2", p2)
	// Touch k1 so k2 becomes least-recently-used.
	fetch("k1", p1)
	// Adding k3 (total 120 > 100) must evict k2, keeping k1 and k3.
	fetch("k3", p3)

	if cache.TotalBytes() != 80 {
		t.Fatalf("TotalBytes = %d, want 80", cache.TotalBytes())
	}
	var k2Refetched bool
	f, _, err := cache.OpenOrFetch(context.Background(), "k2", func(ctx context.Context) (*tunnel.File, error) {
		k2Refetched = true
		return fakeTunnelFile(p2), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if !k2Refetched {
		t.Fatal("expected k2 to have been evicted by LRU")
	}

	// Reload from disk preserves bounded total bytes.
	reloaded, err := NewTunnelCache(dir, 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.TotalBytes() > 100 {
		t.Fatalf("reloaded TotalBytes = %d, want <= 100", reloaded.TotalBytes())
	}
}

func TestTunnelCacheTooLargeBypassesCache(t *testing.T) {
	cache, err := NewTunnelCache(t.TempDir(), 200, nil) // maxObjSize = 100
	if err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte("x"), 150)
	_, _, err = cache.OpenOrFetch(context.Background(), "big", func(ctx context.Context) (*tunnel.File, error) {
		return fakeTunnelFile(big), nil
	})
	if !errors.Is(err, errTooLargeToCache) {
		t.Fatalf("err = %v, want errTooLargeToCache", err)
	}
	if cache.TotalBytes() != 0 {
		t.Fatalf("TotalBytes = %d, want 0", cache.TotalBytes())
	}
}

func TestParseSingleByteRange(t *testing.T) {
	if s, e, ok := parseSingleByteRange("bytes=0-99"); !ok || s != 0 || e != 99 {
		t.Fatalf("got (%d,%d,%v)", s, e, ok)
	}
	if s, e, ok := parseSingleByteRange("bytes=128-"); !ok || s != 128 || e != -1 {
		t.Fatalf("got (%d,%d,%v)", s, e, ok)
	}
	if _, _, ok := parseSingleByteRange("bytes=-50"); ok {
		t.Fatal("suffix range should return ok=false")
	}
	if _, _, ok := parseSingleByteRange("bytes=0-10, 20-30"); ok {
		t.Fatal("multi range should return ok=false")
	}
}

type blockingReadCloser struct {
	ctx context.Context
	err error
}

func (b *blockingReadCloser) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.err
}

func (b *blockingReadCloser) Close() error { return nil }

func TestTunnelCacheMaxObjectSize(t *testing.T) {
	if maxCacheableFileBytes != 32<<20 {
		t.Fatalf("maxCacheableFileBytes = %d, want %d (32 MiB)", maxCacheableFileBytes, 32<<20)
	}
}

func TestTunnelCacheFetchTimeoutReturnsDeadlineExceeded(t *testing.T) {
	cache, err := NewTunnelCache(t.TempDir(), 1<<20, nil)
	if err != nil {
		t.Fatal(err)
	}
	cache.fetchTimeout = 25 * time.Millisecond

	// Simulate transport reset when fetchCtx expires during open.
	_, _, err = cache.OpenOrFetch(context.Background(), "slow-open", func(ctx context.Context) (*tunnel.File, error) {
		<-ctx.Done()
		return nil, errors.New("stream reset")
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("slow open err = %v, want context.DeadlineExceeded", err)
	}

	// Simulate slow body read returning a non-context error when fetchCtx expires.
	_, _, err = cache.OpenOrFetch(context.Background(), "slow-read", func(ctx context.Context) (*tunnel.File, error) {
		return &tunnel.File{
			ReadCloser: &blockingReadCloser{ctx: ctx, err: io.ErrUnexpectedEOF},
			Length:     1024,
			Size:       1024,
		}, nil
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("slow read err = %v, want context.DeadlineExceeded", err)
	}
}

func TestServeCabFileCachedFallsBackToDirectAndClipsBypassCache(t *testing.T) {
	e := newTunnelEnv(t)
	cache, err := NewTunnelCache(t.TempDir(), 100, nil) // maxObjSize = 50
	if err != nil {
		t.Fatal(err)
	}
	e.srv.cache = cache

	spritesDir := t.TempDir()
	clipsDir := t.TempDir()
	bigPayload := bytes.Repeat([]byte("S"), 120)
	smallPayload := bytes.Repeat([]byte("T"), 24)
	if err := os.WriteFile(filepath.Join(spritesDir, "big.jpg"), bigPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spritesDir, "small.jpg"), smallPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clipsDir, "clip-direct.mp4"), smallPayload, 0o600); err != nil {
		t.Fatal(err)
	}

	serverURL := e.serve(t)
	client := tunnel.NewClient(tunnel.ClientConfig{
		ServerURL: serverURL,
		Token:     e.cabToken,
		Roots: map[string]tunnel.Root{
			tunnel.RootSprites: {Dir: func() string { return spritesDir }},
			tunnel.RootClips:   {Dir: func() string { return clipsDir }},
		},
		Logger: slog.New(slog.DiscardHandler),
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); client.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	eventually(t, "tunnel connected", e.connected)

	// 1. Oversized object bypasses cache and streams directly (200, not 502).
	req := httptest.NewRequest(http.MethodGet, "/sprite", nil)
	rec := httptest.NewRecorder()
	e.srv.serveCabFileCached(rec, req, e.cab.ID, tunnel.RootSprites, "big.jpg", "", "image/jpeg", "", "")
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), bigPayload) {
		t.Fatalf("oversized fallback = (%d, len=%d), want (200, len=%d)", rec.Code, rec.Body.Len(), len(bigPayload))
	}
	if cache.TotalBytes() != 0 {
		t.Fatalf("oversized file should not be cached, TotalBytes=%d", cache.TotalBytes())
	}

	// 2. Cache fetch timeout falls back to direct streaming (200, not 502).
	cache.fetchTimeout = time.Nanosecond
	time.Sleep(time.Millisecond)
	req2 := httptest.NewRequest(http.MethodGet, "/sprite", nil)
	rec2 := httptest.NewRecorder()
	e.srv.serveCabFileCached(rec2, req2, e.cab.ID, tunnel.RootSprites, "small.jpg", "", "image/jpeg", "", "")
	if rec2.Code != http.StatusOK || !bytes.Equal(rec2.Body.Bytes(), smallPayload) {
		t.Fatalf("timeout fallback = (%d, len=%d), want (200, len=%d)", rec2.Code, rec2.Body.Len(), len(smallPayload))
	}

	// 3. handleClipVideo streams directly without populating disk cache.
	cache.fetchTimeout = cacheFetchTimeout
	now := time.Now().UTC()
	if err := e.store.CreateClip(t.Context(), cloudstore.Clip{
		ID:         "clip-direct",
		ArcadeSlug: "club-piu",
		CabID:      e.cab.ID,
		UserSub:    "sub-owner-a",
		Title:      "Direct Clip",
		Status:     cloudstore.ClipStatusReady,
		SizeBytes:  int64(len(smallPayload)),
		CreatedAt:  now,
		UpdatedAt:  now,
		ExpiresAt:  now.Add(24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	clipResp, err := e.ownerCl.Get(serverURL + "/api/arcades/club-piu/clips/clip-direct/video")
	if err != nil {
		t.Fatal(err)
	}
	gotClip, _ := io.ReadAll(clipResp.Body)
	_ = clipResp.Body.Close()
	if clipResp.StatusCode != http.StatusOK || !bytes.Equal(gotClip, smallPayload) {
		t.Fatalf("clip direct GET = (%d, %q), want (200, %q)", clipResp.StatusCode, gotClip, smallPayload)
	}
	if cache.TotalBytes() != 0 {
		t.Fatalf("clip video should bypass disk cache, TotalBytes=%d", cache.TotalBytes())
	}
}
