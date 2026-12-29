package cloudstore

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/crypto"
)

// TestFirestoreEmulatorConformance verifies Firestore-specific transaction, parity, and UTC
// behaviors against a real Firestore emulator when FIRESTORE_EMULATOR_HOST is set.
func TestFirestoreEmulatorConformance(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST not set")
	}
	ctx := context.Background()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	box, err := crypto.NewBox(key)
	if err != nil {
		t.Fatal(err)
	}
	st, err := OpenFirestore(ctx, "stream-cab-test", "(default)", box)
	if err != nil {
		t.Fatalf("OpenFirestore: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC().Truncate(time.Millisecond)
	slug := "emu-" + time.Now().Format("150405000")
	cabID := "cab-" + slug
	defer func() { _ = st.DeleteArcade(context.Background(), slug) }()

	if err := st.CreateArcade(ctx, Arcade{Slug: slug, Name: "Emu", OwnerSub: "owner-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateArcade(ctx, slug, func(a *Arcade) error {
		a.AdminSubs = []string{"admin-1"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	arc, err := st.GetArcade(ctx, slug)
	if err != nil || len(arc.AdminSubs) != 1 || arc.AdminSubs[0] != "admin-1" {
		t.Fatalf("UpdateArcade roundtrip = (%+v, %v)", arc, err)
	}

	// UpdateClip/UpdateJob/UpdateCommand return ErrNotFound for missing docs (no resurrection).
	if err := st.UpdateClip(ctx, Clip{ID: "missing-" + slug}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateClip missing = %v, want ErrNotFound", err)
	}
	if err := st.UpdateJob(ctx, Job{ID: "missing-" + slug}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateJob missing = %v, want ErrNotFound", err)
	}
	if err := st.UpdateCommand(ctx, Command{ID: "missing-" + slug}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateCommand missing = %v, want ErrNotFound", err)
	}

	// RecordAutoSaveClaim reuses expired claims.
	claimID := "claim-" + slug
	defer func() { _ = st.DeleteAutoSaveClaim(context.Background(), claimID) }()
	if ok, err := st.RecordAutoSaveClaim(ctx, claimID, now.Add(-time.Minute)); err != nil || !ok {
		t.Fatalf("initial claim = (%v, %v)", ok, err)
	}
	if ok, err := st.RecordAutoSaveClaim(ctx, claimID, now.Add(time.Hour)); err != nil || !ok {
		t.Fatalf("reclaim expired = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := st.RecordAutoSaveClaim(ctx, claimID, now.Add(time.Hour)); err != nil || ok {
		t.Fatalf("duplicate active claim = (%v, %v), want (false, nil)", ok, err)
	}

	// ListActiveJobsByCab returns queued and uploading jobs ordered oldest first.
	if err := st.CreateJob(ctx, Job{ID: "j1-" + slug, ArcadeSlug: slug, CabID: cabID, ClipID: "c1", UserSub: "u1", Status: JobStatusQueued, CreatedAt: now.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, Job{ID: "j2-" + slug, ArcadeSlug: slug, CabID: cabID, ClipID: "c2", UserSub: "u1", Status: JobStatusUploading, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	active, err := st.ListActiveJobsByCab(ctx, cabID, 10)
	if err != nil || len(active) != 2 || active[0].ID != "j1-"+slug || active[1].ID != "j2-"+slug {
		t.Fatalf("ListActiveJobsByCab = (%+v, %v)", active, err)
	}

	// GetCabTimeline normalizes nested timestamps to UTC.
	if err := st.UpsertCabTimeline(ctx, CabTimeline{
		CabID:          cabID,
		ArcadeSlug:     slug,
		HLSGenerations: []HLSGeneration{{ID: "g1", StartTime: now, FirstSeq: 1, DurationsMs: []int{4000}}},
		Annotations:    []DVRAnnotation{{StartTime: now, EndTime: now.Add(time.Minute), BasicMode: true}},
		Songs:          []DVRSongAnnotation{{StartTime: now, EndTime: now.Add(time.Minute), ResultAt: now.Add(55 * time.Second)}},
	}); err != nil {
		t.Fatal(err)
	}
	tl, err := st.GetCabTimeline(ctx, cabID)
	if err != nil {
		t.Fatal(err)
	}
	if tl.HLSGenerations[0].StartTime.Location() != time.UTC ||
		tl.Annotations[0].StartTime.Location() != time.UTC ||
		tl.Songs[0].ResultAt.Location() != time.UTC {
		t.Fatalf("expected UTC locations on timeline timestamps, got %+v", tl)
	}
}
