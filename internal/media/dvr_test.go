package media

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPlanChunksForRange(t *testing.T) {
	base := time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return base.Add(time.Duration(minutes) * time.Minute) }
	chunks := []DVRChunk{
		{ID: "c2", Filename: "chunk2.mkv", DurationSec: 300, StartTime: at(5), EndTime: at(10)},
		{ID: "c1", Filename: "chunk1.mkv", DurationSec: 300, StartTime: at(0), EndTime: at(5)},
		{ID: "c3", Filename: "chunk3.mkv", DurationSec: 300, StartTime: at(10), EndTime: at(15)},
	}
	// Without a length, a chunk starts where the one before it ends.
	noLength := []DVRChunk{
		{ID: "z1", Filename: "z1.mkv", EndTime: at(5)},
		{ID: "z2", Filename: "z2.mkv", EndTime: at(11)},
	}
	for _, tc := range []struct {
		name       string
		chunks     []DVRChunk
		start, end time.Time
		want       string // Empty for an error.
	}{
		{"one chunk", chunks, at(1), at(3), "c1[60..180]"},
		{"across two chunks", chunks, at(4), at(7), "c1[240..300] c2[0..120]"},
		{"everything", chunks, at(0), at(15), "c1[0..300] c2[0..300] c3[0..300]"},
		{"no length", noLength, at(6), at(8), "z2[60..180]"},
		{"starts too early", chunks, at(-2), at(3), ""},
		{"not recorded", chunks, at(20), at(25), ""},
		{"empty range", chunks, at(5), at(5), ""},
		{"no chunks", nil, at(0), at(1), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slices, err := PlanChunksForRange(tc.chunks, tc.start, tc.end, defaultChunkPlanTolerance, defaultChunkPlanTolerance)
			if (err != nil) != (tc.want == "") {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			var got []string
			for _, s := range slices {
				got = append(got, fmt.Sprintf("%s[%.0f..%.0f]", s.Chunk.ID, s.InSec, s.OutSec))
			}
			if err == nil && strings.Join(got, " ") != tc.want {
				t.Fatalf("slices = %v, want %s", got, tc.want)
			}
		})
	}
}

func TestWriteConcatListQuoteEscaping(t *testing.T) {
	dir := t.TempDir()
	listPath := filepath.Join(dir, "concat-test.txt")
	slices := []ChunkSlice{
		{Chunk: DVRChunk{Path: filepath.Join(dir, "kevin's cab", "2026-12-22 18'00.mkv")}},
		{Chunk: DVRChunk{Path: filepath.Join(dir, "plain.mkv")}},
	}

	if err := writeConcatSliceList(listPath, slices); err != nil {
		t.Fatalf("writeConcatSliceList: %v", err)
	}
	raw, err := os.ReadFile(listPath)
	if err != nil {
		t.Fatalf("read concat list: %v", err)
	}
	content := string(raw)
	if !strings.Contains(content, `kevin'\''s cab/2026-12-22 18'\''00.mkv`) {
		t.Fatalf("expected escaped single quotes and forward slashes, got:\n%s", content)
	}
	if !strings.Contains(content, "file '") || !strings.Contains(content, "plain.mkv'\n") {
		t.Fatalf("unexpected concat list format:\n%s", content)
	}
}

