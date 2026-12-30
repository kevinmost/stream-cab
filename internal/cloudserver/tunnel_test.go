package cloudserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/daemon"
	"github.com/kevinmost/stream-cab/internal/logging"
	"github.com/kevinmost/stream-cab/internal/media"
	"github.com/kevinmost/stream-cab/internal/tunnel"
)

// tunnelEnv runs the server behind the production middleware so upgrades take the real path.
type tunnelEnv struct {
	*autoSaveTestEnv
	handler    http.Handler
	heartbeats atomic.Int64 // accepted or refused
	handshakes atomic.Int64
}

func newTunnelEnv(t *testing.T) *tunnelEnv {
	t.Helper()
	e := &tunnelEnv{autoSaveTestEnv: newAutoSaveTestEnv(t)}
	e.srv.cfg.IdlePollSec = 1
	e.srv.cfg.TunnelRecheck = 50 * time.Millisecond
	inner := logging.HTTPMiddleware(slog.New(slog.DiscardHandler), e.srv, e.srv.RecordHTTPError)
	e.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/daemon/v1/heartbeat":
			e.heartbeats.Add(1)
		case tunnel.Path:
			e.handshakes.Add(1)
		}
		inner.ServeHTTP(w, r)
	})
	t.Cleanup(e.srv.CloseTunnels)
	return e
}

func (e *tunnelEnv) serve(t *testing.T) string {
	t.Helper()
	ts := httptest.NewServer(e.handler)
	t.Cleanup(ts.Close)
	return ts.URL
}

