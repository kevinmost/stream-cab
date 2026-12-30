package updater

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const (
	defaultAPIBase                = "https://api.github.com"
	defaultMaxDownloadBytes       = int64(200 << 20)
	maxReleaseJSONBytes           = int64(4 << 20)
	rollbackBlockTTL              = 24 * time.Hour
	checksumSignatureAsset        = "checksums.txt.sig"
	DefaultReleasePublicKeyBase64 = "fLol5z8V8AZS7OfYDPrWdNV37I0WcoUKW+vthdVb64Q="
)

// DefaultReleasePublicKey returns the compiled-in Ed25519 public key used to verify release checksums.
func DefaultReleasePublicKey() ed25519.PublicKey {
	raw, err := base64.StdEncoding.DecodeString(DefaultReleasePublicKeyBase64)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil
	}
	return ed25519.PublicKey(raw)
}

var (
	validTagRe  = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)
	validRepoRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
)

// IsValidRepo returns true when repo looks like a safe GitHub "owner/repo" string.
func IsValidRepo(repo string) bool {
	if !validRepoRe.MatchString(repo) {
		return false
	}
	return !strings.Contains(repo, "..")
}

// IsValidTag returns true when tag can be a release, such as "v0.3.0". It is as strict as release.yml,
// because a server deployed by hand has a version from git describe, such as "v0.3.0-2-g51a12db". There
// is no such release for cabs to download.
func IsValidTag(tag string) bool {
	return validTagRe.MatchString(tag)
}

// Updater checks GitHub Releases, verifies SHA-256 checksums, and swaps the running binary safely on Windows/Unix.
type Updater struct {
	Repo             string // "owner/repo"
	CurrentVersion   string
	AssetPrefix      string // Defaults to "stream-cab-daemon"
	ExecutablePath   string
	GitHubToken      string // Optional, only needed for private repositories.
	APIBaseURL       string // Overridable for tests.
	HTTPClient       *http.Client
	MaxDownloadBytes int64             // Defaults to 200 MiB.
	PublicKey        ed25519.PublicKey // Defaults to DefaultReleasePublicKey() when APIBaseURL is empty.
	RequireSignature bool              // When false, missing/invalid signatures warn instead of blocking.
	Logger           *slog.Logger      // Defaults to slog.Default().
}

func (u *Updater) effectivePublicKey() ed25519.PublicKey {
	if len(u.PublicKey) > 0 {
		return u.PublicKey
	}
	if u.APIBaseURL == "" {
		return DefaultReleasePublicKey()
	}
	return nil
}

func (u *Updater) logger() *slog.Logger {
	if u.Logger != nil {
		return u.Logger
	}
	return slog.Default()
}

func (u *Updater) maxDownloadBytes() int64 {
	if u.MaxDownloadBytes > 0 {
		return u.MaxDownloadBytes
	}
	return defaultMaxDownloadBytes
}

// PendingUpdate tracks a newly swapped binary awaiting its first healthy heartbeat.
type PendingUpdate struct {
	FromVersion string    `json:"from_version"`
	ToVersion   string    `json:"to_version"`
	UpdatedAt   time.Time `json:"updated_at"`
	Attempts    int       `json:"attempts"`
}

// RolledBackUpdate records a version that failed health checks and was rolled back.
type RolledBackUpdate struct {
	BadVersion   string    `json:"bad_version"`
	RolledBackAt time.Time `json:"rolled_back_at"`
}

// Result describes the outcome of a self-update check.
type Result struct {
	Updated        bool
	CurrentVersion string
	LatestVersion  string
}

type githubRelease struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
		URL                string `json:"url"`
	} `json:"assets"`
}

// FetchLatestTag returns the tag_name of the repository's latest GitHub Release.
func (u *Updater) FetchLatestTag(ctx context.Context) (string, error) {
	if !IsValidRepo(u.Repo) {
		return "", fmt.Errorf("invalid github repo %q", u.Repo)
	}
	rel, err := u.fetchLatestRelease(ctx)
	if err != nil {
		return "", err
	}
	return rel.TagName, nil
}

