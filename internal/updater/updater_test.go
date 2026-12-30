package updater

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestCheckAndUpdateVerifiesChecksumAndSwapsBinary(t *testing.T) {
	asset, err := releaseAssetName("stream-cab-daemon", runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skip(err.Error())
	}

	dir := t.TempDir()
	exePath := filepath.Join(dir, "stream-cab-daemon")
	if err := os.WriteFile(exePath, []byte("old-binary-v0.1.0"), 0o755); err != nil {
		t.Fatal(err)
	}

	newPayload := []byte("new-binary-v0.2.0")
	sum := sha256.Sum256(newPayload)
	checksumLine := hex.EncodeToString(sum[:]) + "  " + asset + "\n"

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/kevinmost/stream-cab/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.2.0",
				"assets": []map[string]any{
					{"name": asset, "browser_download_url": srv.URL + "/dl/" + asset},
					{"name": "checksums.txt", "browser_download_url": srv.URL + "/dl/checksums.txt"},
				},
			})
		case "/dl/" + asset:
			_, _ = w.Write(newPayload)
		case "/dl/checksums.txt":
			_, _ = w.Write([]byte(checksumLine))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u := &Updater{
		Repo:           "kevinmost/stream-cab",
		CurrentVersion: "v0.1.0",
		ExecutablePath: exePath,
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
	}

	res, err := u.CheckAndUpdate(context.Background())
	if err != nil {
		t.Fatalf("CheckAndUpdate: %v", err)
	}
	if !res.Updated || res.LatestVersion != "v0.2.0" {
		t.Fatalf("unexpected result: %+v", res)
	}

	got, err := os.ReadFile(exePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(newPayload) {
		t.Fatalf("binary content = %q, want %q", string(got), string(newPayload))
	}
}

func TestCheckAndUpdateRejectsBadChecksum(t *testing.T) {
	asset, err := releaseAssetName("stream-cab-daemon", runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skip(err.Error())
	}

	dir := t.TempDir()
	exePath := filepath.Join(dir, "stream-cab-daemon")
	if err := os.WriteFile(exePath, []byte("orig"), 0o755); err != nil {
		t.Fatal(err)
	}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/kevinmost/stream-cab/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.2.0",
				"assets": []map[string]any{
					{"name": asset, "browser_download_url": srv.URL + "/dl/" + asset},
					{"name": "checksums.txt", "browser_download_url": srv.URL + "/dl/checksums.txt"},
				},
			})
		case "/dl/" + asset:
			_, _ = w.Write([]byte("tampered-binary"))
		case "/dl/checksums.txt":
			_, _ = w.Write([]byte("0000000000000000000000000000000000000000000000000000000000000000  " + asset + "\n"))
		}
	}))
	defer srv.Close()

	u := &Updater{
		Repo:           "kevinmost/stream-cab",
		CurrentVersion: "v0.1.0",
		ExecutablePath: exePath,
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
	}
	if _, err := u.CheckAndUpdate(context.Background()); err == nil {
		t.Fatal("expected checksum mismatch error")
	}

	got, _ := os.ReadFile(exePath)
	if string(got) != "orig" {
		t.Fatalf("original binary was modified on checksum mismatch: %q", string(got))
	}
}

func TestIsValidTag(t *testing.T) {
	valid := []string{"v0.1.0", "v0.3.0", "v10.20.30"}
	for _, tag := range valid {
		if !IsValidTag(tag) {
			t.Errorf("expected IsValidTag(%q) = true", tag)
		}
	}
	invalid := []string{
		"", "dev", "0.1.0", "v1..2", "../v0.1.0", "v1/2", "v1.0.0 ", "v1.0.0\n", "v1.2", "v1.2.3.4",
		// Not releases: what `git describe` calls a commit after a tag, and what the release workflow refuses.
		"v0.6.64-2-g51a12db", "v1.2.3-rc.1", "v2_beta",
	}
	for _, tag := range invalid {
		if IsValidTag(tag) {
			t.Errorf("expected IsValidTag(%q) = false", tag)
		}
	}
}

