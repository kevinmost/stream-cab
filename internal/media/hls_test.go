package media

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseHLSPlaylistAndMergeDiscontinuity(t *testing.T) {
	dir := t.TempDir()
	m3u8 := filepath.Join(dir, "gen-1.m3u8")
	content := `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-TARGETDURATION:4
#EXT-X-MAP:URI="init-g1.mp4"
#EXTINF:4.000000,
seg-g1-000000.m4s
#EXTINF:3.960000,
seg-g1-000001.m4s
#EXT-X-ENDLIST
`
	if err := os.WriteFile(m3u8, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	entries, err := ParseHLSPlaylist(m3u8)
	if err != nil {
		t.Fatalf("ParseHLSPlaylist: %v", err)
	}
	if len(entries) != 2 || entries[0].MediaFile != "seg-g1-000000.m4s" || entries[1].DurationSec != 3.96 {
		t.Fatalf("unexpected entries: %+v", entries)
	}

	dvr := NewDVRManager(dir, 6*time.Hour, filepath.Join(dir, "clips"), filepath.Join(dir, "sprites"), filepath.Join(dir, "tmp"), "", "", "", nil)
	hls := NewHLSManager(dvr)

	base := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second)
	g1 := entriesToSegments("g1", "init-g1.mp4", base, entries)
	g2 := entriesToSegments("g2", "init-g2.mp4", base.Add(10*time.Second), []parsedPlaylistEntry{{DurationSec: 4.0, MediaFile: "seg-g2-000000.m4s"}})

	hls.mu.Lock()
	hls.mergeSegmentsLocked(g1)
	hls.mergeSegmentsLocked(g2)
	hls.mu.Unlock()

	segs := hls.Segments()
	if len(segs) != 3 {
		t.Fatalf("len(segs) = %d, want 3", len(segs))
	}
	if segs[0].Discontinuity || segs[1].Discontinuity || !segs[2].Discontinuity {
		t.Fatalf("unexpected discontinuity flags: %v, %v, %v", segs[0].Discontinuity, segs[1].Discontinuity, segs[2].Discontinuity)
	}
}

func TestBuildHLSFFmpegArgsCodecs(t *testing.T) {
	aacArgs := strings.Join(buildHLSFFmpegArgs("pipe:0", true, false, "h264", "aac", "init-1.mp4", "seg-%06d.m4s", "out.m3u8"), " ")
	if !strings.Contains(aacArgs, "-f matroska -i pipe:0") || !strings.Contains(aacArgs, "-c:v copy -c:a copy") {
		t.Fatalf("unexpected AAC copy args: %s", aacArgs)
	}
	if strings.Contains(aacArgs, "hvc1") {
		t.Fatalf("h264 copy should not add hvc1 tag: %s", aacArgs)
	}

	hevcArgs := strings.Join(buildHLSFFmpegArgs("pipe:0", true, false, "hevc", "aac", "init-1.mp4", "seg-%06d.m4s", "out.m3u8"), " ")
	if !strings.Contains(hevcArgs, "-c:v copy -tag:v hvc1 -c:a copy") {
		t.Fatalf("hevc copy should add -tag:v hvc1 for Safari: %s", hevcArgs)
	}

	h265Args := strings.Join(buildHLSFFmpegArgs("in.mkv", false, false, "H265", "aac", "init-1.mp4", "seg-%06d.m4s", "out.m3u8"), " ")
	if !strings.Contains(h265Args, "-c:v copy -tag:v hvc1 -c:a copy") {
		t.Fatalf("h265 copy should add -tag:v hvc1 for Safari: %s", h265Args)
	}

	opusArgs := strings.Join(buildHLSFFmpegArgs("pipe:0", true, false, "h264", "opus", "init-1.mp4", "seg-%06d.m4s", "out.m3u8"), " ")
	if !strings.Contains(opusArgs, "-c:v copy -c:a aac -b:a 160k") {
		t.Fatalf("non-AAC audio should transcode to AAC for iOS Safari: %s", opusArgs)
	}

	lowArgs := strings.Join(buildHLSFFmpegArgs("in.mkv", false, true, "hevc", "aac", "init-1.mp4", "seg-%06d.m4s", "out.m3u8"), " ")
	if !strings.Contains(lowArgs, "-c:v libx264") || !strings.Contains(lowArgs, "-b:v 2000k") || !strings.Contains(lowArgs, "-c:a aac -b:a 128k") {
		t.Fatalf("unexpected low-bitrate args: %s", lowArgs)
	}
	if strings.Contains(lowArgs, "hvc1") {
		t.Fatalf("low-bitrate libx264 transcode should not add hvc1 tag: %s", lowArgs)
	}
}

