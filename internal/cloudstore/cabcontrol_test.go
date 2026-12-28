package cloudstore

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/kevinmost/stream-cab/internal/crypto"
)

func TestCabControlSettingsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	key, err := crypto.LoadOrCreateKey("", filepath.Join(dir, "k"))
	if err != nil {
		t.Fatal(err)
	}
	box, err := crypto.NewBox(key)
	if err != nil {
		t.Fatal(err)
	}
	st, err := OpenSQLite(filepath.Join(dir, "db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if err := st.UpsertCab(ctx, Cab{ID: "c1", ArcadeSlug: "a", Name: "C", DaemonTokenHash: "h"}); err != nil {
		t.Fatal(err)
	}
	get := func() Cab {
		t.Helper()
		c, err := st.GetCab(ctx, "c1")
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := get()
	if c.KeepRecording != nil || !c.KeepsRecording() || c.LiveHours() != 6 || c.ClipDays() != 1 || c.ClipLimit() != 50 || c.SplitLength() != 5 {
		t.Fatalf("defaults = %+v", c)
	}

	report := &CabReport{SplitMinutes: 10, OBSChanges: []OBSChange{{Label: "Format", Current: "mp4", Desired: "mkv"}}, Storage: &CabStorage{DataFreeBytes: 5, LowSpace: true}}
	if err := st.UpdateCabHeartbeat(ctx, "c1", CabHeartbeat{DVRRetentionHours: 12, Report: report}); err != nil {
		t.Fatal(err)
	}
	c = get()
	if !reflect.DeepEqual(c.Report, report) || c.LiveHours() != 12 || c.SplitLength() != 10 || c.KeepsRecording() {
		t.Fatalf("the cab's own settings are not shown: %+v", c)
	}

	if err := st.UpdateCabSettings(ctx, "c1", CabSettings{LiveRetentionHours: new(3), ClipRetentionDays: new(7), MaxClipsPerUser: new(20), SplitMinutes: new(4), KeepRecording: new(true)}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateCabSettings(ctx, "c1", CabSettings{Name: new("Renamed")}); err != nil {
		t.Fatal(err)
	}
	c = get()
	if c.LiveHours() != 3 || c.ClipDays() != 7 || c.ClipLimit() != 20 || c.SplitLength() != 4 || !c.KeepsRecording() {
		t.Fatalf("saved = %+v", c)
	}
}

func TestCabStorageFits(t *testing.T) {
	const gb = 1 << 30
	one := CabStorage{SameDrive: true, RecordingsFreeBytes: 20 * gb, DataFreeBytes: 20 * gb, RecordingsBytes: 10 * gb, PreviewBytes: 10 * gb, ClipsBytes: 5 * gb,
		RecordingsBytesPerHour: 2 * gb, PreviewBytesPerHour: 2 * gb, ClipBytesPerDay: 5 * gb}
	two := one
	two.SameDrive = false // recordings: 20 GB to use, the rest: 25 GB
	for _, tc := range []struct {
		s          CabStorage
		live, days int
		want       bool
	}{
		{one, 7, 1, true}, {one, 8, 1, false}, {one, 5, 3, true},
		{two, 10, 1, true}, {two, 11, 1, false}, {two, 10, 2, false},
		{CabStorage{}, 1, 1, false}, // no free space at all
	} {
		if got := tc.s.Fits(tc.live, tc.days); got != tc.want {
			t.Errorf("Fits(%d, %d) same=%v = %v", tc.live, tc.days, tc.s.SameDrive, got)
		}
	}
}
