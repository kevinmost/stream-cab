package events

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/flate"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// RetentionDays is how many days of logs are kept, counting today.
	RetentionDays = 14
	dayFormat     = "2006-01-02"
	// Folder names for events that are not about one cab. They cannot be a cab ID, because of the "_".
	serverDir   = "_server"
	platformDir = "_platform"

	maxEventLine = 16 << 10
	// packRatio is about how much smaller a packed day is.
	packRatio = 20
)

// StoreConfig configures a Store.
type StoreConfig struct {
	Dir string
	// MaxBytes limits the whole store. The oldest day of the cab that uses the most space goes first.
	MaxBytes int64
	// MaxDayBytes limits one cab's file for one day, so that a broken cab cannot push out the others.
	MaxDayBytes int64
	// Compress packs a day once it is over.
	Compress bool
	Now      func() time.Time
}

// Store keeps events in one file per cab per day:
//
//	<dir>/<arcade>/<cab>/2026-12-29.jsonl
//
// On a cab, where there is only one, the files are directly in <dir>.
type Store struct {
	cfg StoreConfig

	mu    sync.Mutex
	files map[string]int64 // path to size
	full  map[string]bool  // files that reached MaxDayBytes
}

// OpenStore opens the store in cfg.Dir, creating the folder if needed.
func OpenStore(cfg StoreConfig) (*Store, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{cfg: cfg, files: map[string]int64{}, full: map[string]bool{}}
	err := filepath.WalkDir(cfg.Dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(path, ".tmp") {
			return os.Remove(path)
		}
		if dayOf(path) != "" {
			info, err := d.Info()
			if err != nil {
				return err
			}
			s.files[path] = info.Size()
		}
		return nil
	})
	return s, err
}

func dayOf(path string) string {
	name := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(path), ".gz"), ".jsonl")
	if !dayRe.MatchString(name) {
		return ""
	}
	return name
}

func (s *Store) dirFor(arcade, cab string) string {
	switch {
	case arcade == "" && cab == "":
		return s.cfg.Dir
	case arcade == "":
		return filepath.Join(s.cfg.Dir, platformDir, serverDir)
	case cab == "":
		return filepath.Join(s.cfg.Dir, arcade, serverDir)
	default:
		return filepath.Join(s.cfg.Dir, arcade, cab)
	}
}

func (s *Store) oldestDay() string {
	return s.cfg.Now().UTC().AddDate(0, 0, -(RetentionDays - 1)).Format(dayFormat)
}