func TestTailFileToWriterStreamsAppendedBytesAndDrainsOnStop(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "active.mkv")
	if err := os.WriteFile(src, []byte("part1-"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stop atomic.Bool
	var dst bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- tailFileToWriter(context.Background(), src, &dst, stop.Load)
	}()

	time.Sleep(100 * time.Millisecond)
	f, err := os.OpenFile(src, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("part2-final"); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	stop.Store(true)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("tailFileToWriter: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("tailFileToWriter did not exit on stop")
	}
	if dst.String() != "part1-part2-final" {
		t.Fatalf("streamed = %q, want %q", dst.String(), "part1-part2-final")
	}
}

func TestHLSPruneRemovesExpiredAndUnreferencedFiles(t *testing.T) {
	dir := t.TempDir()
	hlsDir := filepath.Join(dir, "hls")
	if err := os.MkdirAll(hlsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dvr := NewDVRManager(dir, time.Hour, filepath.Join(dir, "clips"), filepath.Join(dir, "sprites"), filepath.Join(dir, "tmp"), "", "", "", nil)
	dvr.SetHLSDir(hlsDir)
	hls := NewHLSManager(dvr)

	oldMod := time.Now().Add(-10 * time.Minute)
	writeOld := func(name string) {
		p := filepath.Join(hlsDir, name)
		if err := os.WriteFile(p, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(p, oldMod, oldMod)
	}
	writeOld("init-old.mp4")
	writeOld("seg-old-000000.m4s")
	writeOld("init-live.mp4")
	writeOld("seg-live-000000.m4s")

	now := time.Now().UTC()
	hls.mu.Lock()
	hls.segments = []HLSSegment{
		{ID: "old-0", Generation: "old", InitFile: "init-old.mp4", MediaFile: "seg-old-000000.m4s", StartTime: now.Add(-2 * time.Hour), DurationSec: 4},
		{ID: "live-0", Generation: "live", InitFile: "init-live.mp4", MediaFile: "seg-live-000000.m4s", StartTime: now.Add(-5 * time.Minute), DurationSec: 4},
	}
	hls.mu.Unlock()

	deleted := hls.Prune()
	if deleted != 2 {
		t.Fatalf("Prune deleted %d files, want 2", deleted)
	}
	if fileNonEmpty(filepath.Join(hlsDir, "seg-old-000000.m4s")) || fileNonEmpty(filepath.Join(hlsDir, "init-old.mp4")) {
		t.Fatal("expired HLS files still exist")
	}
	if !fileNonEmpty(filepath.Join(hlsDir, "seg-live-000000.m4s")) || !fileNonEmpty(filepath.Join(hlsDir, "init-live.mp4")) {
		t.Fatal("live HLS files were erroneously deleted")
	}
}

func TestHLSLoadStateDropsBackfilledChunksMissingInit(t *testing.T) {
	dir := t.TempDir()
	hlsDir := filepath.Join(dir, "hls")
	if err := os.MkdirAll(hlsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	// Write a media segment for chunk-bad WITHOUT its init file, and both init+media for chunk-ok.
	if err := os.WriteFile(filepath.Join(hlsDir, "seg-bfchunkbad-000000.m4s"), []byte("seg"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hlsDir, "init-bfchunkok.mp4"), []byte("init"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hlsDir, "seg-bfchunkok-000000.m4s"), []byte("seg"), 0o644); err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(hlsPersistedState{
		Segments: []HLSSegment{
			{ID: "bfchunkbad-000000", Generation: "bfchunkbad", InitFile: "init-bfchunkbad.mp4", MediaFile: "seg-bfchunkbad-000000.m4s", StartTime: now.Add(-10 * time.Minute), DurationSec: 4},
			{ID: "bfchunkok-000000", Generation: "bfchunkok", InitFile: "init-bfchunkok.mp4", MediaFile: "seg-bfchunkok-000000.m4s", StartTime: now.Add(-5 * time.Minute), DurationSec: 4},
		},
		BackfilledChunks: []string{"chunkbad", "chunkok"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hlsDir, "hls-state.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	dvr := NewDVRManager(dir, time.Hour, filepath.Join(dir, "clips"), filepath.Join(dir, "sprites"), filepath.Join(dir, "tmp"), "", "", "", nil)
	dvr.SetHLSDir(hlsDir)
	hls := NewHLSManager(dvr)

	segs := hls.Segments()
	if len(segs) != 1 || segs[0].Generation != "bfchunkok" {
		t.Fatalf("unexpected loaded segments: %+v", segs)
	}
	hls.mu.Lock()
	hasBad := hls.backfilledChunks["chunkbad"]
	hasOK := hls.backfilledChunks["chunkok"]
	hls.mu.Unlock()
	if hasBad {
		t.Fatal("chunkbad should be dropped from backfilledChunks when init file is missing")
	}
	if !hasOK {
		t.Fatal("chunkok should remain in backfilledChunks")
	}
}

func makeTestMKV(t *testing.T, outPath string) {
	t.Helper()
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	cmd := exec.Command(ffmpegBin,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=30:duration=5",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=5",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "30",
		"-c:a", "aac",
		"-f", "matroska", outPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate test mkv: %v (%s)", err, string(out))
	}
}

func TestHLSBackfillNewestFirstBatchedAndWritesInitInHLSDir(t *testing.T) {
	dir := t.TempDir()
	hlsDir := filepath.Join(dir, "hls")
	dvr := NewDVRManager(dir, time.Hour, filepath.Join(dir, "clips"), filepath.Join(dir, "sprites"), filepath.Join(dir, "tmp"), "", "ffmpeg", "ffprobe", nil)
	dvr.SetHLSDir(hlsDir)
	hls := NewHLSManager(dvr)

	now := time.Now().UTC().Truncate(time.Second)
	var chunks []DVRChunk
	for i, id := range []string{"oldchunk1", "midchunk2", "newchunk3"} {
		p := filepath.Join(dir, id+".mkv")
		makeTestMKV(t, p)
		start := now.Add(time.Duration(i-3) * 5 * time.Minute)
		chunks = append(chunks, DVRChunk{
			ID:          id,
			Path:        p,
			Filename:    id + ".mkv",
			StartTime:   start,
			EndTime:     start.Add(5 * time.Second),
			DurationSec: 5,
		})
	}

	added, remaining := hls.BackfillChunks(context.Background(), chunks, false, 1)
	if added != 1 || !remaining {
		t.Fatalf("batch 1: added=%d remaining=%v, want 1 true", added, remaining)
	}
	segs := hls.Segments()
	if len(segs) == 0 {
		t.Fatal("expected segments after first backfill batch")
	}
	hls.mu.Lock()
	wantGen := hls.backfilledGens["newchunk3"]
	hls.mu.Unlock()
	if !strings.HasPrefix(wantGen, "bfnewchunk3s") || len(wantGen) > 24 {
		t.Fatalf("unexpected backfill gen ID: %q", wantGen)
	}
	for _, s := range segs {
		if s.Generation != wantGen {
			t.Fatalf("expected newest chunk %q first, got generation %q", wantGen, s.Generation)
		}
		if !fileNonEmpty(filepath.Join(hlsDir, s.InitFile)) {
			t.Fatalf("init file missing from HLSDir: %s", s.InitFile)
		}
		if !fileNonEmpty(filepath.Join(hlsDir, s.MediaFile)) {
			t.Fatalf("media file missing from HLSDir: %s", s.MediaFile)
		}
	}

	added2, remaining2 := hls.BackfillChunks(context.Background(), chunks, false, 0)
	if added2 != 2 || remaining2 {
		t.Fatalf("batch 2: added=%d remaining=%v, want 2 false", added2, remaining2)
	}
}

func TestTailActiveFileWritesInitAndSegmentsInHLSDir(t *testing.T) {
	dir := t.TempDir()
	hlsDir := filepath.Join(dir, "hls")
	mkvPath := filepath.Join(dir, "active.mkv")
	makeTestMKV(t, mkvPath)

	dvr := NewDVRManager(dir, time.Hour, filepath.Join(dir, "clips"), filepath.Join(dir, "sprites"), filepath.Join(dir, "tmp"), "", "ffmpeg", "ffprobe", nil)
	dvr.SetHLSDir(hlsDir)
	hls := NewHLSManager(dvr)

	var notified atomic.Int32
	var stop atomic.Bool
	go func() {
		time.Sleep(1200 * time.Millisecond)
		stop.Store(true)
	}()
	err := hls.TailActiveFile(context.Background(), mkvPath, false, stop.Load, func() {
		notified.Add(1)
		stop.Store(true)
	})
	if err != nil {
		t.Fatalf("TailActiveFile: %v", err)
	}
	segs := hls.Segments()
	if len(segs) == 0 {
		t.Fatal("expected live HLS segments from TailActiveFile")
	}
	if notified.Load() == 0 {
		t.Fatal("expected onNewSegments callback to fire")
	}
	for _, s := range segs {
		if !strings.HasPrefix(s.Generation, "l") {
			t.Fatalf("expected live generation prefix 'l', got %q", s.Generation)
		}
		if !fileNonEmpty(filepath.Join(hlsDir, s.InitFile)) {
			t.Fatalf("live init file missing from HLSDir: %s", s.InitFile)
		}
		if !fileNonEmpty(filepath.Join(hlsDir, s.MediaFile)) {
			t.Fatalf("live media file missing from HLSDir: %s", s.MediaFile)
		}
	}
}

func TestHLSBackfillSkipsZeroDurationAndLoadStateDeduplicatesOverlap(t *testing.T) {
	dir := t.TempDir()
	hlsDir := filepath.Join(dir, "hls")
	if err := os.MkdirAll(hlsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)

	// 1. BackfillChunks must skip chunks with DurationSec <= 0 (unfinalized active recordings).
	dvr := NewDVRManager(dir, time.Hour, filepath.Join(dir, "clips"), filepath.Join(dir, "sprites"), filepath.Join(dir, "tmp"), "", "ffmpeg", "ffprobe", nil)
	dvr.SetHLSDir(hlsDir)
	hls := NewHLSManager(dvr)
	added, rem := hls.BackfillChunks(context.Background(), []DVRChunk{{
		ID:          "growing1",
		Path:        filepath.Join(dir, "growing.mkv"),
		Filename:    "growing.mkv",
		StartTime:   now,
		EndTime:     now,
		DurationSec: 0,
	}}, false, 2)
	if added != 0 || rem {
		t.Fatalf("zero-duration chunk should be skipped: added=%d rem=%v", added, rem)
	}

	// 2. loadState must deduplicate overlapping bf* generations, keeping the larger one.
	for _, f := range []string{"init-bfdup1.mp4", "seg-bfdup1-000000.m4s", "init-bfdup2.mp4", "seg-bfdup2-000000.m4s", "seg-bfdup2-000001.m4s"} {
		if err := os.WriteFile(filepath.Join(hlsDir, f), []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := json.Marshal(hlsPersistedState{
		Segments: []HLSSegment{
			{ID: "bfdup1-000000", Generation: "bfdup1", InitFile: "init-bfdup1.mp4", MediaFile: "seg-bfdup1-000000.m4s", StartTime: now.Add(-10 * time.Second), DurationSec: 4},
			{ID: "bfdup2-000000", Generation: "bfdup2", InitFile: "init-bfdup2.mp4", MediaFile: "seg-bfdup2-000000.m4s", StartTime: now.Add(-10 * time.Second), DurationSec: 4},
			{ID: "bfdup2-000001", Generation: "bfdup2", InitFile: "init-bfdup2.mp4", MediaFile: "seg-bfdup2-000001.m4s", StartTime: now.Add(-6 * time.Second), DurationSec: 4},
		},
		BackfilledChunks: []string{"dup1", "dup2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hlsDir, "hls-state.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	hls2 := NewHLSManager(dvr)
	segs := hls2.Segments()
	if len(segs) != 2 || segs[0].Generation != "bfdup2" || segs[1].Generation != "bfdup2" {
		t.Fatalf("expected deduplicated bfdup2 segments, got %+v", segs)
	}
}

func TestParseOBSFilenameTimeAndLiveAnchorPersistence(t *testing.T) {
	nowLocal := time.Now().In(time.Local).Truncate(time.Second)
	recent := nowLocal.Add(-25 * time.Minute)
	dashName := recent.Format("2006-01-02_15-04-05") + ".mkv"
	spaceName := recent.Format("2006-01-02 15-04-05") + ".mkv"

	got1, ok1 := parseOBSFilenameTime(dashName, nowLocal)
	if !ok1 || !got1.Equal(recent.UTC()) {
		t.Fatalf("dash name: got=(%v, %v), want (%v, true)", got1, ok1, recent.UTC())
	}
	got2, ok2 := parseOBSFilenameTime(spaceName, nowLocal)
	if !ok2 || !got2.Equal(recent.UTC()) {
		t.Fatalf("space name: got=(%v, %v), want (%v, true)", got2, ok2, recent.UTC())
	}
	if _, ok := parseOBSFilenameTime(nowLocal.Add(-13*time.Hour).Format("2006-01-02_15-04-05")+".mkv", nowLocal); ok {
		t.Fatal("timestamp older than 12h should be rejected")
	}
	if _, ok := parseOBSFilenameTime(nowLocal.Add(5*time.Minute).Format("2006-01-02_15-04-05")+".mkv", nowLocal); ok {
		t.Fatal("timestamp more than 2m in the future should be rejected")
	}

	dir := t.TempDir()
	hlsDir := filepath.Join(dir, "hls")
	mkvPath := filepath.Join(dir, dashName)
	if err := os.WriteFile(mkvPath, []byte("stub"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(mkvPath)
	if err != nil {
		t.Fatal(err)
	}

	dvr := NewDVRManager(dir, time.Hour, filepath.Join(dir, "clips"), filepath.Join(dir, "sprites"), filepath.Join(dir, "tmp"), "", "", "", nil)
	dvr.SetHLSDir(hlsDir)
	hls := NewHLSManager(dvr)

	anchor := hls.resolveLiveStartAnchor(context.Background(), mkvPath, info)
	if !anchor.Equal(recent.UTC()) {
		t.Fatalf("anchor = %v, want %v", anchor, recent.UTC())
	}

	// Reload manager and verify exact persisted anchor is reused even if filename were different/changed.
	hls2 := NewHLSManager(dvr)
	reused := hls2.resolveLiveStartAnchor(context.Background(), mkvPath, info)
	if !reused.Equal(anchor) {
		t.Fatalf("reused anchor = %v, want %v", reused, anchor)
	}

	// Deleting the file should cause Prune to drop its live_anchors entry.
	if err := os.Remove(mkvPath); err != nil {
		t.Fatal(err)
	}
	hls2.Prune()
	hls2.mu.Lock()
	_, stillPresent := hls2.liveAnchors[normalizeTrackKey(mkvPath)]
	hls2.mu.Unlock()
	if stillPresent {
		t.Fatal("expected deleted file's live anchor to be pruned")
	}
}

func TestTailRestartRemovesPriorLiveSegmentsAndDedupesOverlap(t *testing.T) {
	dir := t.TempDir()
	hlsDir := filepath.Join(dir, "hls")
	if err := os.MkdirAll(hlsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	srcA := filepath.Join(dir, "a.mkv")
	srcB := filepath.Join(dir, "b.mkv")
	normA := normalizeTrackKey(srcA)
	normB := normalizeTrackKey(srcB)

	dvr := NewDVRManager(dir, time.Hour, filepath.Join(dir, "clips"), filepath.Join(dir, "sprites"), filepath.Join(dir, "tmp"), "", "", "", nil)
	dvr.SetHLSDir(hlsDir)
	hls := NewHLSManager(dvr)

	hls.mu.Lock()
	hls.segments = []HLSSegment{
		{ID: "l1-0", Generation: "l1", SourcePath: normA, InitFile: "init-l1.mp4", MediaFile: "seg-l1-0.m4s", StartTime: now.Add(-20 * time.Second), DurationSec: 4},
		{ID: "l1-1", Generation: "l1", SourcePath: normA, InitFile: "init-l1.mp4", MediaFile: "seg-l1-1.m4s", StartTime: now.Add(-16 * time.Second), DurationSec: 4},
		{ID: "l2-0", Generation: "l2", SourcePath: normB, InitFile: "init-l2.mp4", MediaFile: "seg-l2-0.m4s", StartTime: now.Add(-12 * time.Second), DurationSec: 4},
		{ID: "bf1-0", Generation: "bf1", SourcePath: normA, InitFile: "init-bf1.mp4", MediaFile: "seg-bf1-0.m4s", StartTime: now.Add(-40 * time.Second), DurationSec: 4},
	}
	removed := hls.removeLiveSegmentsForSourceLocked(normA)
	hls.mu.Unlock()
	if removed != 2 {
		t.Fatalf("removed = %d, want 2", removed)
	}
	segs := hls.Segments()
	if len(segs) != 2 || segs[0].Generation != "bf1" || segs[1].Generation != "l2" {
		t.Fatalf("unexpected remaining segments: %+v", segs)
	}

	// Overlapping l* vs l* (larger wins) and tied l* vs bf* (finalized bf* wins).
	files := []string{
		"init-lold.mp4", "seg-lold-0.m4s",
		"init-lnew.mp4", "seg-lnew-0.m4s", "seg-lnew-1.m4s",
		"init-lpart.mp4", "seg-lpart-0.m4s",
		"init-bfwin.mp4", "seg-bfwin-0.m4s",
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(hlsDir, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := json.Marshal(hlsPersistedState{
		Segments: []HLSSegment{
			{ID: "lold-0", Generation: "lold", SourcePath: normA, InitFile: "init-lold.mp4", MediaFile: "seg-lold-0.m4s", StartTime: now.Add(-60 * time.Second), DurationSec: 4},
			{ID: "lnew-0", Generation: "lnew", SourcePath: normA, InitFile: "init-lnew.mp4", MediaFile: "seg-lnew-0.m4s", StartTime: now.Add(-60 * time.Second), DurationSec: 4},
			{ID: "lnew-1", Generation: "lnew", SourcePath: normA, InitFile: "init-lnew.mp4", MediaFile: "seg-lnew-1.m4s", StartTime: now.Add(-56 * time.Second), DurationSec: 4},
			{ID: "lpart-0", Generation: "lpart", SourcePath: normB, InitFile: "init-lpart.mp4", MediaFile: "seg-lpart-0.m4s", StartTime: now.Add(-20 * time.Second), DurationSec: 4},
			{ID: "bfwin-0", Generation: "bfwin", SourcePath: normB, InitFile: "init-bfwin.mp4", MediaFile: "seg-bfwin-0.m4s", StartTime: now.Add(-20 * time.Second), DurationSec: 4},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hlsDir, "hls-state.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	hls2 := NewHLSManager(dvr)
	got := hls2.Segments()
	if len(got) != 3 || got[0].Generation != "lnew" || got[1].Generation != "lnew" || got[2].Generation != "bfwin" {
		t.Fatalf("unexpected deduped segments: %+v", got)
	}
}

func TestPlaylistSnapshotMonotonicSeqAndUnlockBackfillWindow(t *testing.T) {
	dir := t.TempDir()
	hlsDir := filepath.Join(dir, "hls")
	if err := os.MkdirAll(hlsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dvr := NewDVRManager(dir, time.Hour, filepath.Join(dir, "clips"), filepath.Join(dir, "sprites"), filepath.Join(dir, "tmp"), "", "", "", nil)
	dvr.SetHLSDir(hlsDir)
	beforeEpoch := time.Now().UTC().Unix()
	hls := NewHLSManager(dvr)

	now := time.Now().UTC().Truncate(time.Second)
	writeFile := func(name string) {
		if err := os.WriteFile(filepath.Join(hlsDir, name), []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{
		"init-g1.mp4", "seg-g1-0.m4s", "seg-g1-1.m4s",
		"init-g2.mp4", "seg-g2-0.m4s",
		"init-bf0.mp4", "seg-bf0-0.m4s",
	} {
		writeFile(f)
	}

	hls.mu.Lock()
	hls.mergeSegmentsLocked([]HLSSegment{
		{ID: "g1-0", Generation: "g1", InitFile: "init-g1.mp4", MediaFile: "seg-g1-0.m4s", StartTime: now.Add(-10 * time.Minute), DurationSec: 4},
		{ID: "g1-1", Generation: "g1", InitFile: "init-g1.mp4", MediaFile: "seg-g1-1.m4s", StartTime: now.Add(-9*time.Minute - 56*time.Second), DurationSec: 4},
		{ID: "g2-0", Generation: "g2", InitFile: "init-g2.mp4", MediaFile: "seg-g2-0.m4s", StartTime: now.Add(-9*time.Minute - 52*time.Second), DurationSec: 4},
	})
	hls.mu.Unlock()

	vis, mseq, dseq, epoch := hls.PlaylistSnapshot()
	if len(vis) != 3 || mseq != 0 || dseq != 0 || epoch < beforeEpoch {
		t.Fatalf("initial snapshot: len=%d mseq=%d dseq=%d epoch=%d (want >=%d)", len(vis), mseq, dseq, epoch, beforeEpoch)
	}
	if vis[0].Discontinuity || vis[1].Discontinuity || !vis[2].Discontinuity {
		t.Fatalf("unexpected initial discontinuities: %v %v %v", vis[0].Discontinuity, vis[1].Discontinuity, vis[2].Discontinuity)
	}

	// Older backfilled segment must NOT prepend before UnlockBackfillWindow.
	hls.mu.Lock()
	hls.mergeSegmentsLocked([]HLSSegment{
		{ID: "bf0-0", Generation: "bf0", InitFile: "init-bf0.mp4", MediaFile: "seg-bf0-0.m4s", StartTime: now.Add(-20 * time.Minute), DurationSec: 4},
	})
	hls.saveStateLocked()
	hls.mu.Unlock()

	vis2, mseq2, dseq2, epoch2 := hls.PlaylistSnapshot()
	if len(vis2) != 3 || vis2[0].ID != "g1-0" || mseq2 != 0 || dseq2 != 0 || epoch2 != epoch {
		t.Fatalf("backfill should be hidden before unlock: len=%d first=%s mseq=%d dseq=%d epoch=%d", len(vis2), vis2[0].ID, mseq2, dseq2, epoch2)
	}
	if len(hls.Segments()) != 4 {
		t.Fatalf("Segments() should still expose all 4 retained segments")
	}

	// UnlockBackfillWindow exposes bf0, increments epoch, and keeps seq bases strictly increasing (prev had 3 segs, 1 disc).
	if !hls.UnlockBackfillWindow() {
		t.Fatal("expected UnlockBackfillWindow to return true")
	}
	if hls.UnlockBackfillWindow() {
		t.Fatal("expected second UnlockBackfillWindow to return false")
	}
	vis3, mseq3, dseq3, epoch3 := hls.PlaylistSnapshot()
	if len(vis3) != 4 || vis3[0].ID != "bf0-0" || mseq3 != 4 || dseq3 != 2 || epoch3 != epoch+1 {
		t.Fatalf("post-unlock snapshot: len=%d first=%s mseq=%d dseq=%d epoch=%d (want 4 bf0-0 4 2 %d)", len(vis3), vis3[0].ID, mseq3, dseq3, epoch3, epoch+1)
	}

	// Expiring bf0-0 and g1-0 advances seq inside PlaylistSnapshot even BEFORE Prune runs (Finding 1):
	// drops 2 segments and 1 discontinuity (bf0 -> g1).
	hls.mu.Lock()
	hls.segments[0].StartTime = now.Add(-2 * time.Hour)
	hls.segments[1].StartTime = now.Add(-2*time.Hour + 4*time.Second)
	hls.publishedHead = hls.segments[0].StartTime
	hls.saveStateLocked()
	hls.mu.Unlock()

	vis4, mseq4, dseq4, epoch4 := hls.PlaylistSnapshot()
	if len(vis4) != 2 || vis4[0].ID != "g1-1" || mseq4 != 6 || dseq4 != 3 || epoch4 != epoch+1 {
		t.Fatalf("post-expiry snapshot (before Prune): len=%d first=%s mseq=%d dseq=%d epoch=%d (want 2 g1-1 6 3 %d)", len(vis4), vis4[0].ID, mseq4, dseq4, epoch4, epoch+1)
	}
	if vis4[0].Discontinuity || !vis4[1].Discontinuity {
		t.Fatalf("expected discontinuity only at g1-1 -> g2-0, got %v %v", vis4[0].Discontinuity, vis4[1].Discontinuity)
	}
	// Running Prune afterwards must not double-advance sequence bases.
	hls.Prune()
	vis4b, mseq4b, dseq4b, epoch4b := hls.PlaylistSnapshot()
	if len(vis4b) != 2 || mseq4b != 6 || dseq4b != 3 || epoch4b != epoch+1 {
		t.Fatalf("post-prune snapshot double-advanced: len=%d mseq=%d dseq=%d epoch=%d", len(vis4b), mseq4b, dseq4b, epoch4b)
	}

	// Verify loadState + PlaylistSnapshot also advances seq bases when an expired published segment rolls off.
	hls.mu.Lock()
	hls.segments[0].StartTime = now.Add(-2 * time.Hour)
	hls.publishedHead = hls.segments[0].StartTime
	hls.saveStateLocked()
	hls.mu.Unlock()

	hlsReload := NewHLSManager(dvr)
	vis5, mseq5, dseq5, epoch5 := hlsReload.PlaylistSnapshot()
	if len(vis5) != 1 || vis5[0].ID != "g2-0" || mseq5 != 7 || dseq5 != 4 || epoch5 != epoch+1 {
		t.Fatalf("post-reload snapshot: len=%d first=%s mseq=%d dseq=%d epoch=%d (want 1 g2-0 7 4 %d)", len(vis5), vis5[0].ID, mseq5, dseq5, epoch5, epoch+1)
	}
}

func TestBackfillChunksCooldownSkipsBadChunksWithoutLooping(t *testing.T) {
	dir := t.TempDir()
	hlsDir := filepath.Join(dir, "hls")
	fakeFFmpeg := writeFailingTool(t, "fake-ffmpeg")
	fakeFFprobe := writeFailingTool(t, "fake-ffprobe")
	dvr := NewDVRManager(dir, time.Hour, filepath.Join(dir, "clips"), filepath.Join(dir, "sprites"), filepath.Join(dir, "tmp"), "", fakeFFmpeg, fakeFFprobe, nil)
	dvr.SetHLSDir(hlsDir)
	hls := NewHLSManager(dvr)

	now := time.Now().UTC().Truncate(time.Second)
	badChunks := []DVRChunk{
		{ID: "bad1", Path: filepath.Join(dir, "missing1.mkv"), Filename: "missing1.mkv", StartTime: now.Add(-20 * time.Minute), EndTime: now.Add(-19 * time.Minute), DurationSec: 60},
		{ID: "bad2", Path: filepath.Join(dir, "missing2.mkv"), Filename: "missing2.mkv", StartTime: now.Add(-10 * time.Minute), EndTime: now.Add(-9 * time.Minute), DurationSec: 60},
	}

	// First call tries bad2 (maxChunks=1) and marks remaining=true because bad1 isn't cooled down yet.
	added1, rem1 := hls.BackfillChunks(context.Background(), badChunks, false, 1)
	if added1 != 0 || !rem1 {
		t.Fatalf("call 1: added=%d rem=%v, want 0 true", added1, rem1)
	}
	// Second call skips bad2 (cooling down), tries bad1, and has no remaining unattempted chunks.
	added2, rem2 := hls.BackfillChunks(context.Background(), badChunks, false, 1)
	if added2 != 0 || rem2 {
		t.Fatalf("call 2: added=%d rem=%v, want 0 false", added2, rem2)
	}
	// Third call skips both cooled-down bad chunks and returns remaining=false immediately.
	added3, rem3 := hls.BackfillChunks(context.Background(), badChunks, false, 1)
	if added3 != 0 || rem3 {
		t.Fatalf("call 3: added=%d rem=%v, want 0 false", added3, rem3)
	}
}

func TestBackfillGenIDQualityAndUniqueness(t *testing.T) {
	std1 := backfillGenID("abcdef1234567890", false)
	std2 := backfillGenID("abcdef1234567890", false)
	low := backfillGenID("abcdef1234567890", true)
	if std1 == std2 {
		t.Fatalf("expected random suffix to make gen IDs unique: %q == %q", std1, std2)
	}
	if !strings.HasPrefix(std1, "bfabcdef1234567890s") || len(std1) > 24 {
		t.Fatalf("unexpected std gen ID: %q (len=%d)", std1, len(std1))
	}
	if !strings.HasPrefix(low, "bfabcdef1234567890l") || len(low) > 24 {
		t.Fatalf("unexpected low gen ID: %q (len=%d)", low, len(low))
	}
	longID := backfillGenID("abcdefghijklmnopqrstuvwxyz1234567890", false)
	if len(longID) > 24 || !strings.HasPrefix(longID, "bf") {
		t.Fatalf("long chunk ID should be capped to 24 chars: %q (len=%d)", longID, len(longID))
	}

	dir := t.TempDir()
	hlsDir := filepath.Join(dir, "hls")
	if err := os.MkdirAll(hlsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, f := range []string{"init-" + std1 + ".mp4", "seg-" + std1 + "-000000.m4s"} {
		if err := os.WriteFile(filepath.Join(hlsDir, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := json.Marshal(hlsPersistedState{
		Segments: []HLSSegment{
			{ID: std1 + "-000000", Generation: std1, InitFile: "init-" + std1 + ".mp4", MediaFile: "seg-" + std1 + "-000000.m4s", StartTime: now.Add(-5 * time.Minute), DurationSec: 4},
		},
		BackfilledChunks: []string{"abcdef1234567890"},
		BackfilledGens:   map[string]string{"abcdef1234567890": std1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hlsDir, "hls-state.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	dvr := NewDVRManager(dir, time.Hour, filepath.Join(dir, "clips"), filepath.Join(dir, "sprites"), filepath.Join(dir, "tmp"), "", "", "", nil)
	dvr.SetHLSDir(hlsDir)
	hls := NewHLSManager(dvr)
	hls.mu.Lock()
	gotGen := hls.backfilledGens["abcdef1234567890"]
	isBF := hls.backfilledChunks["abcdef1234567890"]
	hls.mu.Unlock()
	if !isBF || gotGen != std1 {
		t.Fatalf("expected persisted backfilled_gens to reload: isBF=%v gotGen=%q want=%q", isBF, gotGen, std1)
	}
}

func TestRangeCoveredLockedIntervalCoverage(t *testing.T) {
	dir := t.TempDir()
	dvr := NewDVRManager(dir, time.Hour, "", "", "", "", "", "", nil)
	hls := NewHLSManager(dvr)
	base := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	end := base.Add(100 * time.Second)

	// Midpoint-only coverage (40s..60s = 20%) must NOT count as covered.
	hls.segments = []HLSSegment{
		{ID: "mid", StartTime: base.Add(40 * time.Second), DurationSec: 20},
	}
	if hls.rangeCoveredLocked(base, end) {
		t.Fatal("midpoint-only 20% coverage should be false")
	}

	// Overlapping duplicate segments covering the same 60s must NOT double-count.
	hls.segments = []HLSSegment{
		{ID: "a", StartTime: base, DurationSec: 60},
		{ID: "b", StartTime: base, DurationSec: 60},
	}
	if hls.rangeCoveredLocked(base, end) {
		t.Fatal("overlapping 60% coverage should be false")
	}

	// 84% coverage should be false.
	hls.segments = []HLSSegment{
		{ID: "a", StartTime: base, DurationSec: 84},
	}
	if hls.rangeCoveredLocked(base, end) {
		t.Fatal("84% coverage should be false")
	}

	// 85% coverage with a 15s gap should be false under tightened 1.5s/95% rule.
	hls.segments = []HLSSegment{
		{ID: "a", StartTime: base, DurationSec: 50},
		{ID: "b", StartTime: base.Add(65 * time.Second), DurationSec: 35},
	}
	if hls.rangeCoveredLocked(base, end) {
		t.Fatal("85% coverage with 15s gap should be false")
	}

	// 96% coverage with a 4s gap should be false (missing > 1.5s).
	hls.segments = []HLSSegment{
		{ID: "a", StartTime: base, DurationSec: 50},
		{ID: "b", StartTime: base.Add(54 * time.Second), DurationSec: 46},
	}
	if hls.rangeCoveredLocked(base, end) {
		t.Fatal("96% coverage with 4s gap should be false")
	}

	// 99% coverage with a 1s gap should be true (missing <= 1.5s and >= 95%).
	hls.segments = []HLSSegment{
		{ID: "a", StartTime: base, DurationSec: 50},
		{ID: "b", StartTime: base.Add(51 * time.Second), DurationSec: 49},
	}
	if !hls.rangeCoveredLocked(base, end) {
		t.Fatal("99% coverage with 1s gap should be true")
	}

	// Chunk wholly past retention cutoff counts as covered (already expired).
	hls.segments = nil
	oldStart := time.Now().UTC().Add(-2 * time.Hour)
	if !hls.rangeCoveredLocked(oldStart, oldStart.Add(100*time.Second)) {
		t.Fatal("fully expired chunk should be treated as covered")
	}

	// Chunk straddling retention cutoff measures coverage only over the unexpired tail.
	cutoffApprox := time.Now().UTC().Add(-time.Hour)
	hls.segments = []HLSSegment{
		{ID: "tail", StartTime: cutoffApprox.Add(500 * time.Millisecond), DurationSec: 20},
	}
	if !hls.rangeCoveredLocked(cutoffApprox.Add(-80*time.Second), cutoffApprox.Add(20*time.Second)) {
		t.Fatal("straddling chunk with unexpired tail covered should be true")
	}
}

func TestReplaceLiveSegmentsForChunkPreservesNextChunk(t *testing.T) {
	dir := t.TempDir()
	dvr := NewDVRManager(dir, time.Hour, "", "", "", "", "", "", nil)
	hls := NewHLSManager(dvr)
	base := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	c1 := filepath.Join(dir, "2026-12-29_16-26-25.mkv")
	c2 := filepath.Join(dir, "2026-12-29_16-31-25.mkv")

	hls.segments = []HLSSegment{
		{ID: "l1-0", Generation: "l1", SourcePath: c1, StartTime: base, DurationSec: 4},
		// Next chunk starts 0.5s before c1's nominal end; must be preserved.
		{ID: "l2-0", Generation: "l2", SourcePath: c2, StartTime: base.Add(3500 * time.Millisecond), DurationSec: 4},
		// Legacy segment with empty SourcePath and <50% overlap (0.5s of 4s); must be preserved.
		{ID: "leg-next", Generation: "l3", StartTime: base.Add(3500 * time.Millisecond), DurationSec: 4},
		// Legacy segment with empty SourcePath and >=50% overlap (3s of 4s); must be removed.
		{ID: "leg-cur", Generation: "l4", StartTime: base.Add(1 * time.Second), DurationSec: 4},
	}
	removed := hls.replaceLiveSegmentsForChunkLocked(c1, base, base.Add(4*time.Second))
	if removed != 2 {
		t.Fatalf("removed = %d, want 2", removed)
	}
	got := map[string]bool{}
	for _, s := range hls.segments {
		got[s.ID] = true
	}
	if !got["l2-0"] || !got["leg-next"] || got["l1-0"] || got["leg-cur"] {
		t.Fatalf("unexpected remaining segments: %+v", hls.segments)
	}
}

func TestHLSConcatTrimWindowAcrossGaps(t *testing.T) {
	base := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	segs := []HLSSegment{
		{ID: "s0", StartTime: base, DurationSec: 4},
		{ID: "s1", StartTime: base.Add(64 * time.Second), DurationSec: 4},
	}
	trimStart, dur, err := hlsConcatTrimWindow(segs, base.Add(2*time.Second), base.Add(66*time.Second))
	if err != nil {
		t.Fatalf("hlsConcatTrimWindow: %v", err)
	}
	if trimStart != 2 || dur != 4 {
		t.Fatalf("got trimStart=%.2f dur=%.2f, want 2.00 4.00", trimStart, dur)
	}

	segs3 := []HLSSegment{
		{ID: "s0", StartTime: base, DurationSec: 4},
		{ID: "s1", StartTime: base.Add(4 * time.Second), DurationSec: 4},
		{ID: "s2", StartTime: base.Add(28 * time.Second), DurationSec: 4},
	}
	trimStart3, dur3, err := hlsConcatTrimWindow(segs3, base.Add(2*time.Second), base.Add(30*time.Second))
	if err != nil {
		t.Fatalf("hlsConcatTrimWindow 3-seg: %v", err)
	}
	if trimStart3 != 2 || dur3 != 8 {
		t.Fatalf("3-seg got trimStart=%.2f dur=%.2f, want 2.00 8.00", trimStart3, dur3)
	}
}

func TestHLSReconcileTailRestartAndMidWindowInsert(t *testing.T) {
	dir := t.TempDir()
	hlsDir := filepath.Join(dir, "hls")
	if err := os.MkdirAll(hlsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dvr := NewDVRManager(dir, time.Hour, filepath.Join(dir, "clips"), filepath.Join(dir, "sprites"), filepath.Join(dir, "tmp"), "", "", "", nil)
	dvr.SetHLSDir(hlsDir)
	hls := NewHLSManager(dvr)

	now := time.Now().UTC().Truncate(time.Second)
	srcTail := filepath.Join(dir, "tail.mkv")

	// Initial window: [g1-0, g1-1, l1-0] (3 segments, 1 discontinuity).
	hls.mu.Lock()
	hls.mergeSegmentsLocked([]HLSSegment{
		{ID: "g1-0", Generation: "g1", StartTime: now.Add(-10 * time.Minute), DurationSec: 4},
		{ID: "g1-1", Generation: "g1", StartTime: now.Add(-9*time.Minute - 56*time.Second), DurationSec: 4},
		{ID: "l1-0", Generation: "l1", SourcePath: srcTail, StartTime: now.Add(-9*time.Minute - 52*time.Second), DurationSec: 4},
	})
	hls.mu.Unlock()

	vis0, mseq0, dseq0, epoch0 := hls.PlaylistSnapshot()
	if len(vis0) != 3 || mseq0 != 0 || dseq0 != 0 {
		t.Fatalf("initial: len=%d mseq=%d dseq=%d epoch=%d", len(vis0), mseq0, dseq0, epoch0)
	}

	// Append at end must NOT bump epoch or advance seq bases.
	hls.mu.Lock()
	hls.mergeSegmentsLocked([]HLSSegment{
		{ID: "l1-1", Generation: "l1", SourcePath: srcTail, StartTime: now.Add(-9*time.Minute - 48*time.Second), DurationSec: 4},
	})
	hls.mu.Unlock()
	visA, mseqA, dseqA, epochA := hls.PlaylistSnapshot()
	if len(visA) != 4 || mseqA != 0 || dseqA != 0 || epochA != epoch0 {
		t.Fatalf("append: len=%d mseq=%d dseq=%d epoch=%d (want 4 0 0 %d)", len(visA), mseqA, dseqA, epochA, epoch0)
	}

	// Tail restart removes tail segments [l1-0, l1-1]: must bump epoch and keep seq strictly increasing (prev: 4 segs, 1 disc).
	hls.mu.Lock()
	removed := hls.removeLiveSegmentsForSourceLocked(srcTail)
	hls.mu.Unlock()
	if removed != 2 {
		t.Fatalf("removed=%d, want 2", removed)
	}
	vis1, mseq1, dseq1, epoch1 := hls.PlaylistSnapshot()
	if len(vis1) != 2 || mseq1 != 5 || dseq1 != 2 || epoch1 != epoch0+1 {
		t.Fatalf("tail restart: len=%d mseq=%d dseq=%d epoch=%d (want 2 5 2 %d)", len(vis1), mseq1, dseq1, epoch1, epoch0+1)
	}

	// Mid-window insert [g1-0, bf-mid, g1-1]: must bump epoch and keep seq strictly increasing (prev: 2 segs, 0 disc).
	hls.mu.Lock()
	hls.mergeSegmentsLocked([]HLSSegment{
		{ID: "bf-mid", Generation: "bfm", StartTime: now.Add(-9*time.Minute - 58*time.Second), DurationSec: 2},
	})
	hls.mu.Unlock()
	vis2, mseq2, dseq2, epoch2 := hls.PlaylistSnapshot()
	if len(vis2) != 3 || vis2[1].ID != "bf-mid" || mseq2 != 8 || dseq2 != 3 || epoch2 != epoch0+2 {
		t.Fatalf("mid-window insert: len=%d mseq=%d dseq=%d epoch=%d (want 3 8 3 %d)", len(vis2), mseq2, dseq2, epoch2, epoch0+2)
	}

	// Full disjoint replacement (prev: 3 segs, 2 disc g1->bfm->g1): must bump epoch and advance seq monotonically.
	hls.mu.Lock()
	hls.segments = []HLSSegment{
		{ID: "rep-0", Generation: "bfrep", StartTime: now.Add(-9 * time.Minute), DurationSec: 4},
	}
	hls.publishedHead = hls.segments[0].StartTime
	hls.mu.Unlock()
	vis3, mseq3, dseq3, epoch3 := hls.PlaylistSnapshot()
	if len(vis3) != 1 || mseq3 != 12 || dseq3 != 6 || epoch3 != epoch0+3 {
		t.Fatalf("disjoint replace: len=%d mseq=%d dseq=%d epoch=%d (want 1 12 6 %d)", len(vis3), mseq3, dseq3, epoch3, epoch0+3)
	}

	// Expiring the only remaining segment drains to empty without bumping epoch.
	hls.mu.Lock()
	hls.segments[0].StartTime = now.Add(-2 * time.Hour)
	hls.mu.Unlock()
	vis4, mseq4, dseq4, epoch4 := hls.PlaylistSnapshot()
	if len(vis4) != 0 || mseq4 != 13 || dseq4 != 6 || epoch4 != epoch0+3 {
		t.Fatalf("drain empty: len=%d mseq=%d dseq=%d epoch=%d (want 0 13 6 %d)", len(vis4), mseq4, dseq4, epoch4, epoch0+3)
	}
}

func TestBackfillChunksSkipsExpiredAndReplacesPartialLive(t *testing.T) {
	dir := t.TempDir()
	hlsDir := filepath.Join(dir, "hls")
	dvr := NewDVRManager(dir, time.Hour, filepath.Join(dir, "clips"), filepath.Join(dir, "sprites"), filepath.Join(dir, "tmp"), "", "ffmpeg", "ffprobe", nil)
	dvr.SetHLSDir(hlsDir)
	hls := NewHLSManager(dvr)

	now := time.Now().UTC().Truncate(time.Second)

	// 1. Expired chunk (StartTime before 1h cutoff) must be skipped without invoking backfill.
	expiredPath := filepath.Join(dir, "expired.mkv")
	makeTestMKV(t, expiredPath)
	expiredChunk := DVRChunk{
		ID:          "exp1",
		Path:        expiredPath,
		Filename:    "expired.mkv",
		StartTime:   now.Add(-65 * time.Minute),
		EndTime:     now.Add(-65*time.Minute + 5*time.Second),
		DurationSec: 5,
	}
	straddlingChunk := DVRChunk{
		ID:          "strad1",
		Path:        expiredPath,
		Filename:    "expired.mkv",
		StartTime:   now.Add(-62 * time.Minute),
		EndTime:     now.Add(-58 * time.Minute),
		DurationSec: 240,
	}
	addedExp, remExp := hls.BackfillChunks(context.Background(), []DVRChunk{expiredChunk, straddlingChunk}, false, 0)
	if addedExp != 0 || remExp {
		t.Fatalf("expired/straddling chunks should be skipped: added=%d rem=%v", addedExp, remExp)
	}

	// 2. Partly recorded chunk: existing l* segments matching SourcePath (or legacy empty-SourcePath
	// segments with >=50% overlap) are replaced; segments from another SourcePath are preserved.
	liveChunkPath := filepath.Join(dir, "partial.mkv")
	makeTestMKV(t, liveChunkPath)
	otherPath := filepath.Join(dir, "other.mkv")
	cStart := now.Add(-10 * time.Minute)
	cEnd := cStart.Add(5 * time.Second)

	hls.mu.Lock()
	hls.mergeSegmentsLocked([]HLSSegment{
		// Matches by SourcePath (even outside [cStart, cEnd]).
		{ID: "lpart-src", Generation: "lpart", SourcePath: liveChunkPath, InitFile: "init-lpart.mp4", MediaFile: "seg-lpart-0.m4s", StartTime: cStart.Add(-30 * time.Second), DurationSec: 2},
		// Legacy segment with empty SourcePath and >=50% overlap; must be replaced.
		{ID: "lpart-legacy", Generation: "lpartleg", InitFile: "init-lpartleg.mp4", MediaFile: "seg-lpartleg-0.m4s", StartTime: cStart.Add(1 * time.Second), DurationSec: 2},
		// Different SourcePath (e.g. neighboring chunk); must survive even if overlapping [cStart, cEnd].
		{ID: "lpart-ov", Generation: "lpart2", SourcePath: otherPath, InitFile: "init-lpart2.mp4", MediaFile: "seg-lpart2-0.m4s", StartTime: cStart.Add(2 * time.Second), DurationSec: 2},
		// Unrelated live segment outside overlap and different source; must survive.
		{ID: "lkeep-0", Generation: "lkeep", SourcePath: otherPath, InitFile: "init-lkeep.mp4", MediaFile: "seg-lkeep-0.m4s", StartTime: now.Add(-2 * time.Minute), DurationSec: 4},
	})
	hls.mu.Unlock()

	_, mseq0, dseq0, epoch0 := hls.PlaylistSnapshot()
	added, rem := hls.BackfillChunks(context.Background(), []DVRChunk{{
		ID:          "partchunk1",
		Path:        liveChunkPath,
		Filename:    "partial.mkv",
		StartTime:   cStart,
		EndTime:     cEnd,
		DurationSec: 5,
	}}, false, 0)
	if added != 1 || rem {
		t.Fatalf("partial chunk backfill: added=%d rem=%v, want 1 false", added, rem)
	}

	// Next snapshot must see the replacement (bf* replaces l*), bump epoch, and keep seq strictly increasing.
	vis1, mseq1, dseq1, epoch1 := hls.PlaylistSnapshot()
	if epoch1 != epoch0+1 || mseq1 <= mseq0 || dseq1 <= dseq0 {
		t.Fatalf("expected epoch bump with strictly increasing seq: before=(%d,%d,%d) after=(%d,%d,%d)", mseq0, dseq0, epoch0, mseq1, dseq1, epoch1)
	}
	foundOther := false
	foundKeep := false
	foundBF := false
	for _, s := range vis1 {
		if s.ID == "lpart-src" || s.ID == "lpart-legacy" {
			t.Fatalf("partial live segment %s should have been replaced by backfill", s.ID)
		}
		if s.ID == "lpart-ov" {
			foundOther = true
		}
		if s.ID == "lkeep-0" {
			foundKeep = true
		}
		if strings.HasPrefix(s.Generation, "bfpartchunk1") {
			foundBF = true
		}
	}
	if !foundOther || !foundKeep || !foundBF {
		t.Fatalf("expected lpart-ov, lkeep-0, and bfpartchunk1 segments, got %+v", vis1)
	}
}

func TestHLSStateMissingAndCorruptUsesTimeEpochAndSavesDurably(t *testing.T) {
	dir := t.TempDir()
	hlsDir := filepath.Join(dir, "hls")
	if err := os.MkdirAll(hlsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dvr := NewDVRManager(dir, time.Hour, filepath.Join(dir, "clips"), filepath.Join(dir, "sprites"), filepath.Join(dir, "tmp"), "", "", "", nil)
	dvr.SetHLSDir(hlsDir)

	before := time.Now().UTC().Unix()
	hMissing := NewHLSManager(dvr)
	_, _, _, ep1 := hMissing.PlaylistSnapshot()
	if ep1 < before {
		t.Fatalf("missing state epoch=%d, want time-based >= %d", ep1, before)
	}

	statePath := filepath.Join(hlsDir, "hls-state.json")
	if err := os.WriteFile(statePath, []byte("{not-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	hCorrupt := NewHLSManager(dvr)
	_, _, _, ep2 := hCorrupt.PlaylistSnapshot()
	if ep2 < before {
		t.Fatalf("corrupt state epoch=%d, want time-based >= %d", ep2, before)
	}

	now := time.Now().UTC().Truncate(time.Second)
	hCorrupt.mu.Lock()
	hCorrupt.mergeSegmentsLocked([]HLSSegment{
		{ID: "g1-0", Generation: "g1", InitFile: "init-g1.mp4", MediaFile: "seg-g1-0.m4s", StartTime: now.Add(-1 * time.Minute), DurationSec: 4},
	})
	hCorrupt.mu.Unlock()
	hCorrupt.PlaylistSnapshot()

	if _, err := os.Stat(statePath + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("expected temp state file to be renamed away, stat err=%v", err)
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var st hlsPersistedState
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	if len(st.LastPublishedIDs) != 1 || st.LastPublishedIDs[0] != "g1-0" || len(st.LastPublishedGens) != 1 || st.LastPublishedGens[0] != "g1" {
		t.Fatalf("unexpected persisted published tracking: ids=%v gens=%v", st.LastPublishedIDs, st.LastPublishedGens)
	}
	if st.PlaylistEpoch < before {
		t.Fatalf("persisted epoch=%d, want >= %d", st.PlaylistEpoch, before)
	}
}

func TestDisambiguateOBSStartTimeAutumnDST(t *testing.T) {
	// Simulate autumn fallback: parser picked first 01:30 EDT (05:30 UTC), OS birth time is 01:30 EST (06:30 UTC).
	parsed := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC)
	birthPlus60 := parsed.Add(60 * time.Minute)
	if got := disambiguateOBSStartTime(parsed, birthPlus60); !got.Equal(birthPlus60) {
		t.Fatalf("+60m: got %v, want birth %v", got, birthPlus60)
	}
	birthMinus60 := parsed.Add(-60 * time.Minute)
	if got := disambiguateOBSStartTime(parsed, birthMinus60); !got.Equal(birthMinus60) {
		t.Fatalf("-60m: got %v, want birth %v", got, birthMinus60)
	}
	for _, d := range []time.Duration{55 * time.Minute, 65 * time.Minute} {
		b := parsed.Add(d)
		if got := disambiguateOBSStartTime(parsed, b); !got.Equal(b) {
			t.Fatalf("diff=%v: got %v, want birth %v", d, got, b)
		}
	}
	for _, d := range []time.Duration{54 * time.Minute, 66 * time.Minute} {
		b := parsed.Add(d)
		if got := disambiguateOBSStartTime(parsed, b); !got.Equal(parsed) {
			t.Fatalf("diff=%v: got %v, want parsed %v", d, got, parsed)
		}
	}
	if got := disambiguateOBSStartTime(parsed, time.Time{}); !got.Equal(parsed) {
		t.Fatalf("zero birth: got %v, want parsed %v", got, parsed)
	}
	if got := disambiguateOBSStartTime(parsed, time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)); !got.Equal(parsed) {
		t.Fatalf("pre-2000 birth: got %v, want parsed %v", got, parsed)
	}
}

func TestHLSStateSaveThrottledAndCrashBumpsEpoch(t *testing.T) {
	dir := t.TempDir()
	hlsDir := filepath.Join(dir, "hls")
	if err := os.MkdirAll(hlsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dvr := NewDVRManager(dir, time.Hour, filepath.Join(dir, "clips"), filepath.Join(dir, "sprites"), filepath.Join(dir, "tmp"), "", "", "", nil)
	dvr.SetHLSDir(hlsDir)

	fakeNow := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	h := NewHLSManager(dvr)
	h.nowFunc = func() time.Time { return fakeNow }
	h.stateSaveInterval = 45 * time.Second

	writeFile := func(name string) {
		if err := os.WriteFile(filepath.Join(hlsDir, name), []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("init-g1.mp4")
	writeFile("seg-g1-0.m4s")
	writeFile("seg-g1-1.m4s")
	writeFile("seg-g1-2.m4s")

	statePath := filepath.Join(hlsDir, "hls-state.json")
	readState := func() hlsPersistedState {
		t.Helper()
		raw, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatalf("read state: %v", err)
		}
		var st hlsPersistedState
		if err := json.Unmarshal(raw, &st); err != nil {
			t.Fatalf("unmarshal state: %v", err)
		}
		return st
	}

	now := time.Now().UTC().Truncate(time.Second)
	h.mu.Lock()
	h.mergeSegmentsLocked([]HLSSegment{
		{ID: "g1-0", Generation: "g1", InitFile: "init-g1.mp4", MediaFile: "seg-g1-0.m4s", StartTime: now.Add(-20 * time.Second), DurationSec: 4},
	})
	h.mu.Unlock()
	_, _, _, ep1 := h.PlaylistSnapshot()
	if st := readState(); len(st.Segments) != 1 {
		t.Fatalf("initial snapshot segments on disk = %d, want 1", len(st.Segments))
	}

	// Second snapshot within 10s must stay in memory and NOT rewrite hls-state.json.
	fakeNow = fakeNow.Add(10 * time.Second)
	h.mu.Lock()
	h.mergeSegmentsLocked([]HLSSegment{
		{ID: "g1-1", Generation: "g1", InitFile: "init-g1.mp4", MediaFile: "seg-g1-1.m4s", StartTime: now.Add(-16 * time.Second), DurationSec: 4},
	})
	h.mu.Unlock()
	vis, _, _, _ := h.PlaylistSnapshot()
	if len(vis) != 2 {
		t.Fatalf("in-memory snapshot len = %d, want 2", len(vis))
	}
	if st := readState(); len(st.Segments) != 1 {
		t.Fatalf("throttled write rewrote state early: disk segments = %d, want 1", len(st.Segments))
	}

	// FlushState persists immediately.
	h.FlushState()
	if st := readState(); len(st.Segments) != 2 {
		t.Fatalf("after FlushState disk segments = %d, want 2", len(st.Segments))
	}

	// Advancing clock by 45s permits another write without FlushState.
	fakeNow = fakeNow.Add(45 * time.Second)
	h.mu.Lock()
	h.mergeSegmentsLocked([]HLSSegment{
		{ID: "g1-2", Generation: "g1", InitFile: "init-g1.mp4", MediaFile: "seg-g1-2.m4s", StartTime: now.Add(-12 * time.Second), DurationSec: 4},
	})
	h.mu.Unlock()
	h.PlaylistSnapshot()
	if st := readState(); len(st.Segments) != 3 {
		t.Fatalf("after interval disk segments = %d, want 3", len(st.Segments))
	}
	beforeSeq := readState().MediaSeqBase

	// Simulate crash leaving an unrecorded .m4s segment on disk.
	writeFile("seg-g1-999999.m4s")
	if info, err := os.Stat(statePath); err == nil {
		future := info.ModTime().Add(time.Second)
		_ = os.Chtimes(filepath.Join(hlsDir, "seg-g1-999999.m4s"), future, future)
	}
	hCrash := NewHLSManager(dvr)
	_, mseq, _, epCrash := hCrash.PlaylistSnapshot()
	if epCrash <= ep1 {
		t.Fatalf("crash recovery did not bump epoch: got %d, prev %d", epCrash, ep1)
	}
	if mseq <= beforeSeq {
		t.Fatalf("crash recovery did not advance mediaSeqBase: got %d, prev %d", mseq, beforeSeq)
	}
}