// CheckAndUpdate fetches the latest GitHub Release and replaces ExecutablePath if a newer tag exists.
func (u *Updater) CheckAndUpdate(ctx context.Context) (Result, error) {
	if !IsValidRepo(u.Repo) {
		return Result{}, fmt.Errorf("invalid github repo %q", u.Repo)
	}
	rel, err := u.fetchLatestRelease(ctx)
	if err != nil {
		return Result{}, err
	}
	return u.applyRelease(ctx, rel)
}

// UpdateToTag fetches the exact GitHub Release matching tag and replaces ExecutablePath if different from CurrentVersion.
func (u *Updater) UpdateToTag(ctx context.Context, tag string) (Result, error) {
	if !IsValidRepo(u.Repo) {
		return Result{}, fmt.Errorf("invalid github repo %q", u.Repo)
	}
	if !IsValidTag(tag) {
		return Result{}, fmt.Errorf("invalid release tag %q", tag)
	}
	if tag == u.CurrentVersion {
		return Result{
			Updated:        false,
			CurrentVersion: u.CurrentVersion,
			LatestVersion:  tag,
		}, nil
	}
	rel, err := u.fetchReleaseByTag(ctx, tag)
	if err != nil {
		return Result{}, err
	}
	if rel.TagName == "" {
		rel.TagName = tag
	}
	return u.applyRelease(ctx, rel)
}

func (u *Updater) applyRelease(ctx context.Context, rel githubRelease) (Result, error) {
	res := Result{
		CurrentVersion: u.CurrentVersion,
		LatestVersion:  rel.TagName,
	}
	if rel.TagName == "" || rel.TagName == u.CurrentVersion {
		return res, nil
	}

	exePath := u.ExecutablePath
	if exePath == "" {
		var err error
		exePath, err = os.Executable()
		if err != nil {
			return res, fmt.Errorf("resolve executable path: %w", err)
		}
	}

	prefix := u.AssetPrefix
	if prefix == "" {
		prefix = "stream-cab-daemon"
	}
	assetName, err := releaseAssetName(prefix, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return res, err
	}

	var binURL, checksumURL, sigURL string
	for _, a := range rel.Assets {
		dl := a.BrowserDownloadURL
		if u.GitHubToken != "" && a.URL != "" {
			// Private repo asset downloads use the API asset URL with Accept: application/octet-stream.
			dl = a.URL
		}
		switch a.Name {
		case assetName:
			binURL = dl
		case "checksums.txt":
			checksumURL = dl
		case checksumSignatureAsset:
			sigURL = dl
		}
	}
	if binURL == "" {
		return res, fmt.Errorf("release %s does not contain asset %q", rel.TagName, assetName)
	}
	if checksumURL == "" {
		return res, fmt.Errorf("release %s is missing checksums.txt", rel.TagName)
	}
	if u.APIBaseURL == "" {
		urls := []string{binURL, checksumURL}
		if sigURL != "" {
			urls = append(urls, sigURL)
		}
		for _, raw := range urls {
			parsed, parseErr := url.Parse(raw)
			if parseErr != nil || !strings.EqualFold(parsed.Scheme, "https") {
				return res, fmt.Errorf("refusing non-HTTPS release asset URL %q", raw)
			}
		}
	}

	checksumBytes, err := u.downloadBytes(ctx, checksumURL)
	if err != nil {
		return res, fmt.Errorf("download checksums.txt: %w", err)
	}
	if err := u.verifyChecksumSignature(ctx, rel.TagName, checksumBytes, sigURL); err != nil {
		return res, err
	}
	expectedHash, err := parseChecksum(string(checksumBytes), assetName)
	if err != nil {
		return res, err
	}

	tmpPath := exePath + ".new"
	actualHash, err := u.downloadToFile(ctx, binURL, tmpPath)
	if err != nil {
		_ = os.Remove(tmpPath)
		return res, fmt.Errorf("download release binary: %w", err)
	}
	if !strings.EqualFold(actualHash, expectedHash) {
		_ = os.Remove(tmpPath)
		return res, fmt.Errorf("SHA-256 mismatch for %s: got %s, want %s", assetName, actualHash, expectedHash)
	}

	if err := swapExecutable(exePath, tmpPath, u.CurrentVersion, rel.TagName); err != nil {
		_ = os.Remove(tmpPath)
		return res, err
	}

	res.Updated = true
	return res, nil
}