// Append writes events to the files of the cabs and days they belong to, and returns how many it kept.
// It checks every event again.
func (s *Store) Append(evs []Event) (int, error) {
	today, oldest := s.cfg.Now().UTC().Format(dayFormat), s.oldestDay()
	byFile := map[string]*bytes.Buffer{}
	counts := map[string]int{}
	for _, ev := range evs {
		clean, ok := Sanitize(ev)
		if !ok {
			continue
		}
		dir := s.dirFor(clean.Arcade, clean.Cab)
		if clean.Source == SourceServer && dir == s.cfg.Dir {
			dir = filepath.Join(s.cfg.Dir, platformDir, serverDir)
		}
		// The clock of a cab can run ahead.
		day := min(clean.Time.Format(dayFormat), today)
		if day < oldest {
			continue
		}
		line, err := json.Marshal(clean)
		if err != nil || len(line) > maxEventLine {
			continue
		}
		path := filepath.Join(dir, day+".jsonl")
		if byFile[path] == nil {
			byFile[path] = &bytes.Buffer{}
		}
		byFile[path].Write(append(line, '\n'))
		counts[path]++
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	kept := 0
	var failed error
	for path, buf := range byFile {
		size := s.files[path] + s.files[path+".gz"]*packRatio
		if s.cfg.MaxDayBytes > 0 && size+int64(buf.Len()) > s.cfg.MaxDayBytes {
			if !s.full[path] {
				s.full[path] = true
				s.noteDroppedLocked(path, "cab_day_full", "")
			}
			continue
		}
		if err := s.appendLocked(path, buf.Bytes()); err != nil {
			failed = err
			continue
		}
		kept += counts[path]
	}
	s.enforceSizeLocked()
	return kept, failed
}

func (s *Store) appendLocked(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	n, err := f.Write(data)
	s.files[path] += int64(n)
	return errors.Join(err, f.Close())
}

// noteDroppedLocked writes to a cab's log that some of it is missing.
func (s *Store) noteDroppedLocked(path, reason, day string) {
	src := SourceServer
	if filepath.Dir(path) == s.cfg.Dir {
		src = SourceCab
	}
	ev := Event{Time: s.cfg.Now(), Source: src, Kind: LogsDropped, Fields: F{"reason": reason, "day": day}}
	if rel, err := filepath.Rel(s.cfg.Dir, filepath.Dir(path)); err == nil {
		if arcade, cab, ok := strings.Cut(filepath.ToSlash(rel), "/"); ok {
			ev.Arcade, ev.Cab = arcade, cab
		}
	}
	clean, ok := Sanitize(ev)
	if !ok {
		return
	}
	if line, err := json.Marshal(clean); err == nil {
		_ = s.appendLocked(path, append(line, '\n'))
	}
}

// enforceSizeLocked deletes the oldest day of whichever cab uses the most space until the store fits.
func (s *Store) enforceSizeLocked() {
	if s.cfg.MaxBytes <= 0 {
		return
	}
	for range len(s.files) {
		var total int64
		perDir := map[string]int64{}
		for path, size := range s.files {
			total += size
			perDir[filepath.Dir(path)] += size
		}
		if total <= s.cfg.MaxBytes {
			return
		}
		biggest := ""
		for dir, size := range perDir {
			if biggest == "" || size > perDir[biggest] || (size == perDir[biggest] && dir < biggest) {
				biggest = dir
			}
		}
		oldest := ""
		for path := range s.files {
			if filepath.Dir(path) == biggest && (oldest == "" || dayOf(path) < dayOf(oldest)) {
				oldest = path
			}
		}
		if oldest == "" || !s.removeLocked(oldest) {
			return
		}
		today := filepath.Join(biggest, s.cfg.Now().UTC().Format(dayFormat)+".jsonl")
		s.noteDroppedLocked(today, "full", dayOf(oldest))
	}
}

func (s *Store) removeLocked(path string) bool {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	delete(s.files, path)
	delete(s.full, path)
	_ = os.Remove(filepath.Dir(path)) // Only works once the folder is empty.
	return true
}

// Maintain deletes days that are too old and packs the ones that are over. Run it every hour or so.
func (s *Store) Maintain() error {
	s.mu.Lock()
	paths := s.pathsLocked()
	s.mu.Unlock()
	var failed error
	for _, path := range paths {
		failed = errors.Join(failed, s.maintainFile(path)) // Others can use the store between two files.
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.enforceSizeLocked()
	return failed
}

func (s *Store) maintainFile(path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.files[path]; !ok {
		return nil // Deleted in the meantime.
	}
	day := dayOf(path)
	if day < s.oldestDay() {
		if !s.removeLocked(path) {
			return fmt.Errorf("could not delete the log of %s", day)
		}
		return nil
	}
	if s.cfg.Compress && day < s.cfg.Now().UTC().Format(dayFormat) && !strings.HasSuffix(path, ".gz") {
		return s.packLocked(path)
	}
	return nil
}

func (s *Store) pathsLocked() []string {
	paths := make([]string, 0, len(s.files))
	for path := range s.files {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	return paths
}

// packLocked adds a finished day to its compressed file. Events that a cab sent late go to a new plain
// file first, so there can already be a compressed one.
func (s *Store) packLocked(path string) error {
	packed := path + ".gz"
	var evs []Event
	for _, p := range []string{packed, path} {
		more, err := readFile(p)
		if err != nil && !isDamaged(err) {
			return err
		}
		evs = append(evs, more...) // From a damaged file, whatever could still be read.
	}
	tmp := packed + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(f)
	enc := json.NewEncoder(zw)
	enc.SetEscapeHTML(false)
	for _, ev := range tidy(evs) {
		if err = enc.Encode(ev); err != nil {
			break
		}
	}
	err = errors.Join(err, zw.Close(), f.Sync(), f.Close())
	if err == nil {
		err = os.Rename(tmp, packed)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if info, err := os.Stat(packed); err == nil {
		s.files[packed] = info.Size()
	}
	s.removeLocked(path)
	return nil
}

// tidy sorts events by time and leaves out the ones that were sent twice.
func tidy(evs []Event) []Event {
	slices.SortStableFunc(evs, func(a, b Event) int { return a.Time.Compare(b.Time) })
	seen := make(map[string]struct{}, len(evs))
	return slices.DeleteFunc(evs, func(ev Event) bool {
		_, dup := seen[ev.ID]
		seen[ev.ID] = struct{}{}
		return dup
	})
}

// isDamaged reports whether err comes from what is in a file, so that reading it again is no use.
func isDamaged(err error) bool {
	var corrupt flate.CorruptInputError
	return errors.As(err, &corrupt) || errors.Is(err, gzip.ErrHeader) || errors.Is(err, gzip.ErrChecksum) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, bufio.ErrTooLong)
}

func readFile(path string) ([]Event, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var in io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		zr, err := gzip.NewReader(f)
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		in = zr
	}
	return readLines(in)
}

func readLines(in io.Reader) ([]Event, error) {
	var evs []Event
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 4096), 4*maxEventLine)
	for sc.Scan() {
		var ev Event
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue // A line that was cut off by a crash.
		}
		evs = append(evs, ev)
	}
	return evs, sc.Err()
}

