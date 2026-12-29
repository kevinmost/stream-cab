package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/media"
	"github.com/kevinmost/stream-cab/internal/obs"
)

type fakeConfigurableOBS struct {
	*fakeOBS
	calls    chan string
	stopFail atomic.Bool
	applyRes obs.ConfigureDVRResult
	applyErr error
}

func (f *fakeConfigurableOBS) SetAutoStartRecording(on bool) {
	if on {
		f.calls <- "auto on"
	} else {
		f.calls <- "auto off"
	}
}
func (f *fakeConfigurableOBS) SetTargetChunkMinutes(int) {}
func (f *fakeConfigurableOBS) ApplySplitMinutes(_ context.Context, _ int) error {
	f.calls <- "split"
	return nil
}
func (f *fakeConfigurableOBS) ApplyRecommendedSettings(context.Context) (obs.ConfigureDVRResult, error) {
	return f.applyRes, f.applyErr
}
func (f *fakeConfigurableOBS) StopRecord(context.Context) (string, error) {
	var err error
	if f.stopFail.Load() {
		err = errors.New("busy")
	}
	f.calls <- "stop"
	return "", err
}

func (f *fakeConfigurableOBS) expect(t *testing.T, want ...string) {
	t.Helper()
	for _, w := range want {
		select {
		case got := <-f.calls:
			if got != w {
				t.Fatalf("call = %q, want %q", got, w)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("no %q call", w)
		}
	}
	select {
	case got := <-f.calls:
		t.Fatalf("unexpected call %q", got)
	case <-time.After(30 * time.Millisecond):
	}
}

func newControlDaemon(t *testing.T, dataDir string, dvr *media.DVRManager, o OBSController, usage func(string) (media.DiskUsage, error), url string) *Daemon {
	t.Helper()
	return New(Config{ServerURL: url, CabToken: "tok", DataDir: dataDir, DiskUsage: usage}, o, dvr, nil)
}

func TestRemoteSettingsApplyOnceAndSurviveRestart(t *testing.T) {
	dvr, _, _, _ := newTestDVR(t, "")
	dir := t.TempDir()
	fake := &fakeConfigurableOBS{fakeOBS: newFakeOBS(obs.Status{Connected: true, ProfileChecked: true, RecordingActive: true}), calls: make(chan string, 20)}
	d := newControlDaemon(t, dir, dvr, fake, nil, "")
	ctx := context.Background()

	d.applyRemoteSettings(ctx, heartbeatResponse{})
	fake.expect(t)
	if _, err := os.Stat(d.remoteSettingsPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unset settings were saved")
	}

	fake.stopFail.Store(true)
	off := heartbeatResponse{LiveRetentionHours: 3, KeepRecording: new(false)}
	d.applyRemoteSettings(ctx, off)
	fake.expect(t, "auto off", "stop")
	fake.stopFail.Store(false)
	d.applyRemoteSettings(ctx, off) // tries again after the failure
	fake.expect(t, "stop")
	d.applyRemoteSettings(ctx, off) // and leaves recordings that someone starts in OBS alone
	fake.expect(t)
	if dvr.ConfiguredRetention() != 3*time.Hour {
		t.Fatalf("retention = %s", dvr.ConfiguredRetention())
	}

	off.SplitMinutes = 10
	d.applyRemoteSettings(ctx, off)
	fake.expect(t, "split")
	if d.splitInterval() != 10*time.Minute {
		t.Fatalf("split interval = %s", d.splitInterval())
	}

	dvr2, _, _, _ := newTestDVR(t, "")
	d2 := newControlDaemon(t, dir, dvr2, fake, nil, "")
	fake.expect(t, "auto off")
	if dvr2.ConfiguredRetention() != 3*time.Hour || d2.splitInterval() != 10*time.Minute || d2.cabReport(obs.Status{}).KeepRecording {
		t.Fatal("settings were lost by a restart")
	}
	d2.applyRemoteSettings(ctx, heartbeatResponse{LiveRetentionHours: 3, SplitMinutes: 10, KeepRecording: new(true)})
	fake.expect(t, "auto on")
}

func TestLowDiskShortensLiveViewOnly(t *testing.T) {
	const gb = 1 << 30
	dvr, dvrDir, clipsDir, _ := newTestDVR(t, "")
	now := time.Now()
	// No ffprobe here, so there is no rate, and a full disk goes straight to one hour.
	write := func(dir, name string, age time.Duration) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, make([]byte, 1000), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
		return p
	}
	old, recent := write(dvrDir, "old.mkv", 3*time.Hour), write(dvrDir, "recent.mkv", 30*time.Minute)
	clip := write(clipsDir, "clip.mp4", 20*time.Hour)
	free := int64(50 * gb)
	d := newControlDaemon(t, t.TempDir(), dvr, newFakeOBS(obs.Status{}), func(string) (media.DiskUsage, error) {
		return media.DiskUsage{Volume: "c", FreeBytes: free, TotalBytes: 100 * gb}, nil
	}, "")
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }

	d.pruneDVRChunks()
	if st := d.storage; st.LowSpace || st.AutoSavePaused || !st.SameDrive || st.LiveHours != 6 || st.RecordingsBytes != 2000 || st.ClipsBytes != 1000 {
		t.Fatalf("with space: %+v", st)
	}
	free = 5 * gb
	d.pruneDVRChunks()
	if st := d.storage; !st.LowSpace || !st.AutoSavePaused || st.LiveHours != 1 {
		t.Fatalf("without space: %+v", st)
	}
	if exists(old) || !exists(recent) || !exists(clip) {
		t.Fatal("deleted the wrong files")
	}
	free = 50 * gb
	d.updateStorage(context.Background())
	if st := d.storage; st.LowSpace || st.AutoSavePaused || dvr.Retention() != 6*time.Hour {
		t.Fatalf("after recovery: %+v", st)
	}
}

