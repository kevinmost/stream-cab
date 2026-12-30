package events

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var t0 = time.Date(2026, 12, 29, 22, 0, 0, 0, time.UTC)

// secrets are things that must never be in a log.
var secrets = []string{
	"NOVA", "NOVA#1234", "Maple Example", "maple@example.com", "108234567890123456789",
	"203.0.113.7", "2001:db8::1", `C:\OBS\Robin\2026-12-29.mkv`, "/Users/robin/clips/a.mp4",
	"NOVA Gargoyle S21 946k AA+ RG", "ya29.a0AfH6SMBx", "stream-cab-secret-token", "https://stream.cab/a/goog?token=abc",
	"data:image/jpeg;base64,/9j/4AAQSkZJRg", "964321",
}

func assertNoSecrets(t *testing.T, what string, got []byte) {
	t.Helper()
	lower := strings.ToLower(string(got))
	for _, s := range append([]string{"nova", "maple", "robin", "ya29", "203.0.113", "db8::"}, secrets...) {
		if strings.Contains(lower, strings.ToLower(s)) {
			t.Errorf("%s leaked %q: %s", what, s, got)
		}
	}
}

func TestEveryFieldIsDefined(t *testing.T) {
	used := map[string]bool{}
	for kind, spec := range kinds {
		if !spec.cab && !spec.server {
			t.Errorf("%s has no source", kind)
		}
		for _, f := range spec.fields {
			used[f] = true
			if fieldSpecs[f] == nil {
				t.Errorf("%s uses undefined field %q", kind, f)
			}
		}
	}
	for f := range fieldSpecs {
		if !used[f] {
			t.Errorf("field %q is not used by any event", f)
		}
	}
}

// Puts every secret into every field of every event, including fields that do not exist.
func TestSanitizeNeverLeaks(t *testing.T) {
	names := []string{"title", "user_sub", "player_name", "tag", "raw_tag", "client_ip", "message", "score", "path", "note"}
	for f := range fieldSpecs {
		names = append(names, f)
	}
	for kind := range kinds {
		for _, src := range []Source{SourceCab, SourceServer} {
			for _, secret := range secrets {
				if secret == "NOVA" || secret == "NOVA Gargoyle S21 946k AA+ RG" {
					continue // Looks like a song title. SongTitle has its own test.
				}
				for _, val := range []any{secret, []string{secret}, map[string]any{"x": secret}, errors.New(secret), []byte(secret)} {
					fields := F{}
					for _, n := range names {
						fields[n] = val
					}
					if secret == "Maple Example" || secret == "stream-cab-secret-token" {
						delete(fields, "song")
					}
					ev, ok := Sanitize(Event{
						Time: t0, ID: secret, Source: src, Version: secret, Arcade: secret, Cab: secret,
						Area: Area(secret), Sev: Severity(secret), Kind: kind, Fields: fields,
					})
					if !ok {
						continue
					}
					raw, err := json.Marshal(ev)
					if err != nil {
						t.Fatal(err)
					}
					// An ID made of these characters is a valid arcade name, which is allowed.
					if secret == "108234567890123456789" || secret == "964321" || secret == "stream-cab-secret-token" {
						ev.Arcade, ev.Cab = "", ""
						raw, _ = json.Marshal(ev)
					}
					assertNoSecrets(t, kind, raw)
				}
			}
		}
	}
	if _, ok := Sanitize(Event{Time: t0, Source: SourceCab, Kind: "made_up"}); ok {
		t.Error("an unknown event was accepted")
	}
	if _, ok := Sanitize(Event{Time: t0, Source: SourceCab, Kind: AutoSaved}); ok {
		t.Error("a cab could write a server event")
	}
	if ev, _ := Sanitize(Event{Time: t0, Source: SourceCab, Kind: Problem, Fields: F{"route": "GET /a/nova"}}); ev.Fields["route"] != nil {
		t.Error("a cab could write a route")
	}
}

