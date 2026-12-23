package gamedetect

import (
	"context"
	"image"
	"image/color"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type mockOCR struct {
	texts map[string]string
}

func (m mockOCR) RecognizeBatch(_ context.Context, _ map[string]image.Image) (map[string]string, error) {
	return m.texts, nil
}

func fillRect(img *image.RGBA, x0, y0, x1, y1 int, c color.RGBA) {
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			img.SetRGBA(x, y, c)
		}
	}
}

func fillSpec(img *image.RGBA, spec RegionSpec, c color.RGBA) {
	b := img.Bounds()
	w, h := float64(b.Dx()), float64(b.Dy())
	fillRect(img, int(spec.X*w), int(spec.Y*h), int((spec.X+spec.W)*w), int((spec.Y+spec.H)*h), c)
}

func TestPIUPhoenix2DetectAndRivalFiltering(t *testing.T) {
	det, ok := ForGame(GamePIUPhoenix2)
	if !ok {
		t.Fatal("expected piu_phoenix_2 detector to be registered")
	}
	if !IsValidGameType("") || !IsValidGameType(GamePIUPhoenix2) || IsValidGameType("unknown_game") {
		t.Fatal("unexpected IsValidGameType results")
	}

	frame := image.NewRGBA(image.Rect(0, 0, 1280, 720))

	// Case 1: P1 is active, P2 is RIVAL -> only P1 tag should be returned.
	res, err := det.Detect(context.Background(), frame, mockOCR{texts: map[string]string{
		"p1_banner": "[LEGACY] EXPERT LV.5",
		"p1_tag":    "spark #5258",
		"p2_banner": "RIVAL",
		"p2_tag":    "COMET #2864",
	}}, true)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if !slices.Equal(res.Tags, []string{"SPARK#5258"}) {
		t.Fatalf("Tags = %v, want [SPARK#5258]", res.Tags)
	}
	if !slices.Equal(res.IgnoredRivals, []string{"COMET#2864"}) {
		t.Fatalf("IgnoredRivals = %v, want [COMET#2864]", res.IgnoredRivals)
	}
	if len(res.Regions) != 4 || !strings.HasPrefix(res.Regions[0].ImageDataURL, "data:image/jpeg;base64,") {
		t.Fatalf("expected 4 debug JPEG regions, got %d", len(res.Regions))
	}

	// Case 2: 2P active -> both tags returned sorted.
	res2, err := det.Detect(context.Background(), frame, mockOCR{texts: map[string]string{
		"p1_banner": "ADVANCED LV.2",
		"p1_tag":    "NOVA #7410",
		"p2_banner": "EXPERT LV.1",
		"p2_tag":    "ECHO #0310",
	}}, false)
	if err != nil {
		t.Fatalf("Detect 2P: %v", err)
	}
	if !slices.Equal(res2.Tags, []string{"ECHO#0310", "NOVA#7410"}) {
		t.Fatalf("2P Tags = %v, want [ECHO#0310 NOVA#7410]", res2.Tags)
	}
	if len(res2.Regions) != 0 {
		t.Fatalf("expected no debug regions when includeDebug=false, got %d", len(res2.Regions))
	}

	// Case 3: Guest/no discriminator HUD text ignored.
	res3, err := det.Detect(context.Background(), frame, mockOCR{texts: map[string]string{
		"p1_banner": "GUEST",
		"p1_tag":    "FREE PLAY",
		"p2_banner": "",
		"p2_tag":    "",
	}}, false)
	if err != nil {
		t.Fatalf("Detect guest: %v", err)
	}
	if len(res3.Tags) != 0 {
		t.Fatalf("expected no tags for guest text, got %v", res3.Tags)
	}
}

