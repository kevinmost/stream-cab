package cloudserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kevinmost/stream-cab/internal/tunnel"
)

const (
	// DefaultCacheMaxBytes is the default 4 GiB bounded LRU disk cache on the VPS.
	DefaultCacheMaxBytes int64 = 4 << 30
	// maxCacheableFileBytes caps any single cached object so large clips bypass the disk cache and
	// stream immediately with Range support while HLS segments and sprites always cache fast.
	maxCacheableFileBytes int64 = 32 << 20
	cacheFetchTimeout           = 2 * time.Minute
)

var errTooLargeToCache = errors.New("file exceeds single-object cache limit")

type cacheEntry struct {
	hash       string
	size       int64
	modTime    time.Time
	lastAccess int64
}

type inflightFetch struct {
	done chan struct{}
	err  error
}

// TunnelCache is a bounded LRU disk cache with per-key singleflight coalescing for media fetched
// over a cab's outbound tunnel.
type TunnelCache struct {
	dir          string
	maxBytes     int64
	maxObjSize   int64
	fetchTimeout time.Duration
	logger       *slog.Logger

	mu         sync.Mutex
	entries    map[string]*cacheEntry
	inflight   map[string]*inflightFetch
	totalBytes int64
	clock      int64
}

// NewTunnelCache initializes an LRU disk cache under dir capped at maxBytes.
// If dir is empty or maxBytes <= 0, returns nil (caching disabled; direct streaming used).
func NewTunnelCache(dir string, maxBytes int64, logger *slog.Logger) (*TunnelCache, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" || maxBytes <= 0 {
		return nil, nil
	}
	if logger == nil {
		logger = slog.Default()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create tunnel cache dir: %w", err)
	}
	maxObj := maxCacheableFileBytes
	if half := maxBytes / 2; half > 0 && half < maxObj {
		maxObj = half
	}
	c := &TunnelCache{
		dir:          dir,
		maxBytes:     maxBytes,
		maxObjSize:   maxObj,
		fetchTimeout: cacheFetchTimeout,
		logger:       logger,
		entries:      make(map[string]*cacheEntry),
		inflight:     make(map[string]*inflightFetch),
	}
	c.loadExisting()
	return c, nil
}

func cacheKeyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func (c *TunnelCache) filePath(hash string) string {
	return filepath.Join(c.dir, hash+".cache")
}

func (c *TunnelCache) loadExisting() {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	type diskItem struct {
		hash    string
		size    int64
		modTime time.Time
	}
	var items []diskItem
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasSuffix(name, ".tmp") {
			_ = os.Remove(filepath.Join(c.dir, name))
			continue
		}
		if !strings.HasSuffix(name, ".cache") {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
			_ = os.Remove(filepath.Join(c.dir, name))
			continue
		}
		items = append(items, diskItem{
			hash:    strings.TrimSuffix(name, ".cache"),
			size:    info.Size(),
			modTime: info.ModTime().UTC(),
		})
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].modTime.Before(items[j].modTime)
	})

	c.mu.Lock()
	defer c.mu.Unlock()
	for _, it := range items {
		c.clock++
		c.entries[it.hash] = &cacheEntry{
			hash:       it.hash,
			size:       it.size,
			modTime:    it.modTime,
			lastAccess: c.clock,
		}
		c.totalBytes += it.size
	}
	c.evictLocked()
}

// OpenOrFetch returns an open *os.File for key, fetching via fetchFn on a cache miss.
// Concurrent callers for the same key share a single upstream fetch (singleflight).
// Returns errTooLargeToCache if the upstream file exceeds the single-object cache limit.
func (c *TunnelCache) OpenOrFetch(ctx context.Context, key string, fetchFn func(ctx context.Context) (*tunnel.File, error)) (*os.File, time.Time, error) {
	hash := cacheKeyHash(key)
	for {
		if f, modTime, ok := c.openCached(hash); ok {
			return f, modTime, nil
		}

		c.mu.Lock()
		if call, waiting := c.inflight[hash]; waiting {
			c.mu.Unlock()
			select {
			case <-call.done:
				if call.err != nil {
					return nil, time.Time{}, call.err
				}
				continue
			case <-ctx.Done():
				return nil, time.Time{}, ctx.Err()
			}
		}
		call := &inflightFetch{done: make(chan struct{})}
		c.inflight[hash] = call
		c.mu.Unlock()

		fetchErr := c.fetchIntoCache(hash, fetchFn)

		c.mu.Lock()
		call.err = fetchErr
		close(call.done)
		delete(c.inflight, hash)
		c.mu.Unlock()

		if fetchErr != nil {
			return nil, time.Time{}, fetchErr
		}
		if f, modTime, ok := c.openCached(hash); ok {
			return f, modTime, nil
		}
		// Entry was evicted before we could open it; retry once or return error.
		return nil, time.Time{}, errors.New("cached file evicted immediately")
	}
}