func TestSanitizeKeepsGoodValues(t *testing.T) {
	id := "7c2a907e-f4ca-426f-8cb7-8d75d681e643"
	ev, ok := Sanitize(Event{Time: t0, Source: SourceCab, Kind: ClipSlice, Version: "v0.6.55", Fields: F{
		"clip_id": id, "part": 1, "chunks": 2, "chunk_start": t0, "chunk_end": t0.Add(5 * time.Minute),
		"in_sec": 300.12345, "out_sec": 427.0, "title": "nope",
	}})
	if !ok {
		t.Fatal("rejected")
	}
	raw, _ := json.Marshal(ev.Fields)
	want := `{"chunk_end":"2026-12-29T22:05:00Z","chunk_start":"2026-12-29T22:00:00Z","chunks":2,"clip_id":"` + id + `","in_sec":300.123,"out_sec":427,"part":1}`
	if string(raw) != want {
		t.Errorf("fields = %s, want %s", raw, want)
	}
	if ev.Area != AreaClips || ev.Sev != SevInfo || ev.Version != "v0.6.55" || !eventIDRe.MatchString(ev.ID) {
		t.Errorf("envelope = %+v", ev)
	}
	// What was read back from a file must pass unchanged.
	var back Event
	line, _ := json.Marshal(ev)
	if err := json.Unmarshal(line, &back); err != nil {
		t.Fatal(err)
	}
	again, _ := Sanitize(back)
	if second, _ := json.Marshal(again); string(second) != string(line) {
		t.Errorf("not stable: %s then %s", line, second)
	}
	for _, bad := range []any{math.NaN(), math.Inf(1), -1, "12"} {
		if ev, _ := Sanitize(Event{Time: t0, Source: SourceCab, Kind: ClipSlice, Fields: F{"in_sec": bad}}); ev.Fields["in_sec"] != nil {
			t.Errorf("in_sec accepted %v", bad)
		}
	}
	if ev, _ := Sanitize(Event{Time: t0, Source: SourceCab, Kind: ClipFailed}); ev.Sev != SevError {
		t.Errorf("a failed clip has severity %q", ev.Sev)
	}
}

func TestSongTitle(t *testing.T) {
	for _, title := range []string{"King's Tomb", "Ultimate Eyes", "POINT ZERO 2", "1948", "Yo! Say!! Fairy!!!", "F(R)IEND", "Love is a Danger Zone pt.2", "베토벤 바이러스"} {
		if got := SongTitle(title, "MAPLE#1234", "WALNUT"); got != title {
			t.Errorf("SongTitle(%q) = %q", title, got)
		}
	}
	for _, title := range []string{
		"NOVA#1234", "NOVA # 1234", "maple", "MAPLE", "Ma-ple", "MAPLE King's Tomb", "someone@example.com", "https://x.y",
		`C:\OBS\a.mkv`, "a/b", "123456", strings.Repeat("a", 81), "", "???", "bad\x00title",
		"203.0.113.7", "2001:db8::1", "ya29.a0AfH6SMBx", "stream.cab", "eyJhbGciOiJIUzI1NiIsInR5cCI6",
	} {
		if got := SongTitle(title, "MAPLE#1234"); got != "" {
			t.Errorf("SongTitle(%q) = %q, want it dropped", title, got)
		}
	}
}

