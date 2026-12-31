package cloudstore

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/crypto"
)

type countingStore struct {
	Store
	mu sync.Mutex

	getUserBySession       int
	getUser                int
	getArcade              int
	getArcadeProfile       int
	listArcadeProfiles     int
	getCab                 int
	getCabByTokenHash      int
	listCabsByArcade       int
	updateCabHeartbeat     int
	touchCabActivity       int
	upsertCabTimeline      int
	getCabTimeline         int
	listClipsByUserArcade  int
	listJobsByUserArcade   int
	listPendingClipsByCab       int
	requeueStaleExtractingClips int
	listPendingJobsByCab        int
	listPendingCmdsByCab   int
	listSuperAdminSubs     int
	undecryptedListProfile bool
}

func (s *countingStore) ListSuperAdminSubs(ctx context.Context) ([]string, error) {
	s.mu.Lock()
	s.listSuperAdminSubs++
	s.mu.Unlock()
	return s.Store.ListSuperAdminSubs(ctx)
}

func (s *countingStore) GetUser(ctx context.Context, sub string) (User, error) {
	s.mu.Lock()
	s.getUser++
	s.mu.Unlock()
	return s.Store.GetUser(ctx, sub)
}

func (s *countingStore) GetUserBySession(ctx context.Context, rawToken string, ttl time.Duration) (User, error) {
	s.mu.Lock()
	s.getUserBySession++
	s.mu.Unlock()
	return s.Store.GetUserBySession(ctx, rawToken, ttl)
}

func (s *countingStore) GetArcade(ctx context.Context, slug string) (Arcade, error) {
	s.mu.Lock()
	s.getArcade++
	s.mu.Unlock()
	return s.Store.GetArcade(ctx, slug)
}

func (s *countingStore) GetArcadeProfile(ctx context.Context, slug, sub string) (ArcadeProfile, error) {
	s.mu.Lock()
	s.getArcadeProfile++
	s.mu.Unlock()
	return s.Store.GetArcadeProfile(ctx, slug, sub)
}

func (s *countingStore) ListArcadeProfiles(ctx context.Context, slug string) ([]ArcadeProfile, error) {
	s.mu.Lock()
	s.listArcadeProfiles++
	stripTokens := s.undecryptedListProfile
	s.mu.Unlock()
	list, err := s.Store.ListArcadeProfiles(ctx, slug)
	if err != nil || !stripTokens {
		return list, err
	}
	for i := range list {
		list[i].YouTubeRefreshToken = ""
		list[i].YouTubeAccessToken = ""
	}
	return list, nil
}

func (s *countingStore) GetCab(ctx context.Context, cabID string) (Cab, error) {
	s.mu.Lock()
	s.getCab++
	s.mu.Unlock()
	return s.Store.GetCab(ctx, cabID)
}

func (s *countingStore) GetCabByTokenHash(ctx context.Context, tokenHash string) (Cab, error) {
	s.mu.Lock()
	s.getCabByTokenHash++
	s.mu.Unlock()
	return s.Store.GetCabByTokenHash(ctx, tokenHash)
}

func (s *countingStore) ListCabsByArcade(ctx context.Context, slug string) ([]Cab, error) {
	s.mu.Lock()
	s.listCabsByArcade++
	s.mu.Unlock()
	return s.Store.ListCabsByArcade(ctx, slug)
}

func (s *countingStore) UpdateCabHeartbeat(ctx context.Context, cabID string, hb CabHeartbeat) error {
	s.mu.Lock()
	s.updateCabHeartbeat++
	s.mu.Unlock()
	return s.Store.UpdateCabHeartbeat(ctx, cabID, hb)
}

func (s *countingStore) TouchCabActivity(ctx context.Context, cabID string, activeUntil time.Time) error {
	s.mu.Lock()
	s.touchCabActivity++
	s.mu.Unlock()
	return s.Store.TouchCabActivity(ctx, cabID, activeUntil)
}

func (s *countingStore) UpsertCabTimeline(ctx context.Context, tl CabTimeline) error {
	s.mu.Lock()
	s.upsertCabTimeline++
	s.mu.Unlock()
	return s.Store.UpsertCabTimeline(ctx, tl)
}

func (s *countingStore) GetCabTimeline(ctx context.Context, cabID string) (CabTimeline, error) {
	s.mu.Lock()
	s.getCabTimeline++
	s.mu.Unlock()
	return s.Store.GetCabTimeline(ctx, cabID)
}

func (s *countingStore) ListClipsByUserAndArcade(ctx context.Context, userSub, arcadeSlug string, limit int) ([]Clip, error) {
	s.mu.Lock()
	s.listClipsByUserArcade++
	s.mu.Unlock()
	return s.Store.ListClipsByUserAndArcade(ctx, userSub, arcadeSlug, limit)
}

func (s *countingStore) ListJobsByUserAndArcade(ctx context.Context, userSub, arcadeSlug string, limit int) ([]Job, error) {
	s.mu.Lock()
	s.listJobsByUserArcade++
	s.mu.Unlock()
	return s.Store.ListJobsByUserAndArcade(ctx, userSub, arcadeSlug, limit)
}

func (s *countingStore) ListPendingClipsByCab(ctx context.Context, cabID string, limit int) ([]Clip, error) {
	s.mu.Lock()
	s.listPendingClipsByCab++
	s.mu.Unlock()
	return s.Store.ListPendingClipsByCab(ctx, cabID, limit)
}