func TestListChunksSkipsActiveAndSortsOldestFirst(t *testing.T) {
	dir := t.TempDir()
	chunk1 := filepath.Join(dir, "2026-12-22_10-00-00.mkv")
	chunk2 := filepath.Join(dir, "2026-12-22_10-05-00 (2).mp4")
	untracked := filepath.Join(dir, "random.mkv")
	replay := filepath.Join(dir, "Replay 2026-12-22 10-06-00.mkv")
	stale := filepath.Join(dir, "2026-12-22_01-00-00.mp4")
	active := filepath.Join(dir, "2026-12-22_10-10-00.mkv")
	hidden := filepath.Join(dir, ".hidden.mkv")
	note := filepath.Join(dir, "notes.txt")
	empty := filepath.Join(dir, "2026-12-22_10-11-00.mkv")

	for _, f := range []string{chunk1, chunk2, untracked, replay, stale, active, hidden, note} {
		_ = os.WriteFile(f, []byte("data"), 0o644)
	}
	_ = os.WriteFile(empty, nil, 0o644)

	now := time.Now()
	_ = os.Chtimes(stale, now.Add(-8*time.Hour), now.Add(-8*time.Hour))
	_ = os.Chtimes(chunk1, now.Add(-10*time.Minute), now.Add(-10*time.Minute))
	_ = os.Chtimes(chunk2, now.Add(-5*time.Minute), now.Add(-5*time.Minute))
	_ = os.Chtimes(untracked, now.Add(-4*time.Minute), now.Add(-4*time.Minute))
	_ = os.Chtimes(replay, now.Add(-3*time.Minute), now.Add(-3*time.Minute))
	_ = os.Chtimes(active, now.Add(-1*time.Minute), now.Add(-1*time.Minute))

	mgr := NewDVRManager("", 6*time.Hour, "", "", "", "", "nonexistent-ffmpeg", "nonexistent-ffprobe", nil)
	mgr.SetDetectedDir(dir)

	items, err := mgr.ListChunks(context.Background(), active)
	if err != nil {
		t.Fatalf("ListChunks: %v", err)
	}
	if len(items) != 2 || items[0].Filename != "2026-12-22_10-00-00.mkv" || items[1].Filename != "2026-12-22_10-05-00 (2).mp4" {
		t.Fatalf("unexpected chunks: %+v", items)
	}
	if len(items[0].ID) != 16 {
		t.Fatalf("expected 16-char hex ID, got %q", items[0].ID)
	}
	stats := mgr.Stats(context.Background(), active)
	if stats.ChunkCount != 2 || stats.TotalBytes != 8 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	// Dedicated directory includes non-OBS names but still skips Replay files.
	dedMgr := NewDVRManager(dir, 6*time.Hour, "", "", "", "", "nonexistent-ffmpeg", "nonexistent-ffprobe", nil)
	dedItems, err := dedMgr.ListChunks(context.Background(), active)
	if err != nil {
		t.Fatalf("ListChunks dedicated: %v", err)
	}
	for _, it := range dedItems {
		if it.Filename == "Replay 2026-12-22 10-06-00.mkv" {
			t.Fatalf("dedicated ListChunks must exclude replay file, got %+v", dedItems)
		}
	}
	if len(dedItems) != 3 {
		t.Fatalf("dedicated ListChunks got %d items, want 3: %+v", len(dedItems), dedItems)
	}
}