func TestCleanText(t *testing.T) {
	cases := map[string]string{
		"dial tcp 203.0.113.7:443: connect: connection refused":                               "dial tcp … connect: connection refused",
		"OBS StartRecord failed (code 207): NOVA is busy":                                     "obs startrecord failed code 207: … is busy",
		`open C:\OBS\Robin\a.mkv: The process cannot access the file`:                         "open … the process cannot access the file",
		"websocket: close 4009: Maple Example":                                                "websocket: close 4009: …",
		"no document to update: projects/p/databases/d/documents/users/108234567890123456789": "no document to update: …",
		"NOVA#1234": "",
		"1234 5678": "",
		"":          "",
	}
	for in, want := range cases {
		got := CleanText(in)
		if got != want {
			t.Errorf("CleanText(%q) = %q, want %q", in, got, want)
		}
		if again := CleanText(got); again != got {
			t.Errorf("CleanText is not stable: %q then %q", got, again)
		}
	}
	for _, secret := range secrets {
		assertNoSecrets(t, "CleanText", []byte(CleanText("connection to "+secret+" failed: "+secret)))
	}
	if got := CleanText(strings.Repeat("connection refused ", 100)); len(got) > maxErrText {
		t.Errorf("CleanText returned %d characters", len(got))
	}
}

func TestDescribeError(t *testing.T) {
	path := `/home/robin/NOVA.mkv`
	cases := []struct {
		err       error
		code, src string
		text      string
	}{
		{&url.Error{Op: "Post", URL: "https://stream.cab/x?token=NOVA", Err: context.DeadlineExceeded}, "timeout", SrcNetwork, "context deadline exceeded"},
		{fmt.Errorf("heartbeat: %w", &net.DNSError{Err: "no such host", Name: "nova.example"}), "dns", SrcNetwork, "no such host"},
		{&fs.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}, "not_found", SrcDisk, "open file does not exist"},
		{&os.LinkError{Op: "rename", Old: path, New: path, Err: fs.ErrPermission}, "permission", SrcDisk, "rename permission denied"},
		{status.Error(codes.Unavailable, "connection to NOVA lost"), "unavailable", SrcDatabase, "connection to … lost"},
		{context.Canceled, "canceled", SrcProgram, ""},
		{errors.New("could not read the title NOVA"), "other", SrcProgram, ""},
	}
	for _, tc := range cases {
		code, src, text := describeError(tc.err)
		if code != tc.code || src != tc.src || text != tc.text {
			t.Errorf("describeError(%v) = %q %q %q, want %q %q %q", tc.err, code, src, text, tc.code, tc.src, tc.text)
		}
	}
}

func TestPlayerID(t *testing.T) {
	a := PlayerID([]byte("k"), "goog", "108234567890123456789")
	if !playerRe.MatchString(a) || a != PlayerID([]byte("k"), "goog", "108234567890123456789") {
		t.Errorf("PlayerID = %q", a)
	}
	if a == PlayerID([]byte("k"), "other", "108234567890123456789") || a == PlayerID([]byte("k2"), "goog", "108234567890123456789") {
		t.Error("the same player has the same ID with another arcade or key")
	}
	if PlayerID([]byte("k"), "goog", "") != "" {
		t.Error("no account must give no ID")
	}
}

type memory struct{ evs []Event }

func (m *memory) write(evs []Event) error { m.evs = append(m.evs, evs...); return nil }