func (c *TunnelCache) openCached(hash string) (*os.File, time.Time, bool) {
	c.mu.Lock()
	ent, ok := c.entries[hash]
	if !ok {
		c.mu.Unlock()
		return nil, time.Time{}, false
	}
	c.clock++
	ent.lastAccess = c.clock
	modTime := ent.modTime
	c.mu.Unlock()

	f, err := os.Open(c.filePath(hash))
	if err != nil {
		c.mu.Lock()
		if cur, exists := c.entries[hash]; exists && cur == ent {
			c.totalBytes -= cur.size
			delete(c.entries, hash)
		}
		c.mu.Unlock()
		return nil, time.Time{}, false
	}
	return f, modTime, true
}

func (c *TunnelCache) fetchIntoCache(hash string, fetchFn func(ctx context.Context) (*tunnel.File, error)) error {
	// Detach from a single viewer's request cancellation so coalesced viewers are not aborted
	// if the first viewer disconnects mid-transfer.
	timeout := c.fetchTimeout
	if timeout <= 0 {
		timeout = cacheFetchTimeout
	}
	fetchCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	src, err := fetchFn(fetchCtx)
	if err != nil {
		if errors.Is(fetchCtx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("%w: %v", context.DeadlineExceeded, err)
		}
		return err
	}
	defer src.Close()

	if src.Size > c.maxObjSize {
		return errTooLargeToCache
	}

	tmpF, err := os.CreateTemp(c.dir, hash+"-*.tmp")
	if err != nil {
		return fmt.Errorf("create cache temp file: %w", err)
	}
	tmpPath := tmpF.Name()
	cleanup := func() {
		_ = tmpF.Close()
		_ = os.Remove(tmpPath)
	}

	n, copyErr := io.Copy(tmpF, io.LimitReader(src, c.maxObjSize+1))
	if copyErr != nil {
		cleanup()
		if errors.Is(fetchCtx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("%w: %v", context.DeadlineExceeded, copyErr)
		}
		return copyErr
	}
	if n > c.maxObjSize {
		cleanup()
		return errTooLargeToCache
	}
	if src.Length >= 0 && n != src.Length {
		cleanup()
		return fmt.Errorf("short read from cab tunnel: got %d of %d bytes", n, src.Length)
	}
	if err := tmpF.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}

	modTime := src.ModTime.UTC()
	if modTime.IsZero() {
		modTime = time.Now().UTC()
	}
	_ = os.Chtimes(tmpPath, modTime, modTime)

	dstPath := c.filePath(hash)
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}

	c.mu.Lock()
	if old, exists := c.entries[hash]; exists {
		c.totalBytes -= old.size
	}
	c.clock++
	c.entries[hash] = &cacheEntry{
		hash:       hash,
		size:       n,
		modTime:    modTime,
		lastAccess: c.clock,
	}
	c.totalBytes += n
	c.evictLocked()
	c.mu.Unlock()
	return nil
}

func (c *TunnelCache) evictLocked() {
	if c.totalBytes <= c.maxBytes || len(c.entries) == 0 {
		return
	}
	all := make([]*cacheEntry, 0, len(c.entries))
	for _, ent := range c.entries {
		all = append(all, ent)
	}
	sort.Slice(all, func(i, j int) bool {
		return all[i].lastAccess < all[j].lastAccess
	})
	for _, ent := range all {
		if c.totalBytes <= c.maxBytes {
			break
		}
		delete(c.entries, ent.hash)
		c.totalBytes -= ent.size
		_ = os.Remove(c.filePath(ent.hash))
	}
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
}

// Remove drops one file from the cache.
func (c *TunnelCache) Remove(key string) {
	hash := cacheKeyHash(key)
	c.mu.Lock()
	defer c.mu.Unlock()
	ent := c.entries[hash]
	if ent == nil {
		return
	}
	delete(c.entries, hash)
	c.totalBytes -= ent.size
	_ = os.Remove(c.filePath(hash))
}

// TotalBytes returns the current disk usage tracked by the cache.
func (c *TunnelCache) TotalBytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.totalBytes
}

