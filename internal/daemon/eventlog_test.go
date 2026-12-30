package daemon

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/events"
	"github.com/kevinmost/stream-cab/internal/media"
	"github.com/kevinmost/stream-cab/internal/obs"
)

// logHarness is a cab with a diagnostic log, and a server that takes it.
type logHarness struct {
	dir   string
	store *events.Store
	rec   *events.Recorder
	srv   *httptest.Server

	mu       sync.Mutex
	status   int // the answer to an upload, or 0 for OK
	batches  [][]events.Event
	cmdIDs   []string
	reports  []map[string]any
	claim    clipClaimResponse
	jobClaim claimResponse
}

func newLogHarness(t *testing.T) *logHarness {
	t.Helper()
	h := &logHarness{dir: t.TempDir()}
	h.open(t)
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		switch {
		case r.URL.Path == "/daemon/v1/events":
			if h.status != 0 {
				w.WriteHeader(h.status)
				return
			}
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Errorf("upload is not gzip: %v", err)
				return
			}
			var body struct {
				CommandID string         `json:"cmd_id"`
				Events    []events.Event `json:"events"`
			}
			if err := json.NewDecoder(gz).Decode(&body); err != nil {
				t.Errorf("decode upload: %v", err)
			}
			h.batches = append(h.batches, body.Events)
			h.cmdIDs = append(h.cmdIDs, body.CommandID)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "kept": len(body.Events)})
		case strings.HasSuffix(r.URL.Path, "/claim"):
			if strings.Contains(r.URL.Path, "/jobs/") {
				_ = json.NewEncoder(w).Encode(h.jobClaim)
				return
			}
			_ = json.NewEncoder(w).Encode(h.claim)
		default:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			h.reports = append(h.reports, body)
		}
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *logHarness) open(t *testing.T) {
	t.Helper()
	store, err := events.OpenStore(events.StoreConfig{Dir: filepath.Join(h.dir, "events")})
	if err != nil {
		t.Fatal(err)
	}
	h.store = store
	h.rec = events.NewRecorder(events.Options{Source: events.SourceCab, Version: "v0.7.0",
		Write: func(evs []events.Event) error { _, err := store.Append(evs); return err }})
	t.Cleanup(h.rec.Close)
}

func (h *logHarness) daemon(obsCtrl OBSController, dvr *media.DVRManager) *Daemon {
	d := New(Config{
		ServerURL: h.srv.URL, CabToken: "tok", HTTPClient: h.srv.Client(), DataDir: h.dir,
		Events: h.rec, EventStore: h.store,
		Logger: slog.New(events.NewHandler(slog.DiscardHandler, h.rec)),
	}, obsCtrl, dvr, nil)
	d.logUpload.retryBase = time.Millisecond
	return d
}

// uploaded returns the kinds of the events that the server got since the last call.
func (h *logHarness) uploaded() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var kinds []string
	for _, batch := range h.batches {
		for _, ev := range batch {
			kinds = append(kinds, ev.Kind)
		}
	}
	h.batches = nil
	return kinds
}

// local returns what is in the cab's own log.
func (h *logHarness) local(t *testing.T) []events.Event {
	t.Helper()
	h.rec.Flush()
	var all []events.Event
	for cur := (events.Cursor{}); ; {
		evs, next, err := h.store.Next(cur, 100)
		if err != nil {
			t.Fatal(err)
		}
		if next == cur {
			return all
		}
		all, cur = append(all, evs...), next
	}
}

func ofKind(evs []events.Event, kind string) []events.Event {
	return slices.DeleteFunc(slices.Clone(evs), func(ev events.Event) bool { return ev.Kind != kind })
}

func TestLogUploadFollowsSwitch(t *testing.T) {
	h := newLogHarness(t)
	d := h.daemon(newFakeOBS(obs.Status{}), nil)
	ctx := context.Background()
	on, off := true, false
	upload := func(want ...string) {
		t.Helper()
		h.rec.Flush()
		if err := d.logUpload.uploadNew(ctx); err != nil {
			t.Fatal(err)
		}
		if got := h.uploaded(); !slices.Equal(got, want) {
			t.Fatalf("uploaded %v, want %v", got, want)
		}
	}

	h.rec.Record(events.DaemonStarted, nil)
	upload() // Off until an admin turns it on.
	d.logUpload.set(nil, nil)
	upload()

	d.logUpload.set(&on, nil)
	upload(events.SettingChanged) // Not the event from before.
	h.rec.Record(events.RecordingState, events.F{"on": true})
	upload(events.RecordingState)
	upload()

	// Uploading goes on where it stopped after a restart.
	h.rec.Record(events.RecordingState, events.F{"on": false})
	h.rec.Close()
	h.open(t)
	d = h.daemon(newFakeOBS(obs.Status{}), nil)
	upload(events.RecordingState)

	// Only what the super-admin asked for is sent.
	d.logUpload.set(&on, events.Levels{events.AreaRecording: events.LevelErrors, events.AreaConnection: events.LevelOff})
	h.rec.Record(events.RecordingState, events.F{"on": true})
	h.rec.Record(events.DaemonStopping, events.F{"reason": "shutdown"})
	h.rec.Record(events.DiskState, events.F{"low_space": true})
	upload(events.DiskState)

	d.logUpload.set(&off, nil)
	h.rec.Record(events.DiskState, events.F{"low_space": false})
	upload()
	d.logUpload.set(&on, nil)
	upload(events.SettingChanged)
	if n := len(ofKind(h.local(t), events.DiskState)); n != 2 {
		t.Fatalf("%d disk events in the cab's own log, want 2", n)
	}
}