func (s *countingStore) RequeueStaleExtractingClips(ctx context.Context, cabID string, staleBefore, now time.Time) (int, error) {
	s.mu.Lock()
	s.requeueStaleExtractingClips++
	s.mu.Unlock()
	return s.Store.RequeueStaleExtractingClips(ctx, cabID, staleBefore, now)
}

func (s *countingStore) ListPendingJobsByCab(ctx context.Context, cabID string, limit int) ([]Job, error) {
	s.mu.Lock()
	s.listPendingJobsByCab++
	s.mu.Unlock()
	return s.Store.ListPendingJobsByCab(ctx, cabID, limit)
}

func (s *countingStore) ListPendingCommandsByCab(ctx context.Context, cabID string, now time.Time) ([]Command, error) {
	s.mu.Lock()
	s.listPendingCmdsByCab++
	s.mu.Unlock()
	return s.Store.ListPendingCommandsByCab(ctx, cabID, now)
}

func newTestCachedStore(t *testing.T) (*CachedStore, *countingStore, *SQLiteStore, *atomic.Pointer[time.Time]) {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand key: %v", err)
	}
	box, err := crypto.NewBox(key)
	if err != nil {
		t.Fatalf("NewBox: %v", err)
	}
	sqlite, err := OpenSQLite(filepath.Join(t.TempDir(), "cached.db"), box)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	nowPtr := &atomic.Pointer[time.Time]{}
	base := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	nowPtr.Store(&base)

	spy := &countingStore{Store: sqlite}
	cs := NewCachedStore(spy, CacheConfig{
		TTL:                    5 * time.Minute,
		SessionTTL:             2 * time.Minute,
		FlushInterval:          5 * time.Minute,
		Now:                    func() time.Time { return *nowPtr.Load() },
		DisableBackgroundFlush: true,
	})
	t.Cleanup(func() { _ = cs.Close() })
	return cs, spy, sqlite, nowPtr
}

func advanceTime(ptr *atomic.Pointer[time.Time], d time.Duration) time.Time {
	next := ptr.Load().Add(d)
	ptr.Store(&next)
	return next
}

func TestCachedStoreSessionsAndSecurityInvalidations(t *testing.T) {
	ctx := context.Background()
	cs, spy, _, nowPtr := newTestCachedStore(t)

	if err := cs.UpsertUser(ctx, User{GoogleSub: "user-1"}); err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}
	if err := cs.CreateArcade(ctx, Arcade{Slug: "alpha", Name: "Alpha", OwnerSub: "owner-1"}); err != nil {
		t.Fatalf("CreateArcade: %v", err)
	}
	if err := cs.UpsertArcadeProfile(ctx, ArcadeProfile{ArcadeSlug: "alpha", UserSub: "user-1", DisplayName: "Player One"}); err != nil {
		t.Fatalf("UpsertArcadeProfile: %v", err)
	}
	if _, err := cs.UpdateArcadeProfileAccess(ctx, "alpha", "user-1", func(a *PlayerAccess) error {
		a.Status = AccessApproved
		a.LiveView = true
		return nil
	}); err != nil {
		t.Fatalf("approve: %v", err)
	}

	tok, err := cs.CreateSession(ctx, "user-1", 24*time.Hour)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 0; i < 3; i++ {
		u, err := cs.GetUserBySession(ctx, tok, 24*time.Hour)
		if err != nil || u.GoogleSub != "user-1" {
			t.Fatalf("GetUserBySession %d = (%+v, %v)", i, u, err)
		}
	}
	if spy.getUserBySession != 0 || spy.getUser != 1 {
		t.Fatalf("expected session hit & 1 user read, got session=%d user=%d", spy.getUserBySession, spy.getUser)
	}

	// Short TTL (<5s) bypasses session cache.
	if _, err := cs.GetUserBySession(ctx, tok, 2*time.Second); err != nil {
		t.Fatalf("short ttl GetUserBySession: %v", err)
	}
	if spy.getUserBySession != 1 {
		t.Fatalf("short ttl should bypass session cache, got %d", spy.getUserBySession)
	}

	// DeleteSession invalidates immediately.
	if err := cs.DeleteSession(ctx, tok); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, err := cs.GetUserBySession(ctx, tok, 24*time.Hour); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after DeleteSession, got %v", err)
	}

	// Warm profile caches, then confirm ListArcadeProfiles never strips YouTube tokens.
	spy.undecryptedListProfile = true
	if err := cs.UpdateArcadeProfileYouTubeTokens(ctx, "alpha", "user-1", "yt-acc", "yt-ref", nowPtr.Load().Add(time.Hour)); err != nil {
		t.Fatalf("UpdateArcadeProfileYouTubeTokens: %v", err)
	}
	if _, err := cs.ListArcadeProfiles(ctx, "alpha"); err != nil {
		t.Fatalf("ListArcadeProfiles: %v", err)
	}
	prof, err := cs.GetArcadeProfile(ctx, "alpha", "user-1")
	if err != nil {
		t.Fatalf("GetArcadeProfile: %v", err)
	}
	if prof.YouTubeRefreshToken != "yt-ref" || prof.YouTubeAccessToken != "yt-acc" {
		t.Fatalf("ListArcadeProfiles polluted decrypted tokens: %+v", prof)
	}

	// Blocking player invalidates both GetArcadeProfile and ListArcadeProfiles immediately.
	if _, err := cs.UpdateArcadeProfileAccess(ctx, "alpha", "user-1", func(a *PlayerAccess) error {
		a.Status = AccessBlocked
		a.LiveView = false
		return nil
	}); err != nil {
		t.Fatalf("block: %v", err)
	}
	prof, err = cs.GetArcadeProfile(ctx, "alpha", "user-1")
	if err != nil || prof.Access.Status != AccessBlocked {
		t.Fatalf("expected AccessBlocked immediately, got (%+v, %v)", prof, err)
	}
	list, err := cs.ListArcadeProfiles(ctx, "alpha")
	if err != nil || len(list) != 1 || list[0].Access.Status != AccessBlocked {
		t.Fatalf("expected ListArcadeProfiles to reflect AccessBlocked, got (%+v, %v)", list, err)
	}

	// Cab token rotation immediately invalidates old token hash.
	oldHash := crypto.HashToken("old-tok")
	newHash := crypto.HashToken("new-tok")
	if err := cs.UpsertCab(ctx, Cab{ID: "cab-1", ArcadeSlug: "alpha", Name: "Cab 1", DaemonTokenHash: oldHash}); err != nil {
		t.Fatalf("UpsertCab: %v", err)
	}
	if _, err := cs.GetCabByTokenHash(ctx, oldHash); err != nil {
		t.Fatalf("GetCabByTokenHash old: %v", err)
	}
	if err := cs.SetCabTokenHash(ctx, "cab-1", newHash); err != nil {
		t.Fatalf("SetCabTokenHash: %v", err)
	}
	if _, err := cs.GetCabByTokenHash(ctx, oldHash); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old token hash should fail immediately, got %v", err)
	}
	if cab, err := cs.GetCabByTokenHash(ctx, newHash); err != nil || cab.ID != "cab-1" {
		t.Fatalf("new token hash should resolve cab-1, got (%+v, %v)", cab, err)
	}
}