func TestReconcileClipsDeletesOnlyWhatTheServerNames(t *testing.T) {
	dvr, _, clipsDir, _ := newTestDVR(t, "")
	old := time.Now().Add(-time.Hour)
	for _, n := range []string{"a.mp4", "a.jpg", "b.mp4", "busy.mp4"} {
		p := filepath.Join(clipsDir, n)
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	status := http.StatusInternalServerError
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ClipIDs []string `json:"clip_ids"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.ClipIDs) != 3 {
			t.Errorf("clip_ids = %v", req.ClipIDs)
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"delete": []string{"a", "busy"}})
	}))
	defer srv.Close()
	d := newControlDaemon(t, t.TempDir(), dvr, nil, nil, srv.URL)
	d.uploadingClips["busy"] = 1
	names := func() (out []string) {
		entries, _ := os.ReadDir(clipsDir)
		for _, e := range entries {
			out = append(out, e.Name())
		}
		return out
	}
	if err := d.reconcileClips(context.Background()); err == nil || len(names()) != 4 {
		t.Fatalf("a server error must delete nothing: %v %v", err, names())
	}
	status = http.StatusOK
	if err := d.reconcileClips(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := names(); !slices.Equal(got, []string{"b.mp4", "busy.mp4"}) {
		t.Fatalf("left = %v", got)
	}
}

func TestConfigureOBSCommand(t *testing.T) {
	reports := make(chan map[string]any, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		reports <- body
	}))
	defer srv.Close()
	fake := &fakeConfigurableOBS{fakeOBS: newFakeOBS(obs.Status{Connected: true}), calls: make(chan string, 5)}
	d := newControlDaemon(t, t.TempDir(), nil, fake, nil, srv.URL)
	run := func() (any, any) {
		d.executeCommand(context.Background(), cloudstore.Command{ID: "x", Type: configureOBSCommandType})
		<-reports
		last := <-reports
		return last["status"], last["status_detail"]
	}
	fake.applyRes = obs.ConfigureDVRResult{Applied: make([]obs.ProfileChange, 2), RequiresOBSRestart: true}
	if status, detail := run(); status != "done" || detail != "Changed 2 OBS settings. Now restart OBS on the cab PC to finish." {
		t.Fatalf("%v %v", status, detail)
	}
	fake.applyErr = errors.New("OBS said no")
	if status, detail := run(); status != "failed" || detail != "OBS said no" {
		t.Fatalf("%v %v", status, detail)
	}
}

func TestLaunchRestartOBSAndInstallFFmpegCommands(t *testing.T) {
	reports := make(chan map[string]any, 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		reports <- body
	}))
	defer srv.Close()

	dvr, _, _, _ := newTestDVR(t, "")
	ffOK := false
	d := New(Config{
		ServerURL: srv.URL,
		CabToken:  "tok",
		DataDir:   t.TempDir(),
		CheckFFmpeg: func() (bool, bool) {
			return ffOK, true
		},
		InstallFFmpeg: func(context.Context) (string, string, error) {
			ffOK = true
			return "/bin/new-ffmpeg", "/bin/new-ffprobe", nil
		},
		LaunchOBS:  func(context.Context) error { return nil },
		RestartOBS: func(context.Context) error { return errors.New("OBS is currently live streaming") },
	}, newFakeOBS(obs.Status{State: obs.StateNotRunning, Detail: "closed", RestartRequired: true}), dvr, nil)

	rep := d.cabReport(obs.Status{State: obs.StateWebSocketDisabled, OBSRunning: true, Detail: "ws off", RestartRequired: true})
	if rep.OBSState != cloudstore.OBSStateWebSocketDisabled || !rep.OBSRunning || !rep.OBSRestartRequired || rep.FFmpegAvailable || !rep.WingetAvailable {
		t.Fatalf("unexpected initial cabReport: %+v", rep)
	}

	runCmd := func(typ string) (any, any) {
		d.executeCommand(context.Background(), cloudstore.Command{ID: "cmd-" + typ, Type: typ})
		<-reports
		last := <-reports
		return last["status"], last["status_detail"]
	}
	if status, _ := runCmd(launchOBSCommandType); status != "done" {
		t.Fatalf("launch_obs status = %v, want done", status)
	}
	if status, detail := runCmd(restartOBSCommandType); status != "failed" || detail != "OBS is currently live streaming" {
		t.Fatalf("restart_obs = %v %v", status, detail)
	}
	if status, _ := runCmd(installFFmpegCommandType); status != "done" {
		t.Fatalf("install_ffmpeg status = %v, want done", status)
	}
	rep = d.cabReport(obs.Status{State: obs.StateConnected, Connected: true})
	if !rep.FFmpegAvailable || !rep.WingetAvailable {
		t.Fatalf("expected FFmpegAvailable=true after install_ffmpeg, got %+v", rep)
	}
}
