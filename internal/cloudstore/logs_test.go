package cloudstore

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

// testLogsAndReports checks what every store must do for log settings and problem reports. id keeps this
// run's data apart from what the store already holds.
func testLogsAndReports(t *testing.T, st Store, id string) {
	t.Helper()
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC().Truncate(time.Millisecond)

	want := LogSettings{Disabled: true, Areas: map[string]string{"songs": "errors"}, UpdatedAt: now}
	must(st.SetLogSettings(ctx, want))
	got, err := st.GetLogSettings(ctx)
	must(err)
	if got.UpdatedAt = got.UpdatedAt.UTC(); !reflect.DeepEqual(got, want) {
		t.Errorf("log settings = %+v, want %+v", got, want)
	}
	// An area that is no longer limited does not stay behind.
	must(st.SetLogSettings(ctx, LogSettings{UpdatedAt: now}))
	if got, err := st.GetLogSettings(ctx); err != nil || got.Disabled || len(got.Areas) != 0 {
		t.Errorf("log settings after a reset = %+v, %v", got, err)
	}

	slug, cab, user := "logs-"+id, "logs-cab-"+id, "logs-user-"+id
	must(st.CreateArcade(ctx, Arcade{Slug: slug, Name: "Logs", OwnerSub: "logs-owner-" + id, CreatedAt: now, UpdatedAt: now}))
	must(st.UpsertCab(ctx, Cab{ID: cab, ArcadeSlug: slug, Name: "C", DaemonTokenHash: "hash-" + id, CreatedAt: now, UpdatedAt: now}))
	upload := func() bool {
		t.Helper()
		c, err := st.GetCab(ctx, cab)
		must(err)
		return c.LogUpload
	}
	if upload() {
		t.Error("a new cab sends its log")
	}
	must(st.UpdateCabSettings(ctx, cab, CabSettings{LogUpload: new(true)}))
	must(st.UpdateCabSettings(ctx, cab, CabSettings{SplitMinutes: new(4)}))
	must(st.UpdateCabHeartbeat(ctx, cab, CabHeartbeat{SeenAt: now}))
	if !upload() {
		t.Error("another change turned log upload off")
	}
	must(st.UpdateCabSettings(ctx, cab, CabSettings{LogUpload: new(false)}))
	if upload() {
		t.Error("log upload stayed on")
	}

	report := func(code, user string, created, expires time.Time) ProblemReport {
		return ProblemReport{
			Code: code + id, ArcadeSlug: slug, CabID: cab, ClipID: "clip", UserSub: user, Problem: "cut_short", Note: "Too short 🎵",
			StartTime: now.Add(-time.Hour), EndTime: now.Add(-50 * time.Minute), FactsJSON: `{"a":1}`, EventsGz: []byte{0x1f, 0x8b, 0},
			CreatedAt: created, ExpiresAt: expires,
		}
	}
	exists := func(code string) bool {
		t.Helper()
		_, err := st.GetProblemReport(ctx, code+id)
		if err != nil && !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		return err == nil
	}
	first := report("SC-1", user, now, now.Add(time.Hour))
	must(st.CreateProblemReport(ctx, first))
	if err := st.CreateProblemReport(ctx, first); !errors.Is(err, ErrAlreadyExists) {
		t.Errorf("using a code twice = %v", err)
	}
	saved, err := st.GetProblemReport(ctx, first.Code)
	must(err)
	if !bytes.Equal(saved.EventsGz, first.EventsGz) || !reflect.DeepEqual(saved, first) {
		t.Errorf("report = %+v, want %+v", saved, first)
	}
	must(st.CreateProblemReport(ctx, report("SC-2", user, now.Add(-48*time.Hour), now.Add(-time.Minute))))
	must(st.CreateProblemReport(ctx, report("SC-3", "somebody-else-"+id, now, now.Add(time.Hour))))
	if n, err := st.CountProblemReports(ctx, user, now.Add(-24*time.Hour)); err != nil || n != 1 {
		t.Errorf("reports today = %d, %v", n, err)
	}

	if _, err := st.PurgeExpired(ctx, now); err != nil {
		t.Fatal(err)
	}
	if !exists("SC-1") || exists("SC-2") || !exists("SC-3") {
		t.Error("the wrong reports expired")
	}
	if _, err := st.DeleteUser(ctx, user); err != nil && !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if exists("SC-1") || !exists("SC-3") {
		t.Error("deleting an account must delete its reports, and no others")
	}
	must(st.DeleteArcade(ctx, slug))
	if exists("SC-3") {
		t.Error("a report outlived its arcade")
	}
}

func TestLogsAndReports(t *testing.T) {
	onEachStore(t, func(t *testing.T, st Store) { testLogsAndReports(t, NewCachedStore(st, CacheConfig{}), "x") })
}