func TestPruneOldChunks(t *testing.T) {
	t.Run("auto-detected directory prunes only tracked old inactive chunks", func(t *testing.T) {
		dir := t.TempDir()
		trackFile := filepath.Join(t.TempDir(), "tracked.json")

		trackedOld := filepath.Join(dir, "tracked-old.mkv")
		untrackedOld := filepath.Join(dir, "untracked-old.mkv")
		orphanOBSMKV := filepath.Join(dir, "2026-12-22_22-20-33.mkv")
		replayOld := filepath.Join(dir, "Replay 2026-12-01 13-41-55.mp4")
		activeOld := filepath.Join(dir, "active-old.mkv")
		trackedRecent := filepath.Join(dir, "tracked-recent.mkv")

		for _, f := range []string{trackedOld, untrackedOld, orphanOBSMKV, replayOld, activeOld, trackedRecent} {
			_ = os.WriteFile(f, []byte("video"), 0o644)
		}

		oldTime := time.Now().Add(-8 * time.Hour)
		recentTime := time.Now().Add(-30 * time.Second)
		_ = os.Chtimes(trackedOld, oldTime, oldTime)
		_ = os.Chtimes(untrackedOld, oldTime, oldTime)
		_ = os.Chtimes(orphanOBSMKV, oldTime, oldTime)
		_ = os.Chtimes(replayOld, oldTime, oldTime)
		_ = os.Chtimes(activeOld, oldTime, oldTime)
		_ = os.Chtimes(trackedRecent, recentTime, recentTime)

		mgr := NewDVRManager("", 6*time.Hour, "", "", "", trackFile, "", "", nil)
		mgr.SetDetectedDir(dir)
		mgr.TrackChunk(trackedOld)
		mgr.TrackChunk(activeOld)
		mgr.TrackChunk(trackedRecent)

		// Reload from trackFile to confirm persistence.
		reloaded := NewDVRManager("", 6*time.Hour, "", "", "", trackFile, "", "", nil)
		reloaded.SetDetectedDir(dir)

		deleted := reloaded.PruneOldChunks(activeOld)
		if deleted != 2 {
			t.Fatalf("PruneOldChunks deleted %d files, want 2", deleted)
		}
		for _, gone := range []string{trackedOld, orphanOBSMKV} {
			if _, err := os.Stat(gone); !os.IsNotExist(err) {
				t.Fatalf("expected %s to be deleted, stat err=%v", gone, err)
			}
		}
		for _, keep := range []string{untrackedOld, replayOld, activeOld, trackedRecent} {
			if _, err := os.Stat(keep); err != nil {
				t.Fatalf("expected %s to remain, err=%v", keep, err)
			}
		}
	})

	t.Run("dedicated directory prunes untracked old chunks but keeps replays", func(t *testing.T) {
		dir := t.TempDir()
		oldChunk := filepath.Join(dir, "old.mkv")
		replayOld := filepath.Join(dir, "Replay 2026-12-01 13-41-55.mkv")
		activeOld := filepath.Join(dir, "active.mkv")
		recent := filepath.Join(dir, "recent.mkv")

		for _, f := range []string{oldChunk, replayOld, activeOld, recent} {
			_ = os.WriteFile(f, []byte("video"), 0o644)
		}
		oldTime := time.Now().Add(-8 * time.Hour)
		_ = os.Chtimes(oldChunk, oldTime, oldTime)
		_ = os.Chtimes(replayOld, oldTime, oldTime)
		_ = os.Chtimes(activeOld, oldTime, oldTime)

		// Even with tiny retention, files newer than 2 minutes and Replay saves must never be pruned.
		mgr := NewDVRManager(dir, 1*time.Second, "", "", "", "", "", "", nil)
		deleted := mgr.PruneOldChunks(activeOld)
		if deleted != 1 {
			t.Fatalf("PruneOldChunks deleted %d files, want 1", deleted)
		}
		if _, err := os.Stat(oldChunk); !os.IsNotExist(err) {
			t.Fatalf("expected oldChunk deleted, stat err=%v", err)
		}
		if _, err := os.Stat(replayOld); err != nil {
			t.Fatalf("expected replayOld preserved, err=%v", err)
		}
		if _, err := os.Stat(activeOld); err != nil {
			t.Fatalf("expected activeOld preserved, err=%v", err)
		}
		if _, err := os.Stat(recent); err != nil {
			t.Fatalf("expected recent (<2m) preserved, err=%v", err)
		}
	})
}

