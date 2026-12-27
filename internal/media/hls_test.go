package media

import (
	"bytes"
	"context"
	"os"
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
	aacArgs := strings.Join(buildHLSFFmpegArgs("pipe:0", true, false, "aac", "init-1.mp4", "seg-%06d.m4s", "out.m3u8"), " ")
	if !strings.Contains(aacArgs, "-f matroska -i pipe:0") || !strings.Contains(aacArgs, "-c:v copy -c:a copy") {
		t.Fatalf("unexpected AAC copy args: %s", aacArgs)
	}

	opusArgs := strings.Join(buildHLSFFmpegArgs("pipe:0", true, false, "opus", "init-1.mp4", "seg-%06d.m4s", "out.m3u8"), " ")
	if !strings.Contains(opusArgs, "-c:v copy -c:a aac -b:a 160k") {
		t.Fatalf("non-AAC audio should transcode to AAC for iOS Safari: %s", opusArgs)
	}

	lowArgs := strings.Join(buildHLSFFmpegArgs("in.mkv", false, true, "aac", "init-1.mp4", "seg-%06d.m4s", "out.m3u8"), " ")
	if !strings.Contains(lowArgs, "-c:v libx264") || !strings.Contains(lowArgs, "-b:v 2000k") || !strings.Contains(lowArgs, "-c:a aac -b:a 128k") {
		t.Fatalf("unexpected low-bitrate args: %s", lowArgs)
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