func TestCachedStoreThrottledWritesAndCloseFlush(t *testing.T) {
	ctx := context.Background()
	cs, spy, raw, nowPtr := newTestCachedStore(t)

	if err := cs.CreateArcade(ctx, Arcade{Slug: "alpha", Name: "Alpha", OwnerSub: "owner-1"}); err != nil {
		t.Fatalf("CreateArcade: %v", err)
	}
	if err := cs.UpsertCab(ctx, Cab{ID: "cab-1", ArcadeSlug: "alpha", Name: "Cab 1", DaemonTokenHash: crypto.HashToken("tok")}); err != nil {
		t.Fatalf("UpsertCab: %v", err)
	}

	// First heartbeat flushes immediately.
	t0 := *nowPtr.Load()
	if err := cs.UpdateCabHeartbeat(ctx, "cab-1", CabHeartbeat{OBSConnected: true, RecordingActive: true, DaemonVersion: "v1", SeenAt: t0}); err != nil {
		t.Fatalf("hb1: %v", err)
	}
	if spy.updateCabHeartbeat != 1 {
		t.Fatalf("hb1 writes = %d, want 1", spy.updateCabHeartbeat)
	}

	// Steady heartbeats within the interval coalesce, while GetCab/ListCabsByArcade see fresh LastSeenAt.
	t1 := advanceTime(nowPtr, 15*time.Second)
	if err := cs.UpdateCabHeartbeat(ctx, "cab-1", CabHeartbeat{OBSConnected: true, RecordingActive: true, DaemonVersion: "v1", DVRChunkCount: 3, SeenAt: t1}); err != nil {
		t.Fatalf("hb2: %v", err)
	}
	if spy.updateCabHeartbeat != 1 {
		t.Fatalf("steady hb2 should be coalesced, got %d", spy.updateCabHeartbeat)
	}
	cab, err := cs.GetCab(ctx, "cab-1")
	if err != nil || !cab.LastSeenAt.Equal(t1) || cab.DVRChunkCount != 3 {
		t.Fatalf("GetCab overlay mismatch: %+v err=%v", cab, err)
	}
	cabs, err := cs.ListCabsByArcade(ctx, "alpha")
	if err != nil || len(cabs) != 1 || !cabs[0].LastSeenAt.Equal(t1) {
		t.Fatalf("ListCabsByArcade overlay mismatch: %+v err=%v", cabs, err)
	}

	// Meaningful state change flushes immediately.
	t2 := advanceTime(nowPtr, 5*time.Second)
	if err := cs.UpdateCabHeartbeat(ctx, "cab-1", CabHeartbeat{
		OBSConnected:    true,
		RecordingActive: false,
		RecordingError:  "disk full",
		DaemonVersion:   "v1",
		Report:          &CabReport{Storage: &CabStorage{LowSpace: true}},
		SeenAt:          t2,
	}); err != nil {
		t.Fatalf("hb3: %v", err)
	}
	if spy.updateCabHeartbeat != 2 {
		t.Fatalf("meaningful hb3 should flush immediately, got %d", spy.updateCabHeartbeat)
	}

	// TouchCabActivity: first flushes immediately, next within the interval defers while overlay updates.
	if err := cs.TouchCabActivity(ctx, "cab-1", t2.Add(5*time.Minute)); err != nil {
		t.Fatalf("touch1: %v", err)
	}
	if spy.touchCabActivity != 1 {
		t.Fatalf("touch1 writes = %d, want 1", spy.touchCabActivity)
	}
	t3 := advanceTime(nowPtr, 10*time.Second)
	wantActive := t3.Add(5 * time.Minute)
	if err := cs.TouchCabActivity(ctx, "cab-1", wantActive); err != nil {
		t.Fatalf("touch2: %v", err)
	}
	if spy.touchCabActivity != 1 {
		t.Fatalf("touch2 should be deferred, got %d", spy.touchCabActivity)
	}
	cab, err = cs.GetCabByTokenHash(ctx, crypto.HashToken("tok"))
	if err != nil || !cab.ActiveUntil.Equal(wantActive) {
		t.Fatalf("overlay ActiveUntil = %v, want %v (err=%v)", cab.ActiveUntil, wantActive, err)
	}

	// After the interval, the next update flushes.
	t4 := advanceTime(nowPtr, 6*time.Minute)
	if err := cs.TouchCabActivity(ctx, "cab-1", t4.Add(5*time.Minute)); err != nil {
		t.Fatalf("touch3: %v", err)
	}
	if spy.touchCabActivity != 2 {
		t.Fatalf("touch3 should flush after the interval, got %d", spy.touchCabActivity)
	}

	// Timeline: first flushes immediately, later ones defer, whatever changed.
	baseTL := CabTimeline{
		CabID:      "cab-1",
		ArcadeSlug: "alpha",
		Chunks: []DVRChunkMeta{{
			ID: "live", Filename: "live.mkv", Live: true,
			StartTime: t4, EndTime: t4.Add(4 * time.Second), DurationSec: 4, SizeBytes: 100,
		}},
		HLSPlaylistEpoch: 1,
		UpdatedAt:        t4,
	}
	if err := cs.UpsertCabTimeline(ctx, baseTL); err != nil {
		t.Fatalf("tl1: %v", err)
	}
	if spy.upsertCabTimeline != 1 {
		t.Fatalf("tl1 writes = %d, want 1", spy.upsertCabTimeline)
	}
	t5 := advanceTime(nowPtr, 5*time.Second)
	grownTL := cloneCabTimeline(baseTL)
	grownTL.Chunks[0].EndTime = t5.Add(4 * time.Second)
	grownTL.Chunks[0].DurationSec = 9
	grownTL.Chunks[0].SizeBytes = 250
	grownTL.UpdatedAt = t5
	if err := cs.UpsertCabTimeline(ctx, grownTL); err != nil {
		t.Fatalf("tl2: %v", err)
	}
	if spy.upsertCabTimeline != 1 {
		t.Fatalf("live-edge growth tl2 should defer, got %d", spy.upsertCabTimeline)
	}
	gotTL, err := cs.GetCabTimeline(ctx, "cab-1")
	if err != nil || gotTL.Chunks[0].SizeBytes != 250 {
		t.Fatalf("GetCabTimeline should reflect deferred update, got %+v err=%v", gotTL, err)
	}

	songTL := cloneCabTimeline(grownTL)
	songTL.Songs = []DVRSongAnnotation{{StartTime: t4, EndTime: t5, Title: "Test Song"}}
	if err := cs.UpsertCabTimeline(ctx, songTL); err != nil {
		t.Fatalf("tl3: %v", err)
	}
	if spy.upsertCabTimeline != 1 {
		t.Fatalf("new song tl3 should defer, got %d", spy.upsertCabTimeline)
	}
	if gotTL, err = cs.GetCabTimeline(ctx, "cab-1"); err != nil || len(gotTL.Songs) != 1 {
		t.Fatalf("GetCabTimeline should show the deferred song, got %+v err=%v", gotTL, err)
	}

	// Queue dirty heartbeat + activity + timeline, then verify Close() flushes them to raw SQLite.
	t6 := advanceTime(nowPtr, 5*time.Second)
	if err := cs.UpdateCabHeartbeat(ctx, "cab-1", CabHeartbeat{
		OBSConnected: true, RecordingActive: false, RecordingError: "disk full", DaemonVersion: "v1",
		DVRChunkCount: 99, Report: &CabReport{Storage: &CabStorage{LowSpace: true}}, SeenAt: t6,
	}); err != nil {
		t.Fatalf("dirty hb: %v", err)
	}
	dirtyActive := t6.Add(5 * time.Minute)
	if err := cs.TouchCabActivity(ctx, "cab-1", dirtyActive); err != nil {
		t.Fatalf("dirty activity: %v", err)
	}
	dirtyTL := cloneCabTimeline(songTL)
	dirtyTL.Chunks[0].SizeBytes = 777
	dirtyTL.UpdatedAt = t6
	if err := cs.UpsertCabTimeline(ctx, dirtyTL); err != nil {
		t.Fatalf("dirty tl: %v", err)
	}
	if err := cs.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Re-open raw check before t.Cleanup runs (raw is closed by cs.Close, so open a second handle? Wait: inspect spy counters).
	if spy.updateCabHeartbeat != 3 {
		t.Fatalf("Close should flush dirty heartbeat, got %d", spy.updateCabHeartbeat)
	}
	if spy.touchCabActivity != 3 {
		t.Fatalf("Close should flush dirty activity, got %d", spy.touchCabActivity)
	}
	if spy.upsertCabTimeline != 2 {
		t.Fatalf("Close should flush dirty timeline, got %d", spy.upsertCabTimeline)
	}
	_ = raw
}

