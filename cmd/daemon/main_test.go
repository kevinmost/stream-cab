package main

import "testing"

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