func TestUpdateToTagUpgradeRollbackNoopAndInvalid(t *testing.T) {
	asset, err := releaseAssetName("stream-cab-daemon", runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skip(err.Error())
	}

	dir := t.TempDir()
	exePath := filepath.Join(dir, "stream-cab-daemon")
	if err := os.WriteFile(exePath, []byte("bin-v0.2.0"), 0o755); err != nil {
		t.Fatal(err)
	}

	makePayload := func(s string) ([]byte, string) {
		b := []byte(s)
		sum := sha256.Sum256(b)
		return b, hex.EncodeToString(sum[:]) + "  " + asset + "\n"
	}
	v3Bytes, v3Sum := makePayload("bin-v0.3.0")
	v2Bytes, v2Sum := makePayload("bin-v0.2.0")

	var hits int
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		switch r.URL.Path {
		case "/repos/kevinmost/stream-cab/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v0.3.0"})
		case "/repos/kevinmost/stream-cab/releases/tags/v0.3.0":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.3.0",
				"assets": []map[string]any{
					{"name": asset, "browser_download_url": srv.URL + "/dl/v3/" + asset},
					{"name": "checksums.txt", "browser_download_url": srv.URL + "/dl/v3/checksums.txt"},
				},
			})
		case "/repos/kevinmost/stream-cab/releases/tags/v0.2.0":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.2.0",
				"assets": []map[string]any{
					{"name": asset, "browser_download_url": srv.URL + "/dl/v2/" + asset},
					{"name": "checksums.txt", "browser_download_url": srv.URL + "/dl/v2/checksums.txt"},
				},
			})
		case "/dl/v3/" + asset:
			_, _ = w.Write(v3Bytes)
		case "/dl/v3/checksums.txt":
			_, _ = w.Write([]byte(v3Sum))
		case "/dl/v2/" + asset:
			_, _ = w.Write(v2Bytes)
		case "/dl/v2/checksums.txt":
			_, _ = w.Write([]byte(v2Sum))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u := &Updater{
		Repo:           "kevinmost/stream-cab",
		CurrentVersion: "v0.2.0",
		AssetPrefix:    "stream-cab-daemon",
		ExecutablePath: exePath,
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
	}

	// Invalid tag rejected before any HTTP call.
	for _, bad := range []string{"dev", "../bad", ""} {
		if _, err := u.UpdateToTag(context.Background(), bad); err == nil {
			t.Fatalf("expected error for invalid tag %q", bad)
		}
	}
	if hits != 0 {
		t.Fatalf("expected 0 HTTP hits for invalid tags, got %d", hits)
	}

	// Already at target tag -> no-op, zero HTTP calls.
	noop, err := u.UpdateToTag(context.Background(), "v0.2.0")
	if err != nil || noop.Updated || hits != 0 {
		t.Fatalf("expected no-op with 0 hits, got res=%+v err=%v hits=%d", noop, err, hits)
	}

	// FetchLatestTag
	latest, err := u.FetchLatestTag(context.Background())
	if err != nil || latest != "v0.3.0" {
		t.Fatalf("FetchLatestTag = %q, %v; want v0.3.0", latest, err)
	}

	// Upgrade v0.2.0 -> v0.3.0
	up, err := u.UpdateToTag(context.Background(), "v0.3.0")
	if err != nil || !up.Updated || up.LatestVersion != "v0.3.0" {
		t.Fatalf("upgrade failed: res=%+v err=%v", up, err)
	}
	got, _ := os.ReadFile(exePath)
	if string(got) != "bin-v0.3.0" {
		t.Fatalf("upgraded binary = %q, want bin-v0.3.0", string(got))
	}

	// Rollback v0.3.0 -> v0.2.0
	u.CurrentVersion = "v0.3.0"
	rb, err := u.UpdateToTag(context.Background(), "v0.2.0")
	if err != nil || !rb.Updated || rb.LatestVersion != "v0.2.0" {
		t.Fatalf("rollback failed: res=%+v err=%v", rb, err)
	}
	got, _ = os.ReadFile(exePath)
	if string(got) != "bin-v0.2.0" {
		t.Fatalf("rolled-back binary = %q, want bin-v0.2.0", string(got))
	}
}

func TestDownloadSizeLimitEnforced(t *testing.T) {
	asset, err := releaseAssetName("stream-cab-daemon", runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skip(err.Error())
	}
	payload := []byte("0123456789ABCDEF0123456789ABCDEF")
	sum := sha256.Sum256(payload)
	checksumLine := hex.EncodeToString(sum[:]) + "  " + asset + "\n"

	for _, chunked := range []bool{false, true} {
		name := "content_length"
		if chunked {
			name = "unknown_length"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			exePath := filepath.Join(dir, "stream-cab-daemon")
			if err := os.WriteFile(exePath, []byte("orig"), 0o755); err != nil {
				t.Fatal(err)
			}
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/kevinmost/stream-cab/releases/tags/v0.2.0":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"tag_name": "v0.2.0",
						"assets": []map[string]any{
							{"name": asset, "browser_download_url": srv.URL + "/dl/" + asset},
							{"name": "checksums.txt", "browser_download_url": srv.URL + "/dl/checksums.txt"},
						},
					})
				case "/dl/" + asset:
					if chunked {
						fl, _ := w.(http.Flusher)
						_, _ = w.Write(payload[:16])
						if fl != nil {
							fl.Flush()
						}
						_, _ = w.Write(payload[16:])
						return
					}
					_, _ = w.Write(payload)
				case "/dl/checksums.txt":
					_, _ = w.Write([]byte(checksumLine))
				}
			}))
			defer srv.Close()

			u := &Updater{
				Repo:             "kevinmost/stream-cab",
				CurrentVersion:   "v0.1.0",
				ExecutablePath:   exePath,
				APIBaseURL:       srv.URL,
				HTTPClient:       srv.Client(),
				MaxDownloadBytes: 16,
			}
			if _, err := u.UpdateToTag(context.Background(), "v0.2.0"); err == nil {
				t.Fatal("expected size limit error")
			}
			got, _ := os.ReadFile(exePath)
			if string(got) != "orig" {
				t.Fatalf("original binary modified: %q", string(got))
			}
			if _, err := os.Stat(exePath + ".new"); !os.IsNotExist(err) {
				t.Fatalf("expected temp .new file deleted, err=%v", err)
			}
		})
	}
}