// serveCabFileCached serves a file from a cab's tunnel root, using the VPS LRU disk cache when
// configured and the object fits, or falling back to direct Range streaming over the tunnel.
func (s *Server) serveCabFileCached(
	w http.ResponseWriter,
	r *http.Request,
	cabID, root, name, rev, contentType, cacheControl, contentDisposition string,
) {
	if s.cache != nil {
		key := cabID + "/" + root + "/" + name
		if rev != "" {
			key += "@" + rev
		}
		f, modTime, err := s.cache.OpenOrFetch(r.Context(), key, func(ctx context.Context) (*tunnel.File, error) {
			return s.OpenCabFile(ctx, cabID, root, name, 0, 0)
		})
		if err == nil {
			defer f.Close()
			if contentType != "" {
				w.Header().Set("Content-Type", contentType)
			}
			if cacheControl != "" {
				w.Header().Set("Cache-Control", cacheControl)
			}
			if contentDisposition != "" {
				w.Header().Set("Content-Disposition", contentDisposition)
			}
			http.ServeContent(w, r, name, modTime, f)
			return
		}
		if errors.Is(err, errTooLargeToCache) || (errors.Is(err, context.DeadlineExceeded) && r.Context().Err() == nil) {
			if errors.Is(err, context.DeadlineExceeded) {
				s.cfg.Logger.Warn("Cache fetch timed out; falling back to direct tunnel stream", "cab_id", cabID, "root", root, "name", name, "err", err)
			}
		} else {
			s.writeTunnelError(w, err)
			return
		}
	}

	s.serveCabFileDirect(w, r, cabID, root, name, contentType, cacheControl, contentDisposition)
}

func (s *Server) serveCabFileDirect(
	w http.ResponseWriter,
	r *http.Request,
	cabID, root, name, contentType, cacheControl, contentDisposition string,
) {
	var offset, length int64
	hasRange := false
	if rng := strings.TrimSpace(r.Header.Get("Range")); rng != "" {
		if start, end, ok := parseSingleByteRange(rng); ok {
			hasRange = true
			offset = start
			if end >= start {
				length = end - start + 1
			}
		}
	}

	f, err := s.OpenCabFile(r.Context(), cabID, root, name, offset, length)
	if err != nil {
		s.writeTunnelError(w, err)
		return
	}
	defer f.Close()

	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	if cacheControl != "" {
		w.Header().Set("Cache-Control", cacheControl)
	}
	if contentDisposition != "" {
		w.Header().Set("Content-Disposition", contentDisposition)
	}
	w.Header().Set("Accept-Ranges", "bytes")
	if !f.ModTime.IsZero() {
		w.Header().Set("Last-Modified", f.ModTime.UTC().Format(http.TimeFormat))
	}
	if f.ETag != "" {
		w.Header().Set("ETag", f.ETag)
	}
	if f.Length >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(f.Length, 10))
	}
	if hasRange && f.Size > 0 && f.Length > 0 {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", f.Offset, f.Offset+f.Length-1, f.Size))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.Copy(w, f)
}

func (s *Server) writeTunnelError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, tunnel.ErrNotConnected):
		http.Error(w, "Cab tunnel is offline.", http.StatusServiceUnavailable)
	case errors.Is(err, tunnel.ErrFileNotFound):
		http.NotFound(w, nil)
	case errors.Is(err, tunnel.ErrRangeNotSatisfiable):
		http.Error(w, "Requested range not satisfiable.", http.StatusRequestedRangeNotSatisfiable)
	case errors.Is(err, context.Canceled):
		// Client disconnected.
	default:
		s.cfg.Logger.Warn("Failed to stream cab file over tunnel", "err", err)
		http.Error(w, "Failed to load media from cab.", http.StatusBadGateway)
	}
}

// parseSingleByteRange parses simple single ranges of the form "bytes=start-end" or "bytes=start-".
// Suffix ranges ("bytes=-N") and multi-ranges return ok=false so the full file is served safely.
func parseSingleByteRange(hdr string) (start, end int64, ok bool) {
	spec, found := strings.CutPrefix(strings.ToLower(strings.TrimSpace(hdr)), "bytes=")
	if !found || strings.Contains(spec, ",") {
		return 0, 0, false
	}
	left, right, found := strings.Cut(spec, "-")
	if !found || left == "" {
		return 0, 0, false
	}
	s, err := strconv.ParseInt(strings.TrimSpace(left), 10, 64)
	if err != nil || s < 0 {
		return 0, 0, false
	}
	if strings.TrimSpace(right) == "" {
		return s, -1, true
	}
	e, err := strconv.ParseInt(strings.TrimSpace(right), 10, 64)
	if err != nil || e < s {
		return 0, 0, false
	}
	return s, e, true
}