// Read returns the events of one cab from start to end, oldest first. An empty cab reads the events of the
// arcade that are not about one cab, and an empty arcade those of the server itself.
func (s *Store) Read(arcade, cab string, start, end time.Time) ([]Event, error) {
	if (arcade != "" && !scopeRe.MatchString(arcade)) || (cab != "" && !scopeRe.MatchString(cab)) {
		return nil, errors.New("not a valid arcade or cab ID")
	}
	dir := s.dirFor(arcade, cab)
	if arcade == "" && cab == "" {
		dir = filepath.Join(s.cfg.Dir, platformDir, serverDir)
	}
	return s.read(dir, start, end)
}

func (s *Store) read(dir string, start, end time.Time) ([]Event, error) {
	// Events of a cab whose clock runs ahead are stored under an earlier day.
	from, to := start.UTC().AddDate(0, 0, -1).Format(dayFormat), end.UTC().Format(dayFormat)
	s.mu.Lock()
	defer s.mu.Unlock()
	var evs []Event
	var failed error
	for _, path := range s.pathsLocked() {
		if day := dayOf(path); filepath.Dir(path) != dir || day < from || day > to {
			continue
		}
		more, err := readFile(path)
		if err != nil {
			failed = errors.Join(failed, err) // Whatever could be read is still useful.
		}
		for _, ev := range more {
			last := ev.Time
			if ev.Last != nil {
				last = *ev.Last
			}
			if !last.Before(start) && !ev.Time.After(end) {
				evs = append(evs, ev)
			}
		}
	}
	return tidy(evs), failed
}

// CabUsage is how much one cab has stored.
type CabUsage struct {
	Arcade string `json:"arcade"`
	Cab    string `json:"cab"`
	Bytes  int64  `json:"bytes"`
	Days   int    `json:"days"`
	Oldest string `json:"oldest"`
	Newest string `json:"newest"`
}

