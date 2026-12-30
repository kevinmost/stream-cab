package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/secrets"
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

func TestInstallerArgs(t *testing.T) {
	cases := []struct {
		exe  string
		args []string
		want bool
	}{
		{"/downloads/install-daemon.exe", nil, true},
		{"/downloads/Install-Daemon (1).exe", nil, true},
		{"/stream-cab/stream-cab-daemon.exe", nil, false},
		{"/stream-cab/stream-cab-daemon.exe", []string{"install"}, true},
		{"/downloads/install-daemon.exe", []string{"version"}, false},
	}
	for _, tc := range cases {
		if _, got := installerArgs(tc.exe, tc.args); got != tc.want {
			t.Errorf("installerArgs(%q, %v) = %v, want %v", tc.exe, tc.args, got, tc.want)
		}
	}
}

func TestPairWithServer(t *testing.T) {
	starts, finishes := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/daemon/v1/pair/start":
			starts++
			_ = json.NewEncoder(w).Encode(map[string]string{"code": fmt.Sprintf("CODE-000%d", starts), "secret": "s"})
		case "/daemon/v1/pair/finish":
			finishes++
			switch finishes {
			case 1:
				w.WriteHeader(http.StatusAccepted)
			case 2:
				w.WriteHeader(http.StatusBadGateway)
			case 3:
				w.WriteHeader(http.StatusGone)
			default:
				_ = json.NewEncoder(w).Encode(map[string]string{"cab_name": "PIU Cab", "cab_token": "tok-paired-123"})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var out strings.Builder
	got, err := pairWithServer(context.Background(), srv.URL, &out, time.Millisecond)
	if err != nil {
		t.Fatalf("pairWithServer: %v", err)
	}
	if got != (pairedCab{CabName: "PIU Cab", CabToken: "tok-paired-123"}) || starts != 2 {
		t.Fatalf("got %+v after %d codes", got, starts)
	}
	for _, code := range []string{"CODE-0001", "CODE-0002"} {
		if !strings.Contains(out.String(), code) {
			t.Errorf("output does not show %s", code)
		}
	}
}

func TestSaveCredentials(t *testing.T) {
	dir := t.TempDir()
	cfg := defaultDaemonConfig()
	cfg.DataDir = filepath.Join(dir, "data")
	cfg.ServerURL = "https://stream.cab"
	path := filepath.Join(dir, "daemon.json")
	if err := saveCredentials(cfg, path, "tok-paired-123"); err != nil {
		t.Fatalf("saveCredentials: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read daemon.json: %v", err)
	}
	var saved daemonConfig
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatalf("parse daemon.json: %v", err)
	}
	// On Windows the token goes into the DPAPI vault instead.
	want := "tok-paired-123"
	if secrets.NativeSupported() {
		want = ""
	}
	if saved.ServerURL != cfg.ServerURL || saved.CabToken != want {
		t.Fatalf("saved server %q and token %q", saved.ServerURL, saved.CabToken)
	}
}
