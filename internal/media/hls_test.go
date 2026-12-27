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
	if len(vis) != 3 || mseq != 0 || dseq != 0 || epoch != 1 {
		t.Fatalf("initial snapshot: len=%d mseq=%d dseq=%d epoch=%d", len(vis), mseq, dseq, epoch)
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

	vis2, _, _, _ := hls.PlaylistSnapshot()
	if len(vis2) != 3 || vis2[0].ID != "g1-0" {
		t.Fatalf("backfill should be hidden before unlock, got: %+v", vis2)
	}
	if len(hls.Segments()) != 4 {
		t.Fatalf("Segments() should still expose all 4 retained segments")
	}

	// UnlockBackfillWindow exposes bf0, increments epoch, resets seq bases.
	if !hls.UnlockBackfillWindow() {
		t.Fatal("expected UnlockBackfillWindow to return true")
	}
	if hls.UnlockBackfillWindow() {
		t.Fatal("expected second UnlockBackfillWindow to return false")
	}
	vis3, mseq3, dseq3, epoch3 := hls.PlaylistSnapshot()
	if len(vis3) != 4 || vis3[0].ID != "bf0-0" || mseq3 != 0 || dseq3 != 0 || epoch3 != 2 {
		t.Fatalf("post-unlock snapshot: len=%d first=%s mseq=%d dseq=%d epoch=%d", len(vis3), vis3[0].ID, mseq3, dseq3, epoch3)
	}

	// Expiring bf0-0 and g1-0 during Prune drops 2 segments and 1 discontinuity (bf0 -> g1).
	hls.mu.Lock()
	hls.segments[0].StartTime = now.Add(-2 * time.Hour)
	hls.segments[1].StartTime = now.Add(-2*time.Hour + 4*time.Second)
	hls.publishedHead = hls.segments[0].StartTime
	hls.saveStateLocked()
	hls.mu.Unlock()

	hls.Prune()
	vis4, mseq4, dseq4, epoch4 := hls.PlaylistSnapshot()
	if len(vis4) != 2 || vis4[0].ID != "g1-1" || mseq4 != 2 || dseq4 != 1 || epoch4 != 2 {
		t.Fatalf("post-prune snapshot: len=%d first=%s mseq=%d dseq=%d epoch=%d", len(vis4), vis4[0].ID, mseq4, dseq4, epoch4)
	}
	if vis4[0].Discontinuity || !vis4[1].Discontinuity {
		t.Fatalf("expected discontinuity only at g1-1 -> g2-0, got %v %v", vis4[0].Discontinuity, vis4[1].Discontinuity)
	}

	// Verify loadState also advances seq bases when an expired published segment rolls off.
	hls.mu.Lock()
	hls.segments[0].StartTime = now.Add(-2 * time.Hour)
	hls.publishedHead = hls.segments[0].StartTime
	hls.saveStateLocked()
	hls.mu.Unlock()

	hlsReload := NewHLSManager(dvr)
	vis5, mseq5, dseq5, epoch5 := hlsReload.PlaylistSnapshot()
	if len(vis5) != 1 || vis5[0].ID != "g2-0" || mseq5 != 3 || dseq5 != 2 || epoch5 != 2 {
		t.Fatalf("post-reload snapshot: len=%d first=%s mseq=%d dseq=%d epoch=%d", len(vis5), vis5[0].ID, mseq5, dseq5, epoch5)
	}
}

func TestBackfillChunksCooldownSkipsBadChunksWithoutLooping(t *testing.T) {
	dir := t.TempDir()
	hlsDir := filepath.Join(dir, "hls")
	dvr := NewDVRManager(dir, time.Hour, filepath.Join(dir, "clips"), filepath.Join(dir, "sprites"), filepath.Join(dir, "tmp"), "", "ffmpeg", "ffprobe", nil)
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
	base := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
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

	// 85% coverage with a gap should be true.
	hls.segments = []HLSSegment{
		{ID: "a", StartTime: base, DurationSec: 50},
		{ID: "b", StartTime: base.Add(65 * time.Second), DurationSec: 35},
	}
	if !hls.rangeCoveredLocked(base, end) {
		t.Fatal("85% merged coverage should be true")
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