// Firestore's free plan allows 20,000 writes a day, for all cabs together.
func TestCachedStoreSavesABusyCabRarely(t *testing.T) {
	ctx := context.Background()
	cs, spy, _, nowPtr := newTestCachedStore(t)
	if err := cs.CreateArcade(ctx, Arcade{Slug: "alpha", Name: "Alpha", OwnerSub: "owner-1"}); err != nil {
		t.Fatalf("CreateArcade: %v", err)
	}
	if err := cs.UpsertCab(ctx, Cab{ID: "cab-1", ArcadeSlug: "alpha", Name: "Cab 1", DaemonTokenHash: "h"}); err != nil {
		t.Fatalf("UpsertCab: %v", err)
	}

	// Someone plays and someone watches, so everything changes all the time.
	start := *nowPtr.Load()
	for now := start; now.Sub(start) < time.Hour; now = advanceTime(nowPtr, 4*time.Second) {
		played := int(now.Sub(start) / time.Minute)
		if err := cs.UpdateCabHeartbeat(ctx, "cab-1", CabHeartbeat{OBSConnected: true, DVRChunkCount: played, SeenAt: now}); err != nil {
			t.Fatalf("UpdateCabHeartbeat: %v", err)
		}
		if err := cs.TouchCabActivity(ctx, "cab-1", now.Add(5*time.Minute)); err != nil {
			t.Fatalf("TouchCabActivity: %v", err)
		}
		if err := cs.UpsertCabTimeline(ctx, CabTimeline{
			CabID:       "cab-1",
			ArcadeSlug:  "alpha",
			Chunks:      []DVRChunkMeta{{ID: strconv.Itoa(played / 5), Live: true, SpriteRev: now.String()}},
			Annotations: []DVRAnnotation{{StartTime: start, EndTime: now, Side: 1, RawTags: []string{"ALICE#1234"}}},
			Songs:       make([]DVRSongAnnotation, played/3),
			UpdatedAt:   now,
		}); err != nil {
			t.Fatalf("UpsertCabTimeline: %v", err)
		}
		if err := cs.flush(ctx, true); err != nil {
			t.Fatalf("flush: %v", err)
		}
	}
	if spy.updateCabHeartbeat > 12 || spy.touchCabActivity > 12 || spy.upsertCabTimeline > 12 {
		t.Fatalf("writes in an hour: %d heartbeats, %d activity, %d timelines; want at most 12 of each",
			spy.updateCabHeartbeat, spy.touchCabActivity, spy.upsertCabTimeline)
	}
}