func TestPIUPhoenix2VisualRivalFallback(t *testing.T) {
	det, ok := ForGame(GamePIUPhoenix2)
	if !ok {
		t.Fatal("expected piu_phoenix_2 detector to be registered")
	}

	// Paint a realistic 1280x720 frame: P1 has gold banner + white tag + red hearts;
	// P2 has pure black banner + white tag + empty black hearts (no red).
	frame := image.NewRGBA(image.Rect(0, 0, 1280, 720))
	fillSpec(frame, piuPhoenix2Regions.P1Banner, color.RGBA{220, 185, 60, 255})
	fillSpec(frame, piuPhoenix2Regions.P1Tag, color.RGBA{245, 245, 245, 255})
	fillSpec(frame, piuPhoenix2Regions.P1Hearts, color.RGBA{20, 20, 20, 255})
	fillRect(frame, 525, 37, 576, 49, color.RGBA{220, 25, 25, 255})

	fillSpec(frame, piuPhoenix2Regions.P2Banner, color.RGBA{5, 5, 5, 255})
	fillSpec(frame, piuPhoenix2Regions.P2Tag, color.RGBA{245, 245, 245, 255})
	fillSpec(frame, piuPhoenix2Regions.P2Hearts, color.RGBA{5, 5, 5, 255})

	// OCR completely missed "RIVAL" on P2 banner.
	res, err := det.Detect(context.Background(), frame, mockOCR{texts: map[string]string{
		"p1_banner": "[LEGACY] EXPERT LV.5",
		"p1_tag":    "SPARK #S258",
		"p2_banner": "",
		"p2_tag":    "COMET #2864",
	}}, true)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if !slices.Equal(res.Tags, []string{"SPARK#5258"}) {
		t.Fatalf("Tags = %v, want [SPARK#5258]", res.Tags)
	}
	if !slices.Equal(res.IgnoredRivals, []string{"COMET#2864"}) {
		t.Fatalf("IgnoredRivals = %v, want [COMET#2864]", res.IgnoredRivals)
	}
	var sawVisualNote bool
	for _, r := range res.Regions {
		if r.Key == "p2_banner" && strings.Contains(r.OCRText, "[visual: RIVAL]") {
			sawVisualNote = true
		}
	}
	if !sawVisualNote {
		t.Fatalf("expected p2_banner debug note to mention [visual: RIVAL], got %+v", res.Regions)
	}
}

func TestExtractGameTagLookalikesAndFuzzyRival(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"SPARK #S258", "SPARK#5258"},
		{"NOVA #74lO", "NOVA#7410"},
		{"COMET #2B64", "COMET#2864"},
		{"PLAYER #IZOB", "PLAYER#1208"},
		{"FREE PLAY", ""},
		{"FOO #12X4", ""},
	}
	for _, tc := range cases {
		if got := ExtractGameTag(tc.raw); got != tc.want {
			t.Errorf("ExtractGameTag(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	rivals := []string{"RIVAL", "rival", "R1VAL", "RIUAL", "RNAL", "RIVAI", "RIVA1"}
	for _, s := range rivals {
		if !isRivalBannerText(s) {
			t.Errorf("isRivalBannerText(%q) = false, want true", s)
		}
	}
	notRivals := []string{"", "EXPERT", "LEGACY", "ADVANCED", "[LEGACY] EXPERT LV.5"}
	for _, s := range notRivals {
		if isRivalBannerText(s) {
			t.Errorf("isRivalBannerText(%q) = true, want false", s)
		}
	}
}

func TestTagsMatch(t *testing.T) {
	cases := []struct {
		cfg  string
		det  string
		want bool
	}{
		{"spark #5258", "SPARK#5258", true},
		{"SPARK#5258", "spark #5258", true},
		{"SPARK", "SPARK#5258", true},
		{"SPARK#9999", "SPARK#5258", false},
		{"COMET", "SPARK#5258", false},
		{"", "SPARK#5258", false},
	}
	for _, tc := range cases {
		if got := TagsMatch(tc.cfg, tc.det); got != tc.want {
			t.Errorf("TagsMatch(%q, %q) = %v, want %v", tc.cfg, tc.det, got, tc.want)
		}
	}
}

func TestAnnotationTrackerBridgeAndPrune(t *testing.T) {
	path := filepath.Join(t.TempDir(), "annotations.json")
	tr := NewAnnotationTracker(path)

	t0 := time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC)
	if !tr.Record(t0, []string{"nova #7410"}) {
		t.Fatal("expected first Record to return true")
	}
	// 6m30s later (Gargoyle Full Song!) -> bridges into same span.
	t1 := t0.Add(6*time.Minute + 30*time.Second)
	if !tr.Record(t1, []string{"NOVA#7410"}) {
		t.Fatal("expected bridge extend to return true")
	}
	// Different player immediately starts a new span.
	t2 := t1.Add(30 * time.Second)
	tr.Record(t2, []string{"SPARK#5258"})
	// Same player after > 8 minutes starts a new span.
	t3 := t2.Add(9 * time.Minute)
	tr.Record(t3, []string{"SPARK#5258"})

	spans := tr.Snapshot()
	if len(spans) != 3 {
		t.Fatalf("got %d spans, want 3: %+v", len(spans), spans)
	}
	if !spans[0].StartTime.Equal(t0) || !spans[0].EndTime.Equal(t1) {
		t.Fatalf("span 0 = [%v, %v], want [%v, %v]", spans[0].StartTime, spans[0].EndTime, t0, t1)
	}

	// Reload from disk.
	tr2 := NewAnnotationTracker(path)
	if len(tr2.Snapshot()) != 3 {
		t.Fatalf("reloaded spans = %d, want 3", len(tr2.Snapshot()))
	}

	// Prune older spans.
	tr2.Prune(t2)
	after := tr2.Snapshot()
	if len(after) != 2 || !after[0].StartTime.Equal(t2) {
		t.Fatalf("after Prune = %+v, want 2 spans starting at t2", after)
	}
}