func TestLogUploadRetriesAndSkips(t *testing.T) {
	h := newLogHarness(t)
	d := h.daemon(newFakeOBS(obs.Status{}), nil)
	on := true
	d.logUpload.set(&on, nil)
	h.rec.Flush()
	for _, tc := range []struct {
		status int
		fails  bool
	}{{http.StatusInternalServerError, true}, {http.StatusForbidden, true}, {http.StatusBadGateway, true}} {
		h.status = tc.status
		if err := d.logUpload.uploadNew(context.Background()); (err != nil) != tc.fails {
			t.Fatalf("HTTP %d: err = %v", tc.status, err)
		}
	}
	h.status = 0
	if err := d.logUpload.uploadNew(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := h.uploaded(); !slices.Equal(got, []string{events.SettingChanged}) {
		t.Fatalf("after failures: uploaded %v", got)
	}

	// A batch that the server will never take must not hold up the next one.
	h.rec.Record(events.DiskState, nil)
	h.rec.Flush()
	h.status = http.StatusBadRequest
	if err := d.logUpload.uploadNew(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.status = 0
	h.rec.Record(events.RecordingState, events.F{"on": true})
	h.rec.Flush()
	if err := d.logUpload.uploadNew(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := h.uploaded(); !slices.Equal(got, []string{events.RecordingState}) {
		t.Fatalf("after a rejected batch: uploaded %v", got)
	}
}

func TestSendRecentLogsWithUploadOff(t *testing.T) {
	h := newLogHarness(t)
	d := h.daemon(newFakeOBS(obs.Status{}), nil)
	h.rec.Record(events.DaemonStarted, nil)
	h.rec.Record(events.RecordingState, events.F{"on": true})
	d.executeCommand(context.Background(), cloudstore.Command{ID: "cmd-1", Type: sendLogsCommandType})
	if got := h.uploaded(); !slices.Equal(got, []string{events.DaemonStarted, events.RecordingState}) {
		t.Fatalf("uploaded %v", got)
	}
	if !slices.Equal(h.cmdIDs, []string{"cmd-1"}) {
		t.Fatalf("command IDs %v", h.cmdIDs)
	}
	last := h.reports[len(h.reports)-1]
	if last["status"] != "done" || last["status_detail"] != "Sent 2 log entries." {
		t.Fatalf("last report %v", last)
	}
	if d.logUpload.state.On {
		t.Fatal("sending once turned on uploading")
	}

	h.status = http.StatusForbidden
	d.executeCommand(context.Background(), cloudstore.Command{ID: "cmd-2", Type: sendLogsCommandType})
	if last := h.reports[len(h.reports)-1]; last["status"] != "failed" {
		t.Fatalf("last report %v", last)
	}
}

func TestClipLogExplainsWhereFootageCameFrom(t *testing.T) {
	const clipID = "11111111-2222-3333-4444-555555555555"
	end := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	run := func(t *testing.T, start, stop time.Time, chunks ...time.Time) (*logHarness, []events.Event) {
		t.Helper()
		h := newLogHarness(t)
		dvr, dvrDir, _, _ := newTestDVR(t, writeFakeFFmpeg(t, []byte("clip")))
		for i, chunkEnd := range chunks {
			writeFakeChunk(t, dvrDir, "2026-12-22 10-0"+string(rune('0'+i))+"-00.mkv", []byte("source"), chunkEnd)
		}
		h.claim = clipClaimResponse{ClipID: clipID, StartTime: start, EndTime: stop}
		d := h.daemon(newFakeOBS(obs.Status{Connected: true}), dvr)
		// The title is what must never be in the log.
		d.executeClip(context.Background(), cloudstore.Clip{ID: clipID, Title: "ALICE plays Secret Song", CreatedAt: time.Now().Add(-2 * time.Second)})
		evs := h.local(t)
		raw, _ := json.Marshal(evs)
		for _, private := range []string{"ALICE", "Secret", ".mkv", h.dir, dvrDir} {
			if bytes.Contains(raw, []byte(private)) {
				t.Fatalf("%q is in the log: %s", private, raw)
			}
		}
		return h, evs
	}

	t.Run("ready", func(t *testing.T) {
		_, evs := run(t, end.Add(-30*time.Second), end, end)
		claimed, source := ofKind(evs, events.ClipClaimed), ofKind(evs, events.ClipSource)
		slice, out := ofKind(evs, events.ClipSlice), ofKind(evs, events.ClipExtracted)
		if len(claimed) != 1 || len(source) != 1 || len(slice) != 1 || len(out) != 1 {
			t.Fatalf("logged %+v", evs)
		}
		if f := claimed[0].Fields; f["want_sec"] != 30.0 || f["waited_ms"].(float64) < 1000 {
			t.Fatalf("claimed %v", f)
		}
		if f := source[0].Fields; f["method"] != "recording" || f["chunks"] != 1.0 || f["footage_end"] != end.Format(time.RFC3339Nano) {
			t.Fatalf("source %v", f)
		}
		if f := slice[0].Fields; f["out_sec"].(float64)-f["in_sec"].(float64) != 30 {
			t.Fatalf("slice %v", f)
		}
	})
	for reason, tc := range map[string]struct {
		start, stop time.Time
		chunks      []time.Time
	}{
		"no_footage":          {end.Add(-30 * time.Second), end, nil},
		"footage_ends_early":  {end.Add(-30 * time.Second), end.Add(30 * time.Second), []time.Time{end}},
		"footage_starts_late": {end.Add(-20 * time.Minute), end.Add(-19 * time.Minute), []time.Time{end}},
	} {
		t.Run(reason, func(t *testing.T) {
			_, evs := run(t, tc.start, tc.stop, tc.chunks...)
			failed := ofKind(evs, events.ClipFailed)
			if len(failed) != 1 || failed[0].Fields["reason"] != reason || failed[0].Sev != events.SevError {
				t.Fatalf("logged %+v", evs)
			}
		})
	}
}

func TestRecordingLog(t *testing.T) {
	h := newLogHarness(t)
	dvr, dvrDir, _, _ := newTestDVR(t, writeFakeFFmpeg(t, []byte("x")))
	d := h.daemon(newFakeOBS(obs.Status{Connected: true}), dvr)
	now := time.Now().UTC().Truncate(time.Second)
	chunk := func(id string, end time.Time, sec float64) media.DVRChunk {
		return media.DVRChunk{ID: id, StartTime: end.Add(-time.Duration(sec * float64(time.Second))), EndTime: end, DurationSec: sec, SizeBytes: 5}
	}
	old, first := chunk("old", now.Add(-3*time.Hour), 300), chunk("a", now.Add(-20*time.Minute), 300)
	d.logNewChunks([]media.DVRChunk{old, first}, now)
	late := chunk("b", now.Add(-14*time.Minute), 300)      // one minute is missing
	double := chunk("c", now.Add(-10*time.Minute), 4*60+3) // three seconds are in both files
	d.logNewChunks([]media.DVRChunk{old, first, late, double}, now)
	d.logNewChunks([]media.DVRChunk{first, late, double}, now)
	saved := ofKind(h.local(t), events.ChunkSaved)
	if len(saved) != 3 || saved[1].Fields["gap_sec"] != 60.0 || saved[2].Fields["overlap_sec"] != 3.0 {
		t.Fatalf("logged %+v", saved)
	}

	// Videos that are not part of the recording are logged once, without their names.
	writeFakeChunk(t, dvrDir, "Replay ALICE.mkv", []byte("replay"), now)
	for range 2 {
		if _, err := dvr.ListChunks(context.Background(), ""); err != nil {
			t.Fatal(err)
		}
	}
	ignored := ofKind(h.local(t), events.FileIgnored)
	if len(ignored) != 1 || ignored[0].Fields["reason"] != "replay" || ignored[0].Fields["size_bytes"] != 6.0 {
		t.Fatalf("logged %+v", ignored)
	}

	d.obs.(*fakeOBS).splitErr = errors.New("obs request SplitRecordFile failed for ALICE: output is not active")
	if _, err := d.splitActiveChunk(context.Background()); err == nil {
		t.Fatal("split did not fail")
	}
	split := ofKind(h.local(t), events.RecordingSplit)
	if len(split) != 1 || split[0].Fields["ok"] != false || split[0].Fields["err_src"] != events.SrcOBS ||
		strings.Contains(split[0].Fields["err_text"].(string), "lice") {
		t.Fatalf("logged %+v", split)
	}
}

func TestLogUploadStateSurvivesDamage(t *testing.T) {
	h := newLogHarness(t)
	if err := os.WriteFile(filepath.Join(h.dir, "events", logUploadStateFilename), []byte("{oops"), 0o600); err != nil {
		t.Fatal(err)
	}
	if d := h.daemon(newFakeOBS(obs.Status{}), nil); d.logUpload.state.On {
		t.Fatal("damaged state turned on uploading")
	}
}