func TestCachedStoreSavesTheLastUpdateOfAQuietCab(t *testing.T) {
	ctx := context.Background()
	cs, spy, raw, nowPtr := newTestCachedStore(t)
	if err := cs.CreateArcade(ctx, Arcade{Slug: "alpha", Name: "Alpha", OwnerSub: "owner-1"}); err != nil {
		t.Fatalf("CreateArcade: %v", err)
	}
	if err := cs.UpsertCab(ctx, Cab{ID: "cab-1", ArcadeSlug: "alpha", Name: "Cab 1", DaemonTokenHash: "h"}); err != nil {
		t.Fatalf("UpsertCab: %v", err)
	}
	report := func(at time.Time, chunks int) {
		t.Helper()
		if err := cs.UpdateCabHeartbeat(ctx, "cab-1", CabHeartbeat{OBSConnected: true, DVRChunkCount: chunks, SeenAt: at}); err != nil {
			t.Fatalf("UpdateCabHeartbeat: %v", err)
		}
		if err := cs.TouchCabActivity(ctx, "cab-1", at.Add(5*time.Minute)); err != nil {
			t.Fatalf("TouchCabActivity: %v", err)
		}
		if err := cs.UpsertCabTimeline(ctx, CabTimeline{CabID: "cab-1", ArcadeSlug: "alpha", Chunks: make([]DVRChunkMeta, chunks), UpdatedAt: at}); err != nil {
			t.Fatalf("UpsertCabTimeline: %v", err)
		}
	}
	flushDue := func() {
		t.Helper()
		if err := cs.flush(ctx, true); err != nil {
			t.Fatalf("flush: %v", err)
		}
	}
	report(*nowPtr.Load(), 1)
	last := advanceTime(nowPtr, 4*time.Minute)
	report(last, 2) // The last thing this cab sends.

	flushDue()
	if spy.updateCabHeartbeat != 1 || spy.touchCabActivity != 1 || spy.upsertCabTimeline != 1 {
		t.Fatalf("saved too early: %d heartbeats, %d activity, %d timelines", spy.updateCabHeartbeat, spy.touchCabActivity, spy.upsertCabTimeline)
	}

	// The cache entry expires before the update is saved. Readers must not get the old timeline.
	advanceTime(nowPtr, 6*time.Minute)
	if tl, err := cs.GetCabTimeline(ctx, "cab-1"); err != nil || len(tl.Chunks) != 2 {
		t.Fatalf("GetCabTimeline = %d chunks (err=%v), want the unsaved 2", len(tl.Chunks), err)
	}

	flushDue()
	flushDue()
	if spy.updateCabHeartbeat != 2 || spy.touchCabActivity != 2 || spy.upsertCabTimeline != 2 {
		t.Fatalf("want each saved once more: %d heartbeats, %d activity, %d timelines", spy.updateCabHeartbeat, spy.touchCabActivity, spy.upsertCabTimeline)
	}
	cab, err := raw.GetCab(ctx, "cab-1")
	if err != nil || !cab.LastSeenAt.Equal(last) || cab.DVRChunkCount != 2 || !cab.ActiveUntil.Equal(last.Add(5*time.Minute)) {
		t.Fatalf("saved cab = %+v (err=%v)", cab, err)
	}
	if tl, err := raw.GetCabTimeline(ctx, "cab-1"); err != nil || len(tl.Chunks) != 2 {
		t.Fatalf("saved timeline has %d chunks (err=%v), want 2", len(tl.Chunks), err)
	}
}

