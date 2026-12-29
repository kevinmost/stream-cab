package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestValidateServerURL(t *testing.T) {
	cases := []struct {
		raw           string
		allowInsecure bool
		wantErr       bool
	}{
		{"https://stream.cab", false, false},
		{"http://localhost:8080", false, false},
		{"http://127.0.0.1:8080", false, false},
		{"http://[::1]:8080", false, false},
		{"http://stream.cab", false, true},
		{"http://192.168.1.50:8080", false, true},
		{"http://stream.cab", true, false},
		{"ftp://stream.cab", true, true},
		{"https://", false, true},
	}
	for _, tc := range cases {
		err := validateServerURL(tc.raw, tc.allowInsecure)
		if (err != nil) != tc.wantErr {
			t.Errorf("validateServerURL(%q, %v) err=%v, wantErr=%v", tc.raw, tc.allowInsecure, err, tc.wantErr)
		}
	}
}

func TestNewReleaseUpdaterRequiresSignature(t *testing.T) {
	u := newReleaseUpdater("kevinmost/stream-cab", "v0.6.48", "", nil)
	if !u.RequireSignature {
		t.Fatal("expected RequireSignature = true")
	}
	if u.AssetPrefix != "stream-cab-daemon" {
		t.Fatalf("AssetPrefix = %q, want stream-cab-daemon", u.AssetPrefix)
	}
	if u.Repo != "kevinmost/stream-cab" {
		t.Fatalf("Repo = %q, want kevinmost/stream-cab", u.Repo)
	}
}

func TestRunDaemonPair(t *testing.T) {
	var gotCode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/daemon/v1/pair" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Code string `json:"code"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		gotCode = req.Code
		_ = json.NewEncoder(w).Encode(map[string]any{
			"cab_id":    "piu-1",
			"cab_name":  "PIU Cab",
			"cab_token": "tok-paired-123",
		})
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "daemon.json")
	if err := runDaemonPair([]string{"-config", cfgPath, "-server-url", srv.URL, "-code", "cb-abcd-efgh", "-no-restart"}); err != nil {
		t.Fatalf("runDaemonPair: %v", err)
	}
	if gotCode != "CB-ABCD-EFGH" {
		t.Fatalf("sent code = %q, want CB-ABCD-EFGH", gotCode)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read daemon.json: %v", err)
	}
	var saved daemonConfig
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatalf("parse daemon.json: %v", err)
	}
	if saved.ServerURL != srv.URL {
		t.Fatalf("ServerURL = %q, want %q", saved.ServerURL, srv.URL)
	}
	// On non-Windows tests, token is saved in mode-0600 daemon.json; on Windows, in DPAPI vault.
	if saved.CabToken != "" && saved.CabToken != "tok-paired-123" {
		t.Fatalf("CabToken = %q, want tok-paired-123", saved.CabToken)
	}
}