func (u *Updater) verifyChecksumSignature(ctx context.Context, tag string, checksumBytes []byte, sigURL string) error {
	pub := u.effectivePublicKey()
	if len(pub) != ed25519.PublicKeySize {
		return nil
	}
	handleFailure := func(err error, msg string) error {
		if u.RequireSignature {
			return err
		}
		u.logger().Warn(msg, "tag", tag, "err", err)
		return nil
	}
	if sigURL == "" {
		return handleFailure(
			fmt.Errorf("release %s is missing %s", tag, checksumSignatureAsset),
			"Release is missing checksums.txt.sig (warn-only rollout)",
		)
	}
	sigRaw, err := u.downloadBytes(ctx, sigURL)
	if err != nil {
		return handleFailure(
			fmt.Errorf("download %s: %w", checksumSignatureAsset, err),
			"Release checksum signature download failed (warn-only rollout)",
		)
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sigRaw)))
	if err != nil || len(sig) != ed25519.SignatureSize {
		if err == nil {
			err = fmt.Errorf("invalid signature length %d (want %d)", len(sig), ed25519.SignatureSize)
		}
		return handleFailure(
			fmt.Errorf("decode %s: %w", checksumSignatureAsset, err),
			"Release checksum signature verification failed (warn-only rollout)",
		)
	}
	if !ed25519.Verify(pub, checksumBytes, sig) {
		return handleFailure(
			fmt.Errorf("Ed25519 signature verification failed for release %s", tag),
			"Release checksum signature verification failed (warn-only rollout)",
		)
	}
	u.logger().Info("Verified release checksum signature", "tag", tag)
	return nil
}

func oldBinaryPath(exePath string) string     { return exePath + ".old" }
func failedBinaryPath(exePath string) string  { return exePath + ".failed" }
func pendingMetaPath(exePath string) string   { return exePath + ".pending.json" }
func rolledBackMetaPath(exePath string) string { return exePath + ".rolledback.json" }

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func writeJSONAtomic(path string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// HasPendingUpdate reports whether an update swap awaits health confirmation with a rollback binary present.
func HasPendingUpdate(exePath string) bool {
	if exePath == "" {
		return false
	}
	return isRegularFile(pendingMetaPath(exePath)) && isRegularFile(oldBinaryPath(exePath))
}

// BeginStartupCheck increments the startup attempt counter for a pending update and rolls back if it exceeds maxAttempts.
func BeginStartupCheck(exePath string, maxAttempts int) (rolledBack bool, badVersion string, err error) {
	if !HasPendingUpdate(exePath) {
		return false, "", nil
	}
	if maxAttempts <= 0 {
		maxAttempts = 2
	}
	metaPath := pendingMetaPath(exePath)
	var pending PendingUpdate
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return false, "", err
	}
	if err := json.Unmarshal(raw, &pending); err != nil {
		return false, "", err
	}
	if pending.Attempts >= maxAttempts {
		bad, rbErr := Rollback(exePath)
		return rbErr == nil, bad, rbErr
	}
	pending.Attempts++
	if err := writeJSONAtomic(metaPath, pending); err != nil {
		return false, "", err
	}
	return false, "", nil
}