// After an arcade was deleted, a saved timeline used to stay marked as unsaved, so that it was
// written again on every flush until the server restarted.
func TestCachedStoreFlushesTimelinesOnceAfterDeletingAnArcade(t *testing.T) {
	ctx := context.Background()
	cs, spy, _, nowPtr := newTestCachedStore(t)
	for _, slug := range []string{"alpha", "beta"} {
		if err := cs.CreateArcade(ctx, Arcade{Slug: slug, Name: slug, OwnerSub: "owner-1"}); err != nil {
			t.Fatalf("CreateArcade: %v", err)
		}
	}
	if err := cs.UpsertCab(ctx, Cab{ID: "cab-1", ArcadeSlug: "alpha", Name: "Cab 1", DaemonTokenHash: "h"}); err != nil {
		t.Fatalf("UpsertCab: %v", err)
	}
	if err := cs.DeleteArcade(ctx, "beta"); err != nil {
		t.Fatalf("DeleteArcade: %v", err)
	}
	for range 2 {
		at := advanceTime(nowPtr, time.Second)
		if err := cs.UpsertCabTimeline(ctx, CabTimeline{CabID: "cab-1", ArcadeSlug: "alpha", UpdatedAt: at}); err != nil {
			t.Fatalf("UpsertCabTimeline: %v", err)
		}
	}
	for range 3 {
		if err := cs.Flush(ctx); err != nil {
			t.Fatalf("Flush: %v", err)
		}
	}
	if spy.upsertCabTimeline != 2 {
		t.Fatalf("timeline writes = %d, want 2", spy.upsertCabTimeline)
	}
}