func TestPruneCachesAndClipPathSafety(t *testing.T) {
	base := t.TempDir()
	clipsDir := filepath.Join(base, "clips")
	spritesDir := filepath.Join(base, "sprites")
	tempDir := filepath.Join(base, "temp")
	for _, d := range []string{clipsDir, spritesDir, tempDir} {
		_ = os.MkdirAll(d, 0o755)
	}

	oldClip := filepath.Join(clipsDir, "old.mp4")
	freshClip := filepath.Join(clipsDir, "fresh.mp4")
	oldThumb := filepath.Join(clipsDir, "old.jpg")
	freshThumb := filepath.Join(clipsDir, "fresh.jpg")
	oldClipTmp := filepath.Join(clipsDir, "old.tmp.jpg")
	oldGenericTmp := filepath.Join(clipsDir, "stale.tmp")
	freshGenericTmp := filepath.Join(clipsDir, "fresh.tmp")
	otherClipFile := filepath.Join(clipsDir, "keep.txt")
	oldSprite := filepath.Join(spritesDir, "old.jpg")
	freshSprite := filepath.Join(spritesDir, "fresh.jpg")
	staleConcat := filepath.Join(tempDir, "concat-stale.txt")
	freshConcat := filepath.Join(tempDir, "concat-fresh.txt")
	staleConcatHLS := filepath.Join(tempDir, "concat-hls-stale.txt")
	freshConcatHLS := filepath.Join(tempDir, "concat-hls-fresh.txt")
	staleHLSPart := filepath.Join(tempDir, "hls-part-stale-0.mp4")
	freshHLSPart := filepath.Join(tempDir, "hls-part-fresh-0.mp4")
	otherTemp := filepath.Join(tempDir, "other.txt")

	for _, f := range []string{oldClip, freshClip, oldThumb, freshThumb, oldClipTmp, oldGenericTmp, freshGenericTmp, otherClipFile, oldSprite, freshSprite, staleConcat, freshConcat, staleConcatHLS, freshConcatHLS, staleHLSPart, freshHLSPart, otherTemp} {
		_ = os.WriteFile(f, []byte("x"), 0o644)
	}

	now := time.Now()
	_ = os.Chtimes(oldClip, now.Add(-27*time.Hour), now.Add(-27*time.Hour))
	_ = os.Chtimes(oldThumb, now.Add(-27*time.Hour), now.Add(-27*time.Hour))
	_ = os.Chtimes(oldClipTmp, now.Add(-27*time.Hour), now.Add(-27*time.Hour))
	_ = os.Chtimes(oldGenericTmp, now.Add(-27*time.Hour), now.Add(-27*time.Hour))
	_ = os.Chtimes(otherClipFile, now.Add(-27*time.Hour), now.Add(-27*time.Hour))
	_ = os.Chtimes(oldSprite, now.Add(-9*time.Hour), now.Add(-9*time.Hour))
	_ = os.Chtimes(staleConcat, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	_ = os.Chtimes(staleConcatHLS, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	_ = os.Chtimes(staleHLSPart, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	_ = os.Chtimes(otherTemp, now.Add(-2*time.Hour), now.Add(-2*time.Hour))

	mgr := NewDVRManager("", 6*time.Hour, clipsDir, spritesDir, tempDir, "", "", "", nil)
	mgr.PruneCaches(0) // default 26h

	for _, removed := range []string{oldClip, oldThumb, oldClipTmp, oldGenericTmp, oldSprite, staleConcat, staleConcatHLS, staleHLSPart} {
		if _, err := os.Stat(removed); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be pruned, err=%v", removed, err)
		}
	}
	for _, kept := range []string{freshClip, freshThumb, freshGenericTmp, otherClipFile, freshSprite, freshConcat, freshConcatHLS, freshHLSPart, otherTemp} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s to be kept, err=%v", kept, err)
		}
	}

	if got := mgr.ClipPath("abc-123_def"); got != filepath.Join(clipsDir, "abc-123_def.mp4") {
		t.Fatalf("ClipPath valid = %q", got)
	}
	for _, bad := range []string{"", "../secret", `a\b`, "a/b", ".."} {
		if got := mgr.ClipPath(bad); got != "" {
			t.Fatalf("ClipPath(%q) = %q, want empty", bad, got)
		}
	}
}

func TestSetFFmpegPathsConcurrent(t *testing.T) {
	mgr := NewDVRManager("", 6*time.Hour, t.TempDir(), t.TempDir(), t.TempDir(), "", "old-ffmpeg", "old-ffprobe", nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 50 {
			mgr.SetFFmpegPaths("new-ffmpeg", "new-ffprobe")
			_, _ = mgr.ffmpegPaths()
		}
	}()
	for range 50 {
		_, _ = mgr.ffmpegPaths()
	}
	<-done
	ff, fp := mgr.ffmpegPaths()
	if ff != "new-ffmpeg" || fp != "new-ffprobe" {
		t.Fatalf("ffmpegPaths() = (%q, %q), want (new-ffmpeg, new-ffprobe)", ff, fp)
	}
}