// Rollback restores exePath.old to exePath, moves the failing binary to exePath.failed, and records the bad version.
func Rollback(exePath string) (badVersion string, err error) {
	oldPath := oldBinaryPath(exePath)
	if !isRegularFile(oldPath) {
		return "", errors.New("no previous daemon binary available for rollback")
	}
	metaPath := pendingMetaPath(exePath)
	var pending PendingUpdate
	if raw, readErr := os.ReadFile(metaPath); readErr == nil {
		if json.Unmarshal(raw, &pending) == nil {
			badVersion = pending.ToVersion
		}
	}

	failedPath := failedBinaryPath(exePath)
	_ = os.Remove(failedPath)
	if err := os.Rename(exePath, failedPath); err != nil {
		return "", fmt.Errorf("move failing binary aside: %w", err)
	}
	if err := os.Rename(oldPath, exePath); err != nil {
		_ = os.Rename(failedPath, exePath)
		return "", fmt.Errorf("restore previous binary: %w", err)
	}
	_ = os.Remove(metaPath)
	if badVersion != "" {
		_ = writeJSONAtomic(rolledBackMetaPath(exePath), RolledBackUpdate{
			BadVersion:   badVersion,
			RolledBackAt: time.Now().UTC(),
		})
	}
	return badVersion, nil
}

// ConfirmHealthy marks the running binary as healthy and removes rollback artifacts.
// When a restored old binary checks in healthy after a rollback, rolledback.json is kept to avoid re-downloading the bad tag.
func ConfirmHealthy(exePath, currentVersion string) (confirmedVersion string) {
	if exePath == "" {
		return ""
	}
	metaPath := pendingMetaPath(exePath)
	if raw, err := os.ReadFile(metaPath); err == nil {
		var pending PendingUpdate
		if json.Unmarshal(raw, &pending) == nil {
			confirmedVersion = pending.ToVersion
		}
		_ = os.Remove(metaPath)
	}
	_ = os.Remove(oldBinaryPath(exePath))
	_ = os.Remove(failedBinaryPath(exePath))

	rbPath := rolledBackMetaPath(exePath)
	if confirmedVersion != "" {
		_ = os.Remove(rbPath)
	} else if raw, err := os.ReadFile(rbPath); err == nil {
		var rb RolledBackUpdate
		if json.Unmarshal(raw, &rb) == nil && rb.BadVersion == currentVersion {
			_ = os.Remove(rbPath)
		}
	}
	return confirmedVersion
}

// IsRolledBackVersion reports whether targetTag was recently rolled back and should not be retried yet.
func IsRolledBackVersion(exePath, targetTag string, now time.Time) bool {
	if exePath == "" || targetTag == "" {
		return false
	}
	raw, err := os.ReadFile(rolledBackMetaPath(exePath))
	if err != nil {
		return false
	}
	var rb RolledBackUpdate
	if err := json.Unmarshal(raw, &rb); err != nil {
		return false
	}
	return rb.BadVersion != "" && rb.BadVersion == targetTag && now.Sub(rb.RolledBackAt) < rollbackBlockTTL
}

// CleanupOldBinary removes any leftover .old executable left behind when no update confirmation is pending.
func CleanupOldBinary() {
	exe, err := os.Executable()
	if err != nil || HasPendingUpdate(exe) {
		return
	}
	_ = os.Remove(oldBinaryPath(exe))
}

func swapExecutable(exePath, newPath, fromVersion, toVersion string) error {
	oldPath := oldBinaryPath(exePath)
	_ = os.Remove(oldPath)
	_ = os.Remove(failedBinaryPath(exePath))

	// Stage pending metadata before swapping so a successful rename cannot leave an untracked update.
	metaPath := pendingMetaPath(exePath)
	metaTmp := metaPath + ".tmp"
	rawMeta, err := json.Marshal(PendingUpdate{
		FromVersion: fromVersion,
		ToVersion:   toVersion,
		UpdatedAt:   time.Now().UTC(),
		Attempts:    0,
	})
	if err != nil {
		return fmt.Errorf("marshal pending update metadata: %w", err)
	}
	if err := os.WriteFile(metaTmp, append(rawMeta, '\n'), 0o600); err != nil {
		return fmt.Errorf("stage pending update metadata: %w", err)
	}

	// On Windows, a running .exe cannot be overwritten directly, but it CAN be renamed out of the way.
	if err := os.Rename(exePath, oldPath); err != nil {
		_ = os.Remove(metaTmp)
		return fmt.Errorf("stage current binary: %w", err)
	}
	if err := os.Rename(newPath, exePath); err != nil {
		_ = os.Remove(metaTmp)
		// Roll back so we never leave the host without an executable.
		_ = os.Rename(oldPath, exePath)
		return fmt.Errorf("install new binary: %w", err)
	}
	if err := os.Rename(metaTmp, metaPath); err != nil {
		_ = os.Remove(metaTmp)
		return fmt.Errorf("commit pending update metadata: %w", err)
	}
	return nil
}