func TestCachedStoreListsQueuesAndInvalidations(t *testing.T) {
	ctx := context.Background()
	cs, spy, _, nowPtr := newTestCachedStore(t)
	now := *nowPtr.Load()

	if err := cs.CreateArcade(ctx, Arcade{Slug: "alpha", Name: "Alpha", OwnerSub: "owner-1"}); err != nil {
		t.Fatalf("CreateArcade: %v", err)
	}
	if err := cs.UpsertCab(ctx, Cab{ID: "cab-1", ArcadeSlug: "alpha", Name: "Cab 1", DaemonTokenHash: crypto.HashToken("tok")}); err != nil {
		t.Fatalf("UpsertCab: %v", err)
	}

	clip := Clip{
		ID: "clip-1", ArcadeSlug: "alpha", CabID: "cab-1", UserSub: "u1",
		Title: "Clip 1", Status: ClipStatusQueued, StartTime: now, EndTime: now.Add(time.Minute),
		CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour),
	}
	if err := cs.CreateClip(ctx, clip); err != nil {
		t.Fatalf("CreateClip: %v", err)
	}
	for i := 0; i < 3; i++ {
		if got, err := cs.ListClipsByUserAndArcade(ctx, "u1", "alpha", 50); err != nil || len(got) != 1 {
			t.Fatalf("ListClips %d = (%d, %v)", i, len(got), err)
		}
		if got, err := cs.ListPendingClipsByCab(ctx, "cab-1", 5); err != nil || len(got) != 1 {
			t.Fatalf("ListPendingClips %d = (%d, %v)", i, len(got), err)
		}
	}
	if spy.listClipsByUserArcade != 1 || spy.listPendingClipsByCab != 1 {
		t.Fatalf("clip list cache misses: user=%d pending=%d", spy.listClipsByUserArcade, spy.listPendingClipsByCab)
	}

	clip.Status = ClipStatusReady
	if err := cs.UpdateClip(ctx, clip); err != nil {
		t.Fatalf("UpdateClip: %v", err)
	}
	if got, err := cs.ListPendingClipsByCab(ctx, "cab-1", 5); err != nil || len(got) != 0 {
		t.Fatalf("expected 0 pending clips after Ready, got (%d, %v)", len(got), err)
	}

	job := Job{ID: "job-1", ArcadeSlug: "alpha", CabID: "cab-1", ClipID: "clip-1", UserSub: "u1", Title: "Job 1", Status: JobStatusQueued, CreatedAt: now}
	if err := cs.CreateJob(ctx, job); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	for i := 0; i < 2; i++ {
		if got, err := cs.ListJobsByUserAndArcade(ctx, "u1", "alpha", 10); err != nil || len(got) != 1 {
			t.Fatalf("ListJobs %d = (%d, %v)", i, len(got), err)
		}
		if got, err := cs.ListPendingJobsByCab(ctx, "cab-1", 5); err != nil || len(got) != 1 {
			t.Fatalf("ListPendingJobs %d = (%d, %v)", i, len(got), err)
		}
	}
	if spy.listJobsByUserArcade != 1 || spy.listPendingJobsByCab != 1 {
		t.Fatalf("job list cache misses: user=%d pending=%d", spy.listJobsByUserArcade, spy.listPendingJobsByCab)
	}

	// Expired pending command must bypass cache and be marked failed by inner store.
	cmd := Command{
		ID: "cmd-1", ArcadeSlug: "alpha", CabID: "cab-1", Type: "split_now",
		Status: CommandPending, CreatedAt: now, ExpiresAt: now.Add(30 * time.Second),
	}
	if err := cs.CreateCommand(ctx, cmd); err != nil {
		t.Fatalf("CreateCommand: %v", err)
	}
	if got, err := cs.ListPendingCommandsByCab(ctx, "cab-1", now); err != nil || len(got) != 1 {
		t.Fatalf("ListPendingCommands active = (%d, %v)", len(got), err)
	}
	if got, err := cs.ListPendingCommandsByCab(ctx, "cab-1", now.Add(10*time.Second)); err != nil || len(got) != 1 {
		t.Fatalf("ListPendingCommands cached = (%d, %v)", len(got), err)
	}
	if spy.listPendingCmdsByCab != 1 {
		t.Fatalf("expected 1 inner command list read, got %d", spy.listPendingCmdsByCab)
	}
	if got, err := cs.ListPendingCommandsByCab(ctx, "cab-1", now.Add(time.Minute)); err != nil || len(got) != 0 {
		t.Fatalf("expired command should bypass cache and fail, got (%d, %v)", len(got), err)
	}
	if gotCmd, err := cs.GetCommand(ctx, "cmd-1"); err != nil || gotCmd.Status != CommandFailed {
		t.Fatalf("expected cmd-1 failed, got (%+v, %v)", gotCmd, err)
	}

	// DeleteCab clears caches cleanly.
	if err := cs.DeleteCab(ctx, "cab-1"); err != nil {
		t.Fatalf("DeleteCab: %v", err)
	}
	if _, err := cs.GetCab(ctx, "cab-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after DeleteCab, got %v", err)
	}
	if _, err := cs.GetCabTimeline(ctx, "cab-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound timeline after DeleteCab, got %v", err)
	}

	// DeleteArcade clears arcade, profile, and cab caches cleanly.
	if err := cs.UpsertArcadeProfile(ctx, ArcadeProfile{ArcadeSlug: "alpha", UserSub: "u1", DisplayName: "U1"}); err != nil {
		t.Fatalf("UpsertArcadeProfile: %v", err)
	}
	if _, err := cs.GetArcadeProfile(ctx, "alpha", "u1"); err != nil {
		t.Fatalf("warm profile: %v", err)
	}
	if err := cs.DeleteArcade(ctx, "alpha"); err != nil {
		t.Fatalf("DeleteArcade: %v", err)
	}
	if _, err := cs.GetArcade(ctx, "alpha"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound arcade after DeleteArcade, got %v", err)
	}
	if _, err := cs.GetArcadeProfile(ctx, "alpha", "u1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound profile after DeleteArcade, got %v", err)
	}

	// DeleteUser invalidates cached session, profile, and clips immediately.
	if err := cs.UpsertUser(ctx, User{GoogleSub: "del-user"}); err != nil {
		t.Fatalf("UpsertUser del-user: %v", err)
	}
	delTok, err := cs.CreateSession(ctx, "del-user", time.Hour)
	if err != nil {
		t.Fatalf("CreateSession del-user: %v", err)
	}
	if err := cs.CreateArcade(ctx, Arcade{Slug: "beta", Name: "Beta", OwnerSub: "owner-1"}); err != nil {
		t.Fatalf("CreateArcade beta: %v", err)
	}
	if err := cs.UpsertArcadeProfile(ctx, ArcadeProfile{ArcadeSlug: "beta", UserSub: "del-user", DisplayName: "Del"}); err != nil {
		t.Fatalf("UpsertArcadeProfile del-user: %v", err)
	}
	if _, err := cs.GetUserBySession(ctx, delTok, time.Hour); err != nil {
		t.Fatalf("warm session: %v", err)
	}
	if _, err := cs.GetArcadeProfile(ctx, "beta", "del-user"); err != nil {
		t.Fatalf("warm profile: %v", err)
	}
	if _, err := cs.DeleteUser(ctx, "del-user"); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	if _, err := cs.GetUserBySession(ctx, delTok, time.Hour); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound session after DeleteUser, got %v", err)
	}
	if _, err := cs.GetArcadeProfile(ctx, "beta", "del-user"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound profile after DeleteUser, got %v", err)
	}
}

