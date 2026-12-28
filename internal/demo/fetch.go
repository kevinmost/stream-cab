package demo

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	maxBundleBytes = 2 << 30
	maxBundleFiles = 20_000
)

var sha256Re = regexp.MustCompile(`^[0-9a-f]{64}$`)

func encodePeaks(peaks []byte) string { return base64.StdEncoding.EncodeToString(peaks) }

// Source says where the demo footage comes from.
type Source struct {
	// Dir is an unpacked bundle, for local development. It takes priority over URL.
	Dir string
	// URL is a bundle zip and SHA256 is its checksum. Both are required together.
	URL    string
	SHA256 string
	// CacheDir is where downloaded bundles are unpacked.
	CacheDir string
}

// Enabled reports whether any footage is configured.
func (s Source) Enabled() bool { return s.Dir != "" || s.URL != "" || s.SHA256 != "" }

// Open loads the footage, downloading it first if this version is not on disk yet.
func (s Source) Open(ctx context.Context) (*Bundle, error) {
	if s.Dir != "" {
		info, err := os.Stat(filepath.Join(s.Dir, ManifestName))
		if err != nil {
			return nil, err
		}
		return Load(s.Dir, fmt.Sprintf("dev%x", info.ModTime().UnixNano()))
	}
	sum := strings.ToLower(strings.TrimSpace(s.SHA256))
	if s.URL == "" || !sha256Re.MatchString(sum) {
		return nil, errors.New("the demo needs both a bundle URL and its SHA-256")
	}
	dir := filepath.Join(s.CacheDir, sum)
	b, err := Load(dir, sum[:12])
	if err == nil {
		return b, nil
	}
	if err := s.download(ctx, sum, dir); err != nil {
		return nil, err
	}
	b, err = Load(dir, sum[:12])
	if err != nil {
		return nil, err
	}
	s.removeOthers(sum)
	return b, nil
}

// OpenWithRetry calls Open until it works or ctx ends, waiting longer after each failure.
func (s Source) OpenWithRetry(ctx context.Context, logger *slog.Logger) (*Bundle, bool) {
	for wait := time.Minute; ; wait = min(wait*2, time.Hour) {
		b, err := s.Open(ctx)
		if err == nil {
			return b, true
		}
		if ctx.Err() != nil {
			return nil, false
		}
		logger.Warn("Demo footage is not available; the demo stays hidden", "err", err, "retry_in", wait.String())
		select {
		case <-ctx.Done():
			return nil, false
		case <-time.After(wait):
		}
	}
}

func (s Source) download(ctx context.Context, sum, dir string) error {
	if err := os.MkdirAll(s.CacheDir, 0o755); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("download demo bundle: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download demo bundle: HTTP %d", resp.StatusCode)
	}

	archive, err := os.CreateTemp(s.CacheDir, "download-*.zip")
	if err != nil {
		return err
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(archive, hash), io.LimitReader(resp.Body, maxBundleBytes+1))
	if err != nil {
		return fmt.Errorf("download demo bundle: %w", err)
	}
	if size > maxBundleBytes {
		return errors.New("the demo bundle is too large")
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != sum {
		return fmt.Errorf("the demo bundle's SHA-256 is %s, want %s", got, sum)
	}

	tmp, err := os.MkdirTemp(s.CacheDir, "unpack-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := unzip(archive, size, tmp); err != nil {
		return fmt.Errorf("unpack demo bundle: %w", err)
	}
	// A directory that failed to load is damaged, so replace it.
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return os.Rename(tmp, dir)
}

func unzip(archive io.ReaderAt, size int64, dir string) error {
	zr, err := zip.NewReader(archive, size)
	if err != nil {
		return err
	}
	if len(zr.File) > maxBundleFiles {
		return errors.New("too many files")
	}
	left := int64(maxBundleBytes)
	for _, f := range zr.File {
		// Bundles are flat, so this also rules out paths that leave dir.
		if !fileNameRe.MatchString(f.Name) || !f.Mode().IsRegular() {
			return fmt.Errorf("bad entry %q", f.Name)
		}
		n, err := unzipFile(f, filepath.Join(dir, f.Name), left)
		if err != nil {
			return fmt.Errorf("%s: %w", f.Name, err)
		}
		left -= n
	}
	return nil
}

func unzipFile(f *zip.File, path string, limit int64) (int64, error) {
	src, err := f.Open()
	if err != nil {
		return 0, err
	}
	defer src.Close()
	dst, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(dst, io.LimitReader(src, limit+1))
	if err == nil && n > limit {
		err = errors.New("the unpacked bundle is too large")
	}
	return n, errors.Join(err, dst.Close())
}

// removeOthers deletes older versions and leftovers from interrupted downloads.
func (s Source) removeOthers(keep string) {
	entries, err := os.ReadDir(s.CacheDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if name != keep && (sha256Re.MatchString(name) || strings.HasPrefix(name, "download-") || strings.HasPrefix(name, "unpack-")) {
			_ = os.RemoveAll(filepath.Join(s.CacheDir, name))
		}
	}
}