func TestHandlerRecordsProblemsWithoutTheirText(t *testing.T) {
	var mem memory
	var text bytes.Buffer
	rec := NewRecorder(Options{Source: SourceServer, Version: "v1.2.3", Write: mem.write})
	log := slog.New(NewHandler(slog.NewTextHandler(&text, nil), rec))
	clip := "7c2a907e-f4ca-426f-8cb7-8d75d681e643"

	log.Info("NOVA started playing")
	log.Warn("NOVA Gargoyle could not be saved", "user_sub", "108234567890123456789", "title", "NOVA Gargoyle", "clip_id", clip,
		"arcade", "goog", "cab_id", "piu", "path", secrets[7], "err", &fs.PathError{Op: "open", Path: secrets[7], Err: fs.ErrNotExist})
	log.With("arcade", "goog").WithGroup("g").Error("Maple Example", "clip_id", clip)
	log.Warn("odd types", "err", "NOVA#1234 is a string", "clip_id", 7)
	rec.Close()

	if !strings.Contains(text.String(), "NOVA Gargoyle could not be saved") {
		t.Error("the message is missing from the program's own log")
	}
	if len(mem.evs) != 3 {
		t.Fatalf("got %d events, want 3: %+v", len(mem.evs), mem.evs)
	}
	raw, _ := json.Marshal(mem.evs)
	assertNoSecrets(t, "Handler", raw)
	if strings.Contains(string(raw), "Gargoyle") {
		t.Errorf("the message leaked: %s", raw)
	}
	ev := mem.evs[0]
	at, _ := ev.Fields["at"].(string)
	if !strings.HasPrefix(at, "internal/events/events_test.go:") || ev.Fields["err_code"] != "not_found" || ev.Fields["clip_id"] != clip ||
		ev.Arcade != "goog" || ev.Cab != "piu" || ev.Area != AreaClips || ev.Sev != SevWarn || ev.Version != "v1.2.3" {
		t.Errorf("event = %+v", ev)
	}
	if mem.evs[1].Sev != SevError || mem.evs[1].Arcade != "goog" || mem.evs[1].Fields["clip_id"] != nil {
		t.Errorf("event with a group = %+v", mem.evs[1])
	}
}

func TestRecorderCountsRepeats(t *testing.T) {
	var mem memory
	now := t0
	rec := NewRecorder(Options{Source: SourceCab, Write: mem.write, Now: func() time.Time { return now }})
	at := func(sec int, fields F) {
		rec.record(Event{Time: t0.Add(time.Duration(sec) * time.Second), Kind: Problem, Sev: SevWarn, Fields: fields})
	}
	same := F{"err_code": "timeout"}
	for i := range 10 {
		at(i, same)
	}
	at(10, F{"err_code": "refused"})
	at(70, same) // More than a minute later, so it is written again.
	rec.Close()

	var got []string
	for _, ev := range mem.evs {
		got = append(got, fmt.Sprintf("%s@%d+%d", ev.Fields["err_code"], int(ev.Time.Sub(t0).Seconds()), ev.Repeats))
	}
	want := "timeout@0+0 refused@10+0 timeout@1+8 timeout@70+0"
	if strings.Join(got, " ") != want {
		t.Errorf("events = %v, want %s", got, want)
	}
	rec.Record(Problem, same) // After Close, and on nil: nothing happens.
	rec.Flush()
	var none *Recorder
	none.Record(Problem, same)
	none.Flush()
	none.Close()
}

func TestRecorderCopesWithTheClock(t *testing.T) {
	var mem memory
	rec := NewRecorder(Options{Source: SourceCab, Write: mem.write, Now: func() time.Time { return t0 }})
	for _, sec := range []int{10, 12, 11, 9, -600, -590} { // Two events swap places, and then the clock is set back.
		rec.record(Event{Time: t0.Add(time.Duration(sec) * time.Second), Kind: Problem, Sev: SevWarn, Fields: F{"err_code": "timeout"}})
	}
	rec.Close()
	var got []string
	for _, ev := range mem.evs {
		last := ev.Time
		if ev.Last != nil {
			last = *ev.Last
		}
		got = append(got, fmt.Sprintf("%d..%d+%d", int(ev.Time.Sub(t0).Seconds()), int(last.Sub(t0).Seconds()), ev.Repeats))
	}
	if want := "10..10+0 9..12+2 -600..-600+0 -590..-590+0"; strings.Join(got, " ") != want {
		t.Errorf("events = %v, want %s", got, want)
	}
}

func TestRecorderFollowsLevels(t *testing.T) {
	var mem memory
	levels := Levels{AreaClips: LevelErrors, AreaUploads: LevelOff}
	rec := NewRecorder(Options{Source: SourceCab, Write: mem.write, Allow: levels.Allows})
	rec.Record(ClipExtracted, nil)
	rec.Record(ClipFailed, nil)
	rec.Record(UploadFailed, nil)
	rec.Record(OBSState, F{"state": "connected"})
	rec.Close()
	if len(mem.evs) != 2 || mem.evs[0].Kind != ClipFailed || mem.evs[1].Kind != OBSState {
		t.Errorf("events = %+v", mem.evs)
	}
}