func TestCachedStoreConcurrentRace(t *testing.T) {
	ctx := context.Background()
	cs, _, _, nowPtr := newTestCachedStore(t)

	if err := cs.CreateArcade(ctx, Arcade{Slug: "alpha", Name: "Alpha", OwnerSub: "owner-1"}); err != nil {
		t.Fatalf("CreateArcade: %v", err)
	}
	if err := cs.UpsertCab(ctx, Cab{ID: "cab-1", ArcadeSlug: "alpha", Name: "Cab 1", DaemonTokenHash: crypto.HashToken("tok")}); err != nil {
		t.Fatalf("UpsertCab: %v", err)
	}
	if err := cs.UpsertUser(ctx, User{GoogleSub: "u1"}); err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}
	tok, err := cs.CreateSession(ctx, "u1", time.Hour)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 25 {
				t := nowPtr.Load().Add(time.Duration(i) * time.Second)
				switch id % 4 {
				case 0:
					_ = cs.UpdateCabHeartbeat(ctx, "cab-1", CabHeartbeat{OBSConnected: true, RecordingActive: i%2 == 0, DVRChunkCount: i, SeenAt: t})
				case 1:
					_ = cs.TouchCabActivity(ctx, "cab-1", t.Add(5*time.Minute))
					_, _ = cs.GetCab(ctx, "cab-1")
					_, _ = cs.ListCabsByArcade(ctx, "alpha")
				case 2:
					_ = cs.UpsertCabTimeline(ctx, CabTimeline{
						CabID:      "cab-1",
						ArcadeSlug: "alpha",
						Chunks:     []DVRChunkMeta{{ID: "live", Live: true, StartTime: t, EndTime: t.Add(time.Second), SizeBytes: int64(i)}},
						UpdatedAt:  t,
					})
					_, _ = cs.GetCabTimeline(ctx, "cab-1")
				case 3:
					_, _ = cs.GetUserBySession(ctx, tok, time.Hour)
					_ = cs.Flush(ctx)
					if i == 10 {
						_, _ = cs.GetCabByTokenHash(ctx, crypto.HashToken(fmt.Sprintf("tok-%d", id)))
					}
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestCachedStoreNegativeArcadeCacheAndRequeueThrottle(t *testing.T) {
	ctx := context.Background()
	cs, spy, sqlite, nowPtr := newTestCachedStore(t)
	t0 := nowPtr.Load().UTC()

	// Negative cache absorbs repeated missing arcade lookups for 15s.
	for range 3 {
		if _, err := cs.GetArcade(ctx, "nope"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound, got %v", err)
		}
	}
	if spy.getArcade != 1 {
		t.Fatalf("expected 1 inner GetArcade for negative cache, got %d", spy.getArcade)
	}
	// CreateArcade invalidates the negative cache entry.
	if err := cs.CreateArcade(ctx, Arcade{Slug: "nope", Name: "Now Exists", OwnerSub: "owner-1"}); err != nil {
		t.Fatal(err)
	}
	if a, err := cs.GetArcade(ctx, "nope"); err != nil || a.Name != "Now Exists" {
		t.Fatalf("GetArcade after create = (%+v, %v)", a, err)
	}
	// UpdateArcade invalidates cached arcade.
	if _, err := cs.UpdateArcade(ctx, "nope", func(a *Arcade) error {
		a.Name = "Renamed"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if a, err := cs.GetArcade(ctx, "nope"); err != nil || a.Name != "Renamed" {
		t.Fatalf("GetArcade after UpdateArcade = (%+v, %v)", a, err)
	}

	// RequeueStaleExtractingClips is throttled to once per 5 minutes and invalidates clip caches when n > 0.
	if err := cs.CreateClip(ctx, Clip{ID: "c1", ArcadeSlug: "nope", CabID: "cab-1", UserSub: "u1", Status: ClipStatusExtracting, CreatedAt: t0.Add(-time.Hour), ExpiresAt: t0.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlite.db.ExecContext(ctx, `UPDATE clips SET updated_at = ? WHERE id = ?`, unixNanoOrZero(t0.Add(-30*time.Minute)), "c1"); err != nil {
		t.Fatal(err)
	}
	// Warm pending clips cache.
	if list, err := cs.ListPendingClipsByCab(ctx, "cab-1", 5); err != nil || len(list) != 0 {
		t.Fatalf("warm pending clips = (%d, %v)", len(list), err)
	}
	n, err := cs.RequeueStaleExtractingClips(ctx, "cab-1", t0.Add(-15*time.Minute), t0)
	if err != nil || n != 1 {
		t.Fatalf("first requeue = (%d, %v), want (1, nil)", n, err)
	}
	if list, err := cs.ListPendingClipsByCab(ctx, "cab-1", 5); err != nil || len(list) != 1 {
		t.Fatalf("pending clips after requeue = (%d, %v), want 1", len(list), err)
	}
	// Second call within 5m is throttled.
	if _, err := cs.RequeueStaleExtractingClips(ctx, "cab-1", t0.Add(-15*time.Minute), t0); err != nil {
		t.Fatal(err)
	}
	if spy.requeueStaleExtractingClips != 1 {
		t.Fatalf("expected 1 inner requeue call, got %d", spy.requeueStaleExtractingClips)
	}
	t1 := t0.Add(6 * time.Minute)
	nowPtr.Store(&t1)
	if _, err := cs.RequeueStaleExtractingClips(ctx, "cab-1", t1.Add(-15*time.Minute), t1); err != nil {
		t.Fatal(err)
	}
	if spy.requeueStaleExtractingClips != 2 {
		t.Fatalf("expected 2 inner requeue calls after 6m, got %d", spy.requeueStaleExtractingClips)
	}

	// PurgeExpired clears cached ListJobsByUserAndArcade entries when n > 0.
	if err := cs.CreateJob(ctx, Job{
		ID: "job-exp", ArcadeSlug: "nope", CabID: "cab-1", ClipID: "c1", UserSub: "u1",
		Status: JobStatusDone, CreatedAt: t1.Add(-40 * 24 * time.Hour), UpdatedAt: t1.Add(-31 * 24 * time.Hour),
		ExpiresAt: t1.Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if list, err := cs.ListJobsByUserAndArcade(ctx, "u1", "nope", 10); err != nil || len(list) != 1 {
		t.Fatalf("warm jobs cache = (%d, %v), want 1", len(list), err)
	}
	purged, err := cs.PurgeExpired(ctx, t1)
	if err != nil || purged != 1 {
		t.Fatalf("PurgeExpired = (%d, %v), want (1, nil)", purged, err)
	}
	if list, err := cs.ListJobsByUserAndArcade(ctx, "u1", "nope", 10); err != nil || len(list) != 0 {
		t.Fatalf("jobs cache after PurgeExpired = (%d, %v), want 0", len(list), err)
	}
}