func TestInvalidRepoRejected(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.NotFound(w, r)
	}))
	defer srv.Close()

	for _, bad := range []string{"", "evil", "../a/b", "a/b/c", "owner/repo with space", "a/../b"} {
		u := &Updater{Repo: bad, CurrentVersion: "v0.1.0", APIBaseURL: srv.URL, HTTPClient: srv.Client()}
		if _, err := u.FetchLatestTag(context.Background()); err == nil {
			t.Fatalf("FetchLatestTag accepted bad repo %q", bad)
		}
		if _, err := u.CheckAndUpdate(context.Background()); err == nil {
			t.Fatalf("CheckAndUpdate accepted bad repo %q", bad)
		}
		if _, err := u.UpdateToTag(context.Background(), "v0.2.0"); err == nil {
			t.Fatalf("UpdateToTag accepted bad repo %q", bad)
		}
	}
	if hits != 0 {
		t.Fatalf("expected 0 HTTP hits for invalid repos, got %d", hits)
	}
}

func TestPendingUpdateConfirmAndRollbackLifecycle(t *testing.T) {
	asset, err := releaseAssetName("stream-cab-daemon", runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skip(err.Error())
	}
	dir := t.TempDir()
	exePath := filepath.Join(dir, "stream-cab-daemon")
	if err := os.WriteFile(exePath, []byte("bin-v0.1.0"), 0o755); err != nil {
		t.Fatal(err)
	}

	makePayload := func(s string) ([]byte, string) {
		b := []byte(s)
		sum := sha256.Sum256(b)
		return b, hex.EncodeToString(sum[:]) + "  " + asset + "\n"
	}
	v2Bytes, v2Sum := makePayload("bin-v0.2.0")
	v3Bytes, v3Sum := makePayload("bin-v0.3.0")

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/kevinmost/stream-cab/releases/tags/v0.2.0":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.2.0",
				"assets": []map[string]any{
					{"name": asset, "browser_download_url": srv.URL + "/dl/v2/" + asset},
					{"name": "checksums.txt", "browser_download_url": srv.URL + "/dl/v2/checksums.txt"},
				},
			})
		case "/repos/kevinmost/stream-cab/releases/tags/v0.3.0":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.3.0",
				"assets": []map[string]any{
					{"name": asset, "browser_download_url": srv.URL + "/dl/v3/" + asset},
					{"name": "checksums.txt", "browser_download_url": srv.URL + "/dl/v3/checksums.txt"},
				},
			})
		case "/dl/v2/" + asset:
			_, _ = w.Write(v2Bytes)
		case "/dl/v2/checksums.txt":
			_, _ = w.Write([]byte(v2Sum))
		case "/dl/v3/" + asset:
			_, _ = w.Write(v3Bytes)
		case "/dl/v3/checksums.txt":
			_, _ = w.Write([]byte(v3Sum))
		}
	}))
	defer srv.Close()

	u := &Updater{
		Repo:           "kevinmost/stream-cab",
		CurrentVersion: "v0.1.0",
		ExecutablePath: exePath,
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
	}
	if _, err := u.UpdateToTag(context.Background(), "v0.2.0"); err != nil {
		t.Fatalf("UpdateToTag v0.2.0: %v", err)
	}
	if !HasPendingUpdate(exePath) {
		t.Fatal("expected pending update after swap")
	}

	// Startup checks: attempts 1 and 2 proceed; 3rd rolls back.
	for i := 1; i <= 2; i++ {
		rb, _, err := BeginStartupCheck(exePath, 2)
		if err != nil || rb {
			t.Fatalf("attempt %d: rolledBack=%v err=%v", i, rb, err)
		}
	}
	rb, badVer, err := BeginStartupCheck(exePath, 2)
	if err != nil || !rb || badVer != "v0.2.0" {
		t.Fatalf("attempt 3: rolledBack=%v badVer=%q err=%v", rb, badVer, err)
	}
	got, _ := os.ReadFile(exePath)
	if string(got) != "bin-v0.1.0" {
		t.Fatalf("restored binary = %q, want bin-v0.1.0", string(got))
	}
	if HasPendingUpdate(exePath) {
		t.Fatal("expected pending update cleared after rollback")
	}

	now := time.Now().UTC()
	if !IsRolledBackVersion(exePath, "v0.2.0", now) {
		t.Fatal("expected v0.2.0 blocked after rollback")
	}
	if IsRolledBackVersion(exePath, "v0.3.0", now) {
		t.Fatal("v0.3.0 must not be blocked")
	}
	if IsRolledBackVersion(exePath, "v0.2.0", now.Add(25*time.Hour)) {
		t.Fatal("v0.2.0 block should expire after 24h")
	}

	// Restored old binary confirming healthy cleans .failed but keeps .rolledback.json.
	ConfirmHealthy(exePath, "v0.1.0")
	if _, err := os.Stat(failedBinaryPath(exePath)); !os.IsNotExist(err) {
		t.Fatal("expected .failed removed on ConfirmHealthy")
	}
	if !IsRolledBackVersion(exePath, "v0.2.0", now) {
		t.Fatal("expected .rolledback.json preserved when old binary confirms healthy")
	}

	// Updating to v0.3.0 and confirming healthy clears everything including .rolledback.json.
	if _, err := u.UpdateToTag(context.Background(), "v0.3.0"); err != nil {
		t.Fatalf("UpdateToTag v0.3.0: %v", err)
	}
	ConfirmHealthy(exePath, "v0.3.0")
	for _, p := range []string{oldBinaryPath(exePath), failedBinaryPath(exePath), pendingMetaPath(exePath), rolledBackMetaPath(exePath)} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("expected artifact %s removed after healthy v0.3.0", p)
		}
	}
}

