package media

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestAffordableRetention(t *testing.T) {
	const gb = 1 << 30
	h := time.Hour
	for name, tc := range map[string]struct {
		configured, span time.Duration
		drives           []Drive
		want             time.Duration
	}{
		"plenty":               {6 * h, 6 * h, []Drive{{100 * gb, 5 * gb}}, 6 * h},
		"room to grow":         {6 * h, 2 * h, []Drive{{20 * gb, 5 * gb}}, 4 * h},
		"over the reserve":     {6 * h, 5 * h, []Drive{{5 * gb, 5 * gb}}, 4 * h},
		"never below one hour": {6 * h, 2 * h, []Drive{{0, 1 * gb}}, h},
		"tightest drive wins":  {6 * h, 3 * h, []Drive{{100 * gb, 5 * gb}, {10 * gb, 5 * gb}}, 3 * h},
		"unknown rate, full":   {6 * h, 0, []Drive{{1 * gb, 0}}, h},
		"unknown rate, free":   {6 * h, 0, []Drive{{50 * gb, 0}}, 6 * h},
	} {
		if got := AffordableRetention(tc.configured, tc.span, 10*gb, tc.drives...); got != tc.want {
			t.Errorf("%s = %s, want %s", name, got, tc.want)
		}
	}
}

func TestRetentionLimit(t *testing.T) {
	m := NewDVRManager(t.TempDir(), 6*time.Hour, "", "", "", "", "", "", nil)
	m.LimitRetention(2 * time.Hour)
	if m.Retention() != 2*time.Hour || m.ConfiguredRetention() != 6*time.Hour {
		t.Fatal("limit not applied")
	}
	m.SetRetention(time.Hour)
	if m.Retention() != time.Hour {
		t.Fatal("a limit must not lengthen the retention")
	}
}

func TestClipFiles(t *testing.T) {
	dir := t.TempDir()
	m := NewDVRManager(t.TempDir(), 0, dir, "", "", "", "", "", nil)
	now := time.Now()
	write := func(name string, size int, age time.Duration) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	write("new.mp4", 100, time.Minute)
	if total, perDay := m.ClipUsage(now); total != 100 || perDay != 0 {
		t.Fatalf("usage with one new clip = %d, %d", total, perDay)
	}
	write("old.mp4", 300, 48*time.Hour)
	write("old.jpg", 0, 48*time.Hour)
	write("ancient.mp4", 1000, 20*24*time.Hour)
	if total, perDay := m.ClipUsage(now); total != 1400 || perDay != 200 {
		t.Fatalf("usage = %d, %d", total, perDay)
	}
	ids := m.ClipIDs(now.Add(-10 * time.Minute))
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"ancient", "old"}) {
		t.Fatalf("ids = %v", ids)
	}
	if err := m.RemoveClip("old"); err != nil {
		t.Fatal(err)
	}
	if err := m.RemoveClip("old"); err != nil {
		t.Fatalf("removing twice: %v", err)
	}
	if err := m.RemoveClip("../new"); err == nil {
		t.Fatal("accepted a path")
	}
	left, _ := os.ReadDir(dir)
	if len(left) != 2 {
		t.Fatalf("%d files left", len(left))
	}
}

func TestDiskUsageOfMissingFolder(t *testing.T) {
	dir := t.TempDir()
	a, err := DiskUsageOf(filepath.Join(dir, "not", "yet"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := DiskUsageOf(dir)
	if err != nil || a.Volume != b.Volume || a.TotalBytes <= 0 || a.FreeBytes <= 0 {
		t.Fatalf("%+v %+v %v", a, b, err)
	}
}