// startDaemon runs a real daemon whose DVR directory is returned.
func startDaemon(t *testing.T, serverURL, token string) string {
	t.Helper()
	dvrDir, data := t.TempDir(), t.TempDir()
	logger := slog.New(slog.DiscardHandler)
	dvr := media.NewDVRManager(dvrDir, 6*time.Hour, filepath.Join(data, "clips"), filepath.Join(data, "sprites"),
		filepath.Join(data, "tmp"), filepath.Join(data, "tracked.json"), "no-ffmpeg", "no-ffprobe", logger)
	d := daemon.New(daemon.Config{ServerURL: serverURL, CabToken: token, DataDir: data, Logger: logger}, nil, dvr, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); d.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return dvrDir
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (e *tunnelEnv) connected() bool { return e.srv.tunnels.Connected(e.cab.ID) }

func (e *tunnelEnv) awaitHeartbeats(t *testing.T, what string) {
	t.Helper()
	start := e.heartbeats.Load()
	eventually(t, "heartbeats "+what, func() bool { return e.heartbeats.Load() >= start+2 })
}

func TestTunnelEndToEndWithRealDaemon(t *testing.T) {
	e := newTunnelEnv(t)
	dvrDir := startDaemon(t, e.serve(t), e.cabToken)
	eventually(t, "tunnel", e.connected)

	data := bytes.Repeat([]byte("0123456789abcdef"), 4<<20) // 64 MiB
	if err := os.WriteFile(filepath.Join(dvrDir, "rec.mkv"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := e.srv.OpenCabFile(t.Context(), e.cab.ID, tunnel.RootDVR, "rec.mkv", 7, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	head := make([]byte, 100)
	if _, err := io.ReadFull(f, head); err != nil {
		t.Fatal(err)
	}
	e.awaitHeartbeats(t, "during a transfer")
	rest, err := io.ReadAll(f)
	if err != nil || !bytes.Equal(append(head, rest...), data[7:]) {
		t.Fatalf("transfer: %d bytes, err %v", len(rest), err)
	}

	if err := os.WriteFile(filepath.Join(dvrDir, "private.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.OpenCabFile(t.Context(), e.cab.ID, tunnel.RootDVR, "private.txt", 0, 0); !errors.Is(err, tunnel.ErrFileNotFound) {
		t.Fatalf("non-video DVR file err = %v", err)
	}

	// The daemon reconnects by itself after the server drops it.
	before := e.handshakes.Load()
	e.srv.tunnels.Disconnect(e.cab.ID)
	eventually(t, "reconnect", func() bool { return e.handshakes.Load() > before && e.connected() })
}

func TestTunnelReconnectsAfterServerRestart(t *testing.T) {
	e := newTunnelEnv(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	first := &http.Server{Handler: e.handler}
	go func() { _ = first.Serve(ln) }()
	startDaemon(t, "http://"+addr, e.cabToken)
	eventually(t, "tunnel", e.connected)

	_ = first.Close()
	e.srv.tunnels.Disconnect(e.cab.ID) // hijacked connections outlive http.Server.Close
	time.Sleep(200 * time.Millisecond)
	if e.connected() {
		t.Fatal("connected while the server is down")
	}

	ln, err = net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	second := &http.Server{Handler: e.handler}
	go func() { _ = second.Serve(ln) }()
	t.Cleanup(func() { _ = second.Close() })
	eventually(t, "reconnect after restart", e.connected)
	e.awaitHeartbeats(t, "after restart")
}

func TestTunnelBadTokenKeepsHeartbeatPolling(t *testing.T) {
	e := newTunnelEnv(t)
	url := e.serve(t)
	for _, auth := range []string{"", "Bearer wrong", "Basic abc"} {
		req, _ := http.NewRequest(http.MethodGet, url+tunnel.Path, nil)
		req.Header.Set("Authorization", auth)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("auth %q = %d, want 401", auth, resp.StatusCode)
		}
	}
	startDaemon(t, url, "wrong")
	// The daemon polls every 10s after a refused heartbeat, so this waits for the second one.
	eventually(t, "heartbeats with a bad token", func() bool { return e.heartbeats.Load() >= 2 })
	if e.connected() {
		t.Fatal("connected with a bad token")
	}
}

func TestLowBitratePreviewSettingAndHeartbeatCompat(t *testing.T) {
	e := newTunnelEnv(t)
	path := "/api/arcades/club-piu/admin/cabs/piu-1"

	// Any arcade admin can toggle low_bitrate_preview.
	if code, out := e.putJSON(t, e.ownerCl, path, map[string]any{"low_bitrate_preview": true}); code != http.StatusOK {
		t.Fatalf("enable low_bitrate_preview = %d %v", code, out)
	}
	cab, err := e.store.GetCab(t.Context(), e.cab.ID)
	if err != nil || !cab.LowBitratePreview {
		t.Fatalf("stored cab = (%+v, %v), want LowBitratePreview=true", cab, err)
	}

	// Heartbeat returns low_bitrate_preview and keeps tunnel_enabled=true for v0.6.20 compatibility.
	req, _ := http.NewRequest(http.MethodPost, e.ts.URL+"/daemon/v1/heartbeat", bytes.NewBufferString(`{"obs_connected":true,"recording_active":true}`))
	req.Header.Set("Authorization", "Bearer "+e.cabToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var hb map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&hb); err != nil {
		t.Fatal(err)
	}
	if hb["low_bitrate_preview"] != true || hb["tunnel_enabled"] != true {
		t.Fatalf("heartbeat = %+v, want low_bitrate_preview=true and tunnel_enabled=true", hb)
	}
}

func TestTunnelLiveHLSAndClipStreamingEndToEnd(t *testing.T) {
	e := newTunnelEnv(t)
	url := e.serve(t)

	hlsDir := t.TempDir()
	spritesDir := t.TempDir()
	clipsDir := t.TempDir()

	initBytes := []byte("FTYP_MOOV_INIT_G1")
	seg0Bytes := []byte("MOOF_MDAT_SEG_0")
	seg1Bytes := []byte("MOOF_MDAT_SEG_1")
	spriteBytes := []byte("FILMSTRIP_JPEG_DATA")
	clipBytes := []byte("0123456789abcdefghijklmnopqrstuvwxyz")

	if err := os.WriteFile(filepath.Join(hlsDir, "init-g1.mp4"), initBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hlsDir, "seg-g1-000000.m4s"), seg0Bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hlsDir, "seg-g1-000001.m4s"), seg1Bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spritesDir, "chunk-1.jpg"), spriteBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clipsDir, "clip-tun-1.mp4"), clipBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	client := tunnel.NewClient(tunnel.ClientConfig{
		ServerURL: url,
		Token:     e.cabToken,
		Roots: map[string]tunnel.Root{
			tunnel.RootHLS:     {Dir: func() string { return hlsDir }},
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

	// Push timeline with chunk sprite and HLS generation.
	t0 := time.Now().UTC().Add(-20 * time.Second).Truncate(time.Second)
	tlBody, _ := json.Marshal(map[string]any{
		"chunks": []map[string]any{
			{
				"id":           "chunk-1",
				"filename":     "chunk-1.mkv",
				"start_time":   t0,
				"end_time":     t0.Add(10 * time.Second),
				"duration_sec": 10,
				"sprite_file":  "chunk-1.jpg",
				"sprite_cols":  10,
				"sprite_rows":  1,
			},
		},
		"hls_generations": []cloudstore.HLSGeneration{
			{ID: "g1", StartTime: t0, FirstSeq: 0, DurationsMs: []int{4000, 4050}},
		},
	})
	tlReq, _ := http.NewRequest(http.MethodPost, e.ts.URL+"/daemon/v1/dvr/timeline", bytes.NewReader(tlBody))
	tlReq.Header.Set("Authorization", "Bearer "+e.cabToken)
	tlReq.Header.Set("Content-Type", "application/json")
	tlResp, err := http.DefaultClient.Do(tlReq)
	if err != nil || tlResp.StatusCode != http.StatusOK {
		t.Fatalf("post timeline = (%v, %v)", tlResp, err)
	}
	_ = tlResp.Body.Close()

	// 1. Timeline response includes hls_playlist_url, hls_generations, and sprite_url.
	getTL, err := e.ownerCl.Get(e.ts.URL + "/api/arcades/club-piu/cabs/piu-1/dvr/timeline")
	if err != nil {
		t.Fatal(err)
	}
	var tlOut struct {
		HLSPlaylistURL string                     `json:"hls_playlist_url"`
		HLSGenerations []cloudstore.HLSGeneration `json:"hls_generations"`
		Chunks         []dvrChunkView             `json:"chunks"`
	}
	if err := json.NewDecoder(getTL.Body).Decode(&tlOut); err != nil {
		t.Fatal(err)
	}
	_ = getTL.Body.Close()
	if tlOut.HLSPlaylistURL != "/api/arcades/club-piu/cabs/piu-1/dvr/hls/playlist.m3u8" || len(tlOut.HLSGenerations) != 1 {
		t.Fatalf("timeline HLS fields unexpected: %+v", tlOut)
	}

	// 2. Playlist renders HLS v7 with EXT-X-MAP and no ENDLIST while recording.
	plResp, err := e.ownerCl.Get(e.ts.URL + tlOut.HLSPlaylistURL)
	if err != nil {
		t.Fatal(err)
	}
	plText, _ := io.ReadAll(plResp.Body)
	_ = plResp.Body.Close()
	if plResp.StatusCode != http.StatusOK || !strings.Contains(string(plText), `#EXT-X-MAP:URI="files/init-g1.mp4"`) ||
		!strings.Contains(string(plText), "files/seg-g1-000001.m4s") || strings.Contains(string(plText), "#EXT-X-ENDLIST") {
		t.Fatalf("playlist unexpected (%d):\n%s", plResp.StatusCode, string(plText))
	}

	// 3. HLS init, segment, and sprite stream over the tunnel (and unknown HLS files return 404).
	for _, tc := range []struct {
		path string
		want []byte
	}{
		{"/api/arcades/club-piu/cabs/piu-1/dvr/hls/files/init-g1.mp4", initBytes},
		{"/api/arcades/club-piu/cabs/piu-1/dvr/hls/files/seg-g1-000000.m4s", seg0Bytes},
		{tlOut.Chunks[0].SpriteURL, spriteBytes},
	} {
		r, err := e.ownerCl.Get(e.ts.URL + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusOK || !bytes.Equal(got, tc.want) {
			t.Fatalf("GET %s = (%d, %q), want (200, %q)", tc.path, r.StatusCode, got, tc.want)
		}
	}
	missResp, _ := e.ownerCl.Get(e.ts.URL + "/api/arcades/club-piu/cabs/piu-1/dvr/hls/files/seg-g1-000099.m4s")
	_ = missResp.Body.Close()
	if missResp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown HLS file status = %d, want 404", missResp.StatusCode)
	}

	// 4. Clip video streams with Range support and download disposition.
	now := time.Now().UTC()
	if err := e.store.CreateClip(t.Context(), cloudstore.Clip{
		ID:         "clip-tun-1",
		ArcadeSlug: "club-piu",
		CabID:      "piu-1",
		UserSub:    "sub-owner-a",
		Title:      "Tunnel Finals",
		Status:     cloudstore.ClipStatusReady,
		SizeBytes:  int64(len(clipBytes)),
		CreatedAt:  now,
		UpdatedAt:  now,
		ExpiresAt:  now.Add(24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	rangeReq, _ := http.NewRequest(http.MethodGet, e.ts.URL+"/api/arcades/club-piu/clips/clip-tun-1/video", nil)
	rangeReq.Header.Set("Range", "bytes=5-14")
	rangeResp, err := e.ownerCl.Do(rangeReq)
	if err != nil {
		t.Fatal(err)
	}
	gotRange, _ := io.ReadAll(rangeResp.Body)
	_ = rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusPartialContent || !bytes.Equal(gotRange, clipBytes[5:15]) {
		t.Fatalf("clip range GET = (%d, %q), want (206, %q)", rangeResp.StatusCode, gotRange, clipBytes[5:15])
	}

	// 4b. Clip thumbnail endpoint: auth checks, content type, cache header, and /me thumbnail_url.
	thumbBytes := []byte("fake-jpeg-thumb-data")
	if err := os.WriteFile(filepath.Join(clipsDir, "clip-tun-1.jpg"), thumbBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	thumbURL := e.ts.URL + "/api/arcades/club-piu/clips/clip-tun-1/thumbnail"
	thumbResp, err := e.ownerCl.Get(thumbURL)
	if err != nil {
		t.Fatal(err)
	}
	gotThumb, _ := io.ReadAll(thumbResp.Body)
	_ = thumbResp.Body.Close()
	if thumbResp.StatusCode != http.StatusOK || !bytes.Equal(gotThumb, thumbBytes) {
		t.Fatalf("thumbnail GET = (%d, %q), want (200, %q)", thumbResp.StatusCode, gotThumb, thumbBytes)
	}
	if ct := thumbResp.Header.Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("thumbnail Content-Type = %q, want image/jpeg", ct)
	}
	if cc := thumbResp.Header.Get("Cache-Control"); cc != "private, max-age=86400" {
		t.Fatalf("thumbnail Cache-Control = %q, want private, max-age=86400", cc)
	}
	// Other user gets 404.
	otherResp, err := e.aliceCl.Get(thumbURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = otherResp.Body.Close()
	if otherResp.StatusCode != http.StatusNotFound {
		t.Fatalf("other user thumbnail status = %d, want 404", otherResp.StatusCode)
	}
	// Unauthenticated gets 401.
	anonResp, err := http.Get(thumbURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = anonResp.Body.Close()
	if anonResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated thumbnail status = %d, want 401", anonResp.StatusCode)
	}
	// /me includes thumbnail_url for ready clips and omits it for non-ready clips.
	if err := e.store.CreateClip(t.Context(), cloudstore.Clip{
		ID:         "clip-queued-1",
		ArcadeSlug: "club-piu",
		CabID:      "piu-1",
		UserSub:    "sub-owner-a",
		Title:      "Queued",
		Status:     cloudstore.ClipStatusQueued,
		CreatedAt:  now,
		UpdatedAt:  now,
		ExpiresAt:  now.Add(24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	meResp, err := e.ownerCl.Get(e.ts.URL + "/api/arcades/club-piu/me")
	if err != nil {
		t.Fatal(err)
	}
	var mePayload struct {
		Clips []struct {
			ID           string `json:"id"`
			ThumbnailURL string `json:"thumbnail_url"`
		} `json:"clips"`
	}
	if err := json.NewDecoder(meResp.Body).Decode(&mePayload); err != nil {
		_ = meResp.Body.Close()
		t.Fatalf("decode /me: %v", err)
	}
	_ = meResp.Body.Close()
	wantThumbByID := map[string]string{
		"clip-tun-1":    "/api/arcades/club-piu/clips/clip-tun-1/thumbnail",
		"clip-queued-1": "",
	}
	for _, cl := range mePayload.Clips {
		if want, ok := wantThumbByID[cl.ID]; ok {
			if cl.ThumbnailURL != want {
				t.Fatalf("/me clip %s thumbnail_url = %q, want %q", cl.ID, cl.ThumbnailURL, want)
			}
			delete(wantThumbByID, cl.ID)
		}
	}
	if len(wantThumbByID) != 0 {
		t.Fatalf("missing clips in /me response: %+v", wantThumbByID)
	}

	// 5. Uncached clip returns 503 when cab tunnel is offline.
	cancel()
	<-done
	eventually(t, "tunnel offline", func() bool { return !e.connected() })
	if err := e.store.CreateClip(t.Context(), cloudstore.Clip{
		ID:         "clip-uncached",
		ArcadeSlug: "club-piu",
		CabID:      "piu-1",
		UserSub:    "sub-owner-a",
		Title:      "Offline Clip",
		Status:     cloudstore.ClipStatusReady,
		CreatedAt:  now,
		UpdatedAt:  now,
		ExpiresAt:  now.Add(24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	offResp, err := e.ownerCl.Get(e.ts.URL + "/api/arcades/club-piu/clips/clip-uncached/video")
	if err != nil {
		t.Fatal(err)
	}
	_ = offResp.Body.Close()
	if offResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("offline clip status = %d, want 503", offResp.StatusCode)
	}
}

// racingStore runs hook once, after GetCab has loaded a cab and before it returns, so the caller
// carries on with a stale copy.
type racingStore struct {
	cloudstore.Store
	hook atomic.Pointer[func()]
}

func (s *racingStore) GetCab(ctx context.Context, cabID string) (cloudstore.Cab, error) {
	cab, err := s.Store.GetCab(ctx, cabID)
	if hook := s.hook.Swap(nil); hook != nil {
		(*hook)()
	}
	return cab, err
}

func TestAdminSavesDoNotRestoreStaleCab(t *testing.T) {
	const path = "/api/arcades/club-piu/admin/cabs/piu-1"
	const rotatedHash = "rotated-elsewhere"
	setSwitch := func(on bool) func(*testing.T, *autoSaveTestEnv) {
		return func(t *testing.T, e *autoSaveTestEnv) {
			if err := e.store.UpdateCabSettings(t.Context(), e.cab.ID, cloudstore.CabSettings{LowBitratePreview: &on}); err != nil {
				t.Error(err)
			}
		}
	}
	rotate := func(t *testing.T, e *autoSaveTestEnv) {
		if err := e.store.SetCabTokenHash(t.Context(), e.cab.ID, rotatedHash); err != nil {
			t.Error(err)
		}
	}
	remove := func(t *testing.T, e *autoSaveTestEnv) {
		if err := e.store.DeleteCab(t.Context(), e.cab.ID); err != nil {
			t.Error(err)
		}
	}
	for _, tc := range []struct {
		name       string
		method     string
		path       string
		initial    bool
		meanwhile  func(*testing.T, *autoSaveTestEnv)
		wantStatus int
		wantTunnel bool
	}{
		{"rename while switched off", http.MethodPut, path, true, setSwitch(false), http.StatusOK, false},
		{"rename while switched on", http.MethodPut, path, false, setSwitch(true), http.StatusOK, true},
		{"rotate while switched off", http.MethodPost, path + "/rotate-token", true, setSwitch(false), http.StatusOK, false},
		{"rotate while switched on", http.MethodPost, path + "/rotate-token", false, setSwitch(true), http.StatusOK, true},
		{"rename while token rotated", http.MethodPut, path, true, rotate, http.StatusOK, true},
		{"rename while deleted", http.MethodPut, path, true, remove, http.StatusNotFound, false},
		{"rotate while deleted", http.MethodPost, path + "/rotate-token", true, remove, http.StatusNotFound, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newAutoSaveTestEnv(t)
			setSwitch(tc.initial)(t, e)
			racing := &racingStore{Store: e.store}
			hook := func() { tc.meanwhile(t, e) }
			racing.hook.Store(&hook)
			e.srv.store = racing

			req, _ := http.NewRequest(tc.method, e.ts.URL+tc.path, bytes.NewBufferString(`{"name":"Renamed"}`))
			resp, err := e.ownerCl.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var out struct {
				Cab      cloudstore.Cab `json:"cab"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				t.Fatal(err)
			}
			if racing.hook.Load() != nil {
				t.Fatal("the concurrent change never ran")
			}
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			cab, err := e.store.GetCab(t.Context(), e.cab.ID)
			if tc.wantStatus == http.StatusNotFound {
				if !errors.Is(err, cloudstore.ErrNotFound) {
					t.Fatalf("deleted cab came back: (%+v, %v)", cab, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cab.LowBitratePreview != tc.wantTunnel {
				t.Errorf("low_bitrate_preview = %v, want %v", cab.LowBitratePreview, tc.wantTunnel)
			}

			wantHash := e.cab.DaemonTokenHash
			if tc.method == http.MethodPost {
				// A token that no PC has, until one pairs.
				if cab.DaemonTokenHash == wantHash {
					t.Error("rotating did not change the token")
				}
				return
			} else {
				if tc.name == "rename while token rotated" {
					wantHash = rotatedHash
				}
				if cab.Name != "Renamed" || out.Cab.Name != "Renamed" || out.Cab.LowBitratePreview != tc.wantTunnel {
					t.Errorf("stored name %q, response %+v", cab.Name, out.Cab)
				}
			}
			if cab.DaemonTokenHash != wantHash {
				t.Errorf("token hash = %q, want %q", cab.DaemonTokenHash, wantHash)
			}
		})
	}
}

func TestTunnelDroppedWhenTokenRevoked(t *testing.T) {
	admin := func(method, path string) func(*testing.T, *tunnelEnv) {
		return func(t *testing.T, e *tunnelEnv) {
			req, _ := http.NewRequest(method, e.ts.URL+path, bytes.NewBufferString("{}"))
			resp, err := e.ownerCl.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s %s = %d", method, path, resp.StatusCode)
			}
		}
	}
	for _, tc := range []struct {
		name    string
		recheck time.Duration
		revoke  func(*testing.T, *tunnelEnv)
	}{
		// An hour-long recheck proves the admin action itself drops the tunnel.
		{"rotate", time.Hour, admin(http.MethodPost, "/api/arcades/club-piu/admin/cabs/piu-1/rotate-token")},
		{"delete cab", time.Hour, admin(http.MethodDelete, "/api/arcades/club-piu/admin/cabs/piu-1")},
		{"delete arcade", time.Hour, admin(http.MethodDelete, "/api/platform/arcades/club-piu")},
		{"changed by another instance", 50 * time.Millisecond, func(t *testing.T, e *tunnelEnv) {
			cab := e.cab
			cab.DaemonTokenHash = "different"
			if err := e.store.UpsertCab(t.Context(), cab); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTunnelEnv(t)
			e.srv.cfg.TunnelRecheck = tc.recheck
			startDaemon(t, e.serve(t), e.cabToken)
			eventually(t, "tunnel", e.connected)
			before := e.handshakes.Load()
			tc.revoke(t, e)
			eventually(t, "drop", func() bool { return !e.connected() })
			eventually(t, "refused reconnect", func() bool { return e.handshakes.Load() > before })
			time.Sleep(100 * time.Millisecond)
			if e.connected() {
				t.Fatal("revoked token reconnected")
			}
		})
	}
}