func problemAt(ts time.Time, arcade, cab string, sec int) Event {
	return Event{Time: ts, ID: fmt.Sprintf("%016x", ts.UnixNano()), Source: SourceServer, Kind: AutoSaveSkipped,
		Arcade: arcade, Cab: cab, Fields: F{"reason": "clip_limit", "side": "P1", "song_start": t0.Add(time.Duration(sec) * time.Second)}}
}

func TestStorePacksExpiresAndMergesLateEvents(t *testing.T) {
	now := t0
	dir := t.TempDir()
	open := func() *Store {
		s, err := OpenStore(StoreConfig{Dir: dir, Compress: true, Now: func() time.Time { return now }})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	first := problemAt(t0, "goog", "piu", 1)
	old := problemAt(t0.AddDate(0, 0, -RetentionDays), "goog", "piu", 1)
	if n, err := s.Append([]Event{first, old, {Kind: "made_up", Time: t0}}); n != 1 || err != nil {
		t.Fatalf("Append = %d, %v", n, err)
	}

	now = t0.AddDate(0, 0, 1)
	if err := s.Maintain(); err != nil {
		t.Fatal(err)
	}
	packed := filepath.Join(dir, "goog", "piu", "2026-12-29.jsonl.gz")
	if _, err := os.Stat(packed); err != nil {
		t.Fatalf("the finished day was not packed: %v", err)
	}

	// A cab that was offline sends the rest of yesterday, including one event it had already sent.
	late := problemAt(t0.Add(-time.Hour), "goog", "piu", 2)
	if n, err := s.Append([]Event{first, late}); n != 2 || err != nil {
		t.Fatalf("Append = %d, %v", n, err)
	}
	check := func(when string, s *Store) {
		t.Helper()
		evs, err := s.Read("goog", "piu", t0.Add(-2*time.Hour), now)
		if err != nil || len(evs) != 2 || evs[0].ID != late.ID || evs[1].ID != first.ID {
			t.Errorf("%s: Read = %+v, %v", when, evs, err)
		}
	}
	check("before packing", s)
	if err := s.Maintain(); err != nil {
		t.Fatal(err)
	}
	check("after packing", s)
	s = open()
	check("after a restart", s)
	if u := s.Usage(); len(u) != 1 || u[0].Arcade != "goog" || u[0].Cab != "piu" || u[0].Days != 1 || u[0].Oldest != "2026-12-29" {
		t.Errorf("Usage = %+v", u)
	}

	now = t0.AddDate(0, 0, RetentionDays-1)
	_ = s.Maintain()
	check("on the last day", s)
	now = t0.AddDate(0, 0, RetentionDays)
	if err := s.Maintain(); err != nil {
		t.Fatal(err)
	}
	if evs, _ := s.Read("goog", "piu", t0.Add(-2*time.Hour), now); len(evs) != 0 {
		t.Errorf("logs were kept for more than %d days: %+v", RetentionDays, evs)
	}
	if _, err := os.Stat(filepath.Dir(packed)); !os.IsNotExist(err) {
		t.Errorf("the empty folder is still there: %v", err)
	}
}

func TestStoreMakesRoomByDeletingTheBiggestCabsOldestDay(t *testing.T) {
	now := t0
	s, err := OpenStore(StoreConfig{Dir: t.TempDir(), MaxBytes: 30_000, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	quiet := problemAt(t0.AddDate(0, 0, -5), "goog", "quiet", 1)
	if _, err := s.Append([]Event{quiet}); err != nil {
		t.Fatal(err)
	}
	for day := -4; day <= 0; day++ {
		for i := range 40 {
			if _, err := s.Append([]Event{problemAt(t0.AddDate(0, 0, day).Add(time.Duration(i)*time.Second), "goog", "noisy", i)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	var total int64
	for _, u := range s.Usage() {
		total += u.Bytes
	}
	if total > 30_000 {
		t.Errorf("the store holds %d bytes", total)
	}
	if evs, _ := s.Read("goog", "quiet", t0.AddDate(0, 0, -6), t0); len(evs) != 1 {
		t.Error("the quiet cab lost its log to the noisy one")
	}
	evs, _ := s.Read("goog", "noisy", t0.AddDate(0, 0, -6), t0.Add(time.Hour))
	noted := false
	for _, ev := range evs {
		noted = noted || (ev.Kind == LogsDropped && ev.Fields["reason"] == "full" && ev.Fields["day"] == "2026-12-25")
	}
	if !noted {
		t.Error("the log does not say that a day is missing")
	}
}

func TestStoreLimitsOneCabsDay(t *testing.T) {
	s, err := OpenStore(StoreConfig{Dir: t.TempDir(), MaxDayBytes: 2_000, Now: func() time.Time { return t0 }})
	if err != nil {
		t.Fatal(err)
	}
	kept := 0
	for i := range 100 {
		n, err := s.Append([]Event{problemAt(t0.Add(-time.Duration(i)*time.Second), "goog", "piu", i)})
		if err != nil {
			t.Fatal(err)
		}
		kept += n
	}
	evs, _ := s.Read("goog", "piu", t0.Add(-time.Hour), t0)
	if kept == 0 || kept >= 20 || len(evs) != kept+1 || evs[len(evs)-1].Fields["reason"] != "cab_day_full" {
		t.Errorf("kept %d, read %d", kept, len(evs))
	}
}

func TestStoreCountsPackedEventsAgainstTheDay(t *testing.T) {
	now := t0
	s, err := OpenStore(StoreConfig{Dir: t.TempDir(), MaxDayBytes: 20_000, Compress: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	sent := 0
	send := func() (kept int) {
		t.Helper()
		for range 200 {
			sent++
			n, err := s.Append([]Event{problemAt(t0.Add(-time.Duration(sent)*time.Second), "goog", "piu", sent)})
			if err != nil {
				t.Fatal(err)
			}
			kept += n
		}
		return kept
	}
	first := send()
	now = t0.AddDate(0, 0, 1)
	if err := s.Maintain(); err != nil {
		t.Fatal(err)
	}
	if again := send(); first < 50 || again > first/2 {
		t.Errorf("kept %d events before packing the day and %d more after it", first, again)
	}
}

func TestStoreSavesWhatItCanFromADamagedFile(t *testing.T) {
	now := t0
	dir := t.TempDir()
	open := func() *Store {
		s, err := OpenStore(StoreConfig{Dir: dir, Compress: true, Now: func() time.Time { return now }})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	for i := range 2000 {
		if _, err := s.Append([]Event{problemAt(t0.Add(-time.Duration(i)*time.Second), "goog", "piu", i*7919)}); err != nil {
			t.Fatal(err)
		}
	}
	now = t0.AddDate(0, 0, 1)
	if err := s.Maintain(); err != nil {
		t.Fatal(err)
	}
	packed := filepath.Join(dir, "goog", "piu", "2026-12-29.jsonl.gz")
	info, err := os.Stat(packed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(packed, info.Size()/2); err != nil {
		t.Fatal(err)
	}

	s = open()
	late := problemAt(t0.Add(time.Minute), "goog", "piu", 1)
	if _, err := s.Append([]Event{late}); err != nil {
		t.Fatal(err)
	}
	if evs, err := s.Read("goog", "piu", t0.Add(-time.Hour), now); err == nil || len(evs) == 0 || evs[len(evs)-1].ID != late.ID {
		t.Errorf("reading a damaged file = %d events, %v", len(evs), err)
	}
	if err := s.Maintain(); err != nil {
		t.Fatalf("the damaged file stops packing: %v", err)
	}
	evs, err := s.Read("goog", "piu", t0.Add(-time.Hour), now)
	if err != nil || len(evs) < 100 || len(evs) > 2000 || evs[len(evs)-1].ID != late.ID {
		t.Errorf("after packing = %d events, %v", len(evs), err)
	}
}

func TestStoreRejectsPathsOutsideIt(t *testing.T) {
	s, err := OpenStore(StoreConfig{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"..", "../x", "a/b", "_server", ""} {
		if _, err := s.Read(bad, "..", t0, t0); err == nil {
			t.Errorf("Read accepted %q", bad)
		}
		if s.DeleteArcade(bad) == nil {
			t.Errorf("DeleteArcade accepted %q", bad)
		}
	}
	ev := problemAt(time.Now(), "../../x", "..", 1)
	if _, err := s.Append([]Event{ev}); err != nil {
		t.Fatal(err)
	}
	if u := s.Usage(); len(u) != 1 || u[0].Arcade != "" || u[0].Cab != "" {
		t.Errorf("Usage = %+v", u)
	}
}

func TestCursorReadsEachEventOnce(t *testing.T) {
	now := t0
	s, err := OpenStore(StoreConfig{Dir: t.TempDir(), Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	add := func(kind string) {
		t.Helper()
		if n, err := s.Append([]Event{{Time: now, Source: SourceCab, Kind: kind}}); n != 1 || err != nil {
			t.Fatalf("Append = %d, %v", n, err)
		}
	}
	add(SongStarted)
	cur := s.End() // Sending is switched on here, so the first event is not sent.
	add(SongEnded)
	add(ClipClaimed)
	now = t0.AddDate(0, 0, 1)
	add(ClipExtracted)

	var got []string
	for {
		evs, next, err := s.Next(cur, 1)
		if err != nil {
			t.Fatal(err)
		}
		cur = next
		if len(evs) == 0 {
			break
		}
		got = append(got, evs[0].Kind)
	}
	if want := []string{SongEnded, ClipClaimed, ClipExtracted}; strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("events = %v, want %v", got, want)
	}
	add(OBSState)
	if evs, _, _ := s.Next(cur, 10); len(evs) != 1 || evs[0].Kind != OBSState {
		t.Errorf("Next = %+v", evs)
	}
	// The clock was a week ahead and is now right again.
	if evs, _, _ := s.Next(Cursor{Day: "2027-01-06", Offset: 10}, 10); len(evs) != 2 {
		t.Errorf("Next with a cursor in the future = %+v", evs)
	}
}

func TestCursorIgnoresFilesFromTheFuture(t *testing.T) {
	now := t0.AddDate(0, 0, 7) // The clock starts a week ahead.
	s, err := OpenStore(StoreConfig{Dir: t.TempDir(), Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	add := func(kind string) {
		t.Helper()
		if n, err := s.Append([]Event{{Time: now, Source: SourceCab, Kind: kind}}); n != 1 || err != nil {
			t.Fatalf("Append = %d, %v", n, err)
		}
	}
	add(SongStarted)
	cur := s.End()
	now = t0
	add(SongEnded)
	var got []string
	for range 10 {
		evs, next, err := s.Next(cur, 1)
		if err != nil {
			t.Fatal(err)
		}
		cur = next
		for _, ev := range evs {
			got = append(got, ev.Kind)
		}
	}
	if strings.Join(got, " ") != SongEnded {
		t.Errorf("sent %v, want one %s", got, SongEnded)
	}
}

func TestRecordingABrokenErrorIsHarmless(t *testing.T) {
	var none *fs.PathError
	for _, err := range []error{none, &fs.PathError{Op: "open"}, &net.OpError{Op: "dial"}, fmt.Errorf("saving: %w", none)} {
		f := F{}
		f.AddError(err)
		if f["err_code"] == nil || f["err_text"] != "" {
			t.Errorf("%T = %v", err, f)
		}
	}
}