// Usage returns the space each cab uses, the biggest first. Events that are not about one cab have an
// empty Cab, and an empty Arcade if they are about the server.
func (s *Store) Usage() []CabUsage {
	s.mu.Lock()
	defer s.mu.Unlock()
	byDir := map[string]*CabUsage{}
	days := map[string]map[string]struct{}{}
	for path, size := range s.files {
		dir, day := filepath.Dir(path), dayOf(path)
		u := byDir[dir]
		if u == nil {
			u = &CabUsage{Oldest: day, Newest: day}
			if rel, err := filepath.Rel(s.cfg.Dir, dir); err == nil {
				u.Arcade, u.Cab, _ = strings.Cut(filepath.ToSlash(rel), "/")
				if u.Arcade == platformDir || u.Arcade == "." {
					u.Arcade = ""
				}
				if u.Cab == serverDir {
					u.Cab = ""
				}
			}
			byDir[dir], days[dir] = u, map[string]struct{}{}
		}
		u.Bytes += size
		u.Oldest, u.Newest = min(u.Oldest, day), max(u.Newest, day)
		days[dir][day] = struct{}{}
		u.Days = len(days[dir])
	}
	out := make([]CabUsage, 0, len(byDir))
	for _, u := range byDir {
		out = append(out, *u)
	}
	slices.SortFunc(out, func(a, b CabUsage) int {
		return cmp.Or(cmp.Compare(b.Bytes, a.Bytes), cmp.Compare(a.Arcade, b.Arcade), cmp.Compare(a.Cab, b.Cab))
	})
	return out
}

// DeleteArcade deletes all logs of an arcade.
func (s *Store) DeleteArcade(arcade string) error {
	if !scopeRe.MatchString(arcade) {
		return errors.New("not a valid arcade ID")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	dir := filepath.Join(s.cfg.Dir, arcade)
	for path := range s.files {
		if strings.HasPrefix(path, dir+string(filepath.Separator)) {
			delete(s.files, path)
			delete(s.full, path)
		}
	}
	return os.RemoveAll(dir)
}

// Cursor is a place in a cab's own log: everything before it has been sent.
type Cursor struct {
	Day    string `json:"day"`
	Offset int64  `json:"offset"`
}

// End returns the place after the newest event.
func (s *Store) End() Cursor {
	s.mu.Lock()
	defer s.mu.Unlock()
	today := s.cfg.Now().UTC().Format(dayFormat)
	cur := Cursor{Day: today, Offset: s.files[filepath.Join(s.cfg.Dir, today+".jsonl")]}
	return cur
}

// Next returns up to maxEvents events after cur and the place after them. It returns no events once
// everything has been read.
func (s *Store) Next(cur Cursor, maxEvents int) ([]Event, Cursor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	today := s.cfg.Now().UTC().Format(dayFormat)
	if cur.Day > today {
		cur = Cursor{Day: today} // The clock ran ahead and was corrected.
	}
	for _, path := range s.pathsLocked() {
		day := dayOf(path)
		// A file from when the clock ran ahead waits for its day. Going there now would move the cursor back
		// and forth forever.
		if filepath.Dir(path) != s.cfg.Dir || day < cur.Day || day > today {
			continue
		}
		offset := int64(0)
		if day == cur.Day {
			offset = cur.Offset
		}
		if offset >= s.files[path] {
			continue
		}
		evs, read, err := readFrom(path, offset, maxEvents)
		if err != nil {
			return nil, cur, err
		}
		cur = Cursor{Day: day, Offset: offset + read}
		if len(evs) > 0 {
			return evs, cur, nil
		}
	}
	return nil, cur, nil
}

func readFrom(path string, offset int64, maxEvents int) ([]Event, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, 0, err
	}
	var evs []Event
	var read int64
	r := bufio.NewReader(f)
	for len(evs) < maxEvents {
		line, err := r.ReadBytes('\n')
		read += int64(len(line))
		var ev Event
		if json.Unmarshal(line, &ev) == nil {
			evs = append(evs, ev)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return evs, read, err
		}
	}
	return evs, read, nil
}