func (u *Updater) fetchLatestRelease(ctx context.Context) (githubRelease, error) {
	base := u.APIBaseURL
	if base == "" {
		base = defaultAPIBase
	}
	endpoint := fmt.Sprintf("%s/repos/%s/releases/latest", strings.TrimRight(base, "/"), u.Repo)
	return u.fetchReleaseURL(ctx, endpoint)
}

func (u *Updater) fetchReleaseByTag(ctx context.Context, tag string) (githubRelease, error) {
	base := u.APIBaseURL
	if base == "" {
		base = defaultAPIBase
	}
	endpoint := fmt.Sprintf("%s/repos/%s/releases/tags/%s", strings.TrimRight(base, "/"), u.Repo, url.PathEscape(tag))
	return u.fetchReleaseURL(ctx, endpoint)
}

func (u *Updater) fetchReleaseURL(ctx context.Context, endpoint string) (githubRelease, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return githubRelease{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "stream-cab")
	if u.GitHubToken != "" {
		req.Header.Set("Authorization", "Bearer "+u.GitHubToken)
	}

	resp, err := u.client().Do(req)
	if err != nil {
		return githubRelease{}, fmt.Errorf("fetch release: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return githubRelease{}, fmt.Errorf("GitHub releases API HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var rel githubRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxReleaseJSONBytes)).Decode(&rel); err != nil {
		return githubRelease{}, fmt.Errorf("decode release JSON: %w", err)
	}
	return rel, nil
}

func (u *Updater) downloadBytes(ctx context.Context, url string) ([]byte, error) {
	resp, err := u.doDownload(ctx, url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

func (u *Updater) downloadToFile(ctx context.Context, url, dst string) (string, error) {
	resp, err := u.doDownload(ctx, url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	maxBytes := u.maxDownloadBytes()
	if resp.ContentLength > maxBytes {
		return "", fmt.Errorf("release binary exceeds maximum allowed size of %d bytes", maxBytes)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		_ = f.Close()
		return "", err
	}
	if n > maxBytes {
		_ = f.Close()
		return "", fmt.Errorf("release binary exceeds maximum allowed size of %d bytes", maxBytes)
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (u *Updater) doDownload(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "stream-cab")
	if u.GitHubToken != "" {
		req.Header.Set("Authorization", "Bearer "+u.GitHubToken)
		req.Header.Set("Accept", "application/octet-stream")
	}
	resp, err := u.client().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("download HTTP %d from %s", resp.StatusCode, url)
	}
	return resp, nil
}

func (u *Updater) client() *http.Client {
	if u.HTTPClient != nil {
		return u.HTTPClient
	}
	return &http.Client{Timeout: 5 * time.Minute}
}

func parseChecksum(content, filename string) (string, error) {
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			name := strings.TrimPrefix(fields[1], "*")
			if name == filename {
				return fields[0], nil
			}
		}
	}
	return "", fmt.Errorf("checksums.txt does not list %q", filename)
}

func releaseAssetName(prefix, goos, goarch string) (string, error) {
	switch goos {
	case "windows":
		if goarch == "amd64" {
			return prefix + "-windows-amd64.exe", nil
		}
	case "linux":
		if goarch == "amd64" {
			return prefix + "-linux-amd64", nil
		}
	}
	return "", fmt.Errorf("no prebuilt release asset for %s/%s", goos, goarch)
}