func TestDefaultReleasePublicKeyIsValid(t *testing.T) {
	pub := DefaultReleasePublicKey()
	if len(pub) != ed25519.PublicKeySize {
		t.Fatalf("DefaultReleasePublicKey len = %d, want %d", len(pub), ed25519.PublicKeySize)
	}
}

func TestVerifyChecksumSignatureModes(t *testing.T) {
	asset, err := releaseAssetName("stream-cab-daemon", runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skip(err.Error())
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("signed-binary-v0.2.0")
	sum := sha256.Sum256(payload)
	checksumBytes := []byte(hex.EncodeToString(sum[:]) + "  " + asset + "\n")
	goodSig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, checksumBytes)) + "\n"
	badSig := base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize)) + "\n"

	cases := []struct {
		name      string
		sigAsset  bool
		sigBody   string
		require   bool
		wantError bool
	}{
		{"valid_required", true, goodSig, true, false},
		{"bad_required", true, badSig, true, true},
		{"bad_warn_only", true, badSig, false, false},
		{"missing_required", false, "", true, true},
		{"missing_warn_only", false, "", false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			exePath := filepath.Join(dir, "stream-cab-daemon")
			if err := os.WriteFile(exePath, []byte("orig"), 0o755); err != nil {
				t.Fatal(err)
			}
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/kevinmost/stream-cab/releases/tags/v0.2.0":
					assets := []map[string]any{
						{"name": asset, "browser_download_url": srv.URL + "/dl/" + asset},
						{"name": "checksums.txt", "browser_download_url": srv.URL + "/dl/checksums.txt"},
					}
					if tc.sigAsset {
						assets = append(assets, map[string]any{
							"name":                 checksumSignatureAsset,
							"browser_download_url": srv.URL + "/dl/" + checksumSignatureAsset,
						})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v0.2.0", "assets": assets})
				case "/dl/" + asset:
					_, _ = w.Write(payload)
				case "/dl/checksums.txt":
					_, _ = w.Write(checksumBytes)
				case "/dl/" + checksumSignatureAsset:
					_, _ = w.Write([]byte(tc.sigBody))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			u := &Updater{
				Repo:             "kevinmost/stream-cab",
				CurrentVersion:   "v0.1.0",
				ExecutablePath:   exePath,
				APIBaseURL:       srv.URL,
				HTTPClient:       srv.Client(),
				PublicKey:        pub,
				RequireSignature: tc.require,
			}
			res, err := u.UpdateToTag(context.Background(), "v0.2.0")
			if tc.wantError {
				if err == nil {
					t.Fatalf("expected error, got nil (res=%+v)", res)
				}
				return
			}
			if err != nil || !res.Updated {
				t.Fatalf("UpdateToTag = (%+v, %v), want updated without error", res, err)
			}
		})
	}
}