func writeFailingTool(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, name)
	content := "#!/bin/sh\nexit 1\n"
	if os.PathSeparator == '\\' {
		p += ".bat"
		content = "@exit /b 1\r\n"
	}
	if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestGuessActiveRecordingUsesLiveFileStat(t *testing.T) {
	dir := t.TempDir()
	oldFile := filepath.Join(dir, "2026-12-27_00-00-00.mkv")
	activeFile := filepath.Join(dir, "2026-12-27_00-05-00.mkv")
	replayFile := filepath.Join(dir, "Replay 2026-12-27 00-05-30.mkv")
	emptyFile := filepath.Join(dir, "2026-12-27_00-06-00.mkv")

	// Write non-MKV header bytes and use a failing fake ffprobe (simulating an active recording
	// with no finalized duration header, independent of whether system ffprobe is installed).
	if err := os.WriteFile(oldFile, []byte("partial-old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(activeFile, []byte("partial-active"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(replayFile, []byte("replay"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(emptyFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	_ = os.Chtimes(oldFile, now.Add(-60*time.Second), now.Add(-60*time.Second))
	_ = os.Chtimes(activeFile, now.Add(-5*time.Second), now.Add(-5*time.Second))
	_ = os.Chtimes(replayFile, now.Add(-1*time.Second), now.Add(-1*time.Second))
	_ = os.Chtimes(emptyFile, now, now)

	fakeFFprobe := writeFailingTool(t, "fake-ffprobe")
	mgr := NewDVRManager(dir, 6*time.Hour, "", "", "", "", "ffmpeg", fakeFFprobe, nil)
	got := mgr.GuessActiveRecording(context.Background())
	if got != activeFile {
		t.Fatalf("GuessActiveRecording = %q, want %q", got, activeFile)
	}

	// Stale file older than 2 minutes should not be guessed as active.
	_ = os.Chtimes(oldFile, now.Add(-5*time.Minute), now.Add(-5*time.Minute))
	_ = os.Chtimes(activeFile, now.Add(-5*time.Minute), now.Add(-5*time.Minute))
	if got := mgr.GuessActiveRecording(context.Background()); got != "" {
		t.Fatalf("expected empty for stale files, got %q", got)
	}
}

func TestSamePath(t *testing.T) {
	if SamePath("", "") || SamePath("   ", "/a/b.mkv") || SamePath("/a/b.mkv", "") {
		t.Fatal("empty or whitespace paths must return false")
	}
	if !SamePath(`C:/obs/file.mkv`, `C:\obs\file.mkv`) {
		t.Fatal("expected Windows slash/backslash paths to match")
	}
	if !SamePath(`  c:\obs\sub\..\File.mkv  `, `C:/OBS/file.mkv`) {
		t.Fatal("expected cleaned, trimmed, case-insensitive Windows paths to match")
	}
	if !SamePath("/tmp/obs/sub/../File.mkv", "/tmp/obs/file.mkv") {
		t.Fatal("expected cleaned POSIX paths to match")
	}
	if SamePath(`C:/obs/a.mkv`, `C:\obs\b.mkv`) {
		t.Fatal("distinct paths must return false")
	}
}

func TestExtractFromHLSRelativeTempDirWritesAbsoluteConcatPaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fake ffmpeg")
	}
	t.Chdir(t.TempDir())
	dataDir := filepath.Join("data-daemon")
	clipsDir := filepath.Join(dataDir, "clips")
	spritesDir := filepath.Join(dataDir, "sprites")
	tempDir := filepath.Join(dataDir, "tmp")
	hlsDir := filepath.Join(dataDir, "hls")
	for _, d := range []string{clipsDir, spritesDir, tempDir, hlsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"init-g1.mp4", "seg-g1-0.m4s", "init-g2.mp4", "seg-g2-0.m4s"} {
		if err := os.WriteFile(filepath.Join(hlsDir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	fakeFFmpeg := filepath.Join(t.TempDir(), "fake-ffmpeg.sh")
	script := `#!/bin/sh
set -eu
list=""
out=""
prev=""
for arg in "$@"; do
  if [ "$prev" = "-i" ]; then
    list="$arg"
  fi
  prev="$arg"
  out="$arg"
done
[ -f "$list" ]
dur_count=0
while IFS= read -r line; do
  case "$line" in
    duration\ *)
      dur_count=$((dur_count + 1))
      continue
      ;;
  esac
  p=$(printf '%s\n' "$line" | sed "s/^file '//; s/'$//")
  case "$p" in
    /*) ;;
    *) echo "relative path in concat list: $p" >&2; exit 1 ;;
  esac
  [ -f "$p" ] || { echo "missing concat target: $p" >&2; exit 1; }
done < "$list"
[ "$dur_count" -eq 2 ] || { echo "expected 2 duration lines, got $dur_count" >&2; exit 1; }
printf 'ok' > "$out"
`
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t0 := time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)
	segs := []HLSSegment{
		{ID: "s1", Generation: "g1", InitFile: "init-g1.mp4", MediaFile: "seg-g1-0.m4s", StartTime: t0, DurationSec: 4},
		{ID: "s2", Generation: "g2", InitFile: "init-g2.mp4", MediaFile: "seg-g2-0.m4s", StartTime: t0.Add(4 * time.Second), DurationSec: 4},
	}
	mgr := NewDVRManager("", 6*time.Hour, clipsDir, spritesDir, tempDir, "", fakeFFmpeg, "", nil)
	res, err := mgr.ExtractFromHLS(context.Background(), segs, t0, t0.Add(8*time.Second), "rel-clip")
	if err != nil {
		t.Fatalf("ExtractFromHLS failed: %v", err)
	}
	if res.SizeBytes != 2 {
		t.Fatalf("unexpected clip size: %d", res.SizeBytes)
	}
}

func TestSaveSongPreviewDownscalesAndOverwritesAtomically(t *testing.T) {
	spritesDir := filepath.Join(t.TempDir(), "sprites")
	mgr := NewDVRManager("", 6*time.Hour, "", spritesDir, "", "", "", "", nil)
	start := time.Date(2026, 12, 29, 21, 0, 5, 0, time.UTC)

	makeImg := func(c color.RGBA) image.Image {
		img := image.NewRGBA(image.Rect(0, 0, 1920, 1080))
		for y := 0; y < 1080; y++ {
			for x := 0; x < 1920; x++ {
				img.SetRGBA(x, y, c)
			}
		}
		return img
	}

	outPath, err := mgr.SaveSongPreview(start, makeImg(color.RGBA{R: 200, G: 40, B: 40, A: 255}))
	if err != nil {
		t.Fatalf("SaveSongPreview first: %v", err)
	}
	wantName := SongPreviewFilename(start)
	if filepath.Base(outPath) != wantName {
		t.Fatalf("got filename %q, want %q", filepath.Base(outPath), wantName)
	}
	f, err := os.Open(outPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := jpeg.DecodeConfig(f)
	_ = f.Close()
	if err != nil {
		t.Fatalf("decode jpeg config: %v", err)
	}
	if cfg.Width != 640 || cfg.Height != 360 {
		t.Fatalf("got %dx%d, want 640x360", cfg.Width, cfg.Height)
	}
	// Overwrite atomically with a new image and ensure no .tmp lingers.
	if _, err := mgr.SaveSongPreview(start, makeImg(color.RGBA{R: 20, G: 180, B: 80, A: 255})); err != nil {
		t.Fatalf("SaveSongPreview overwrite: %v", err)
	}
	if _, err := os.Stat(outPath + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("expected no lingering .tmp file, err=%v", err)
	}
}

func TestSaveSongPreviewConcurrent(t *testing.T) {
	spritesDir := filepath.Join(t.TempDir(), "sprites")
	mgr := NewDVRManager("", 6*time.Hour, "", spritesDir, "", "", "", "", nil)
	start := time.Date(2026, 12, 29, 21, 5, 0, 0, time.UTC)
	img := image.NewRGBA(image.Rect(0, 0, 64, 36))

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := mgr.SaveSongPreview(start, img); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent SaveSongPreview failed: %v", err)
	}
	entries, err := os.ReadDir(spritesDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != SongPreviewFilename(start) {
		t.Fatalf("unexpected sprites entries: %+v", entries)
	}
}
