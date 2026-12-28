package daemon

import (
	"testing"
	"time"
)

func TestThumbnailOffset(t *testing.T) {
	end := time.Date(2026, 12, 28, 12, 2, 0, 0, time.UTC)
	claim := clipClaimResponse{StartTime: end.Add(-2 * time.Minute), EndTime: end}
	if got := claim.thumbnailOffsetSec(120); got != 0 {
		t.Fatalf("offset without a time = %v", got)
	}
	claim.ThumbnailAt = end.Add(-15 * time.Second)
	// The clip starts 2s early, at a keyframe.
	if got := claim.thumbnailOffsetSec(122); got != 107 {
		t.Fatalf("offset = %v, want 107", got)
	}
}
