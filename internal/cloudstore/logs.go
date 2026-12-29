package cloudstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/iterator"
)

// LogSettings is what a super-admin chose to keep in the diagnostic log. The zero value keeps everything.
type LogSettings struct {
	Disabled bool `json:"disabled" firestore:"disabled"`
	// Areas maps an area to "off", "errors" or "all". An area that is missing counts as "all".
	Areas     map[string]string `json:"areas" firestore:"areas"`
	UpdatedAt time.Time         `json:"updated_at" firestore:"updated_at"`
}

// ReportRetention is how long a player's problem report is kept.
const ReportRetention = 14 * 24 * time.Hour

// ProblemReport is a problem that a player reported, with the log events around it. It is found by its
// short code. Unlike the log, it belongs to an account and is deleted with it.
type ProblemReport struct {
	Code       string    `json:"code" firestore:"code"`
	ArcadeSlug string    `json:"arcade_slug" firestore:"arcade_slug"`
	CabID      string    `json:"cab_id" firestore:"cab_id"`
	ClipID     string    `json:"clip_id,omitempty" firestore:"clip_id"`
	UserSub    string    `json:"-" firestore:"user_sub"`
	Problem    string    `json:"problem" firestore:"problem"`
	Note       string    `json:"note,omitempty" firestore:"note"`
	StartTime  time.Time `json:"start_time" firestore:"start_time"`
	EndTime    time.Time `json:"end_time" firestore:"end_time"`
	// FactsJSON describes the clip, song and cab as they were when the report was made.
	FactsJSON string `json:"-" firestore:"facts_json"`
	// EventsGz is a gzipped JSON array of log events, in case the log is gone when the report is read.
	EventsGz  []byte    `json:"-" firestore:"events_gz"`
	CreatedAt time.Time `json:"created_at" firestore:"created_at"`
	ExpiresAt time.Time `json:"expires_at" firestore:"expires_at"`
}

const logsSchema = `
CREATE TABLE IF NOT EXISTS log_settings (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	settings_json TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS problem_reports (
	code TEXT PRIMARY KEY,
	arcade_slug TEXT NOT NULL,
	cab_id TEXT NOT NULL,
	clip_id TEXT NOT NULL DEFAULT '',
	user_sub TEXT NOT NULL,
	problem TEXT NOT NULL,
	note TEXT NOT NULL DEFAULT '',
	start_time INTEGER NOT NULL DEFAULT 0,
	end_time INTEGER NOT NULL DEFAULT 0,
	facts_json TEXT NOT NULL DEFAULT '',
	events_gz BLOB,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_problem_reports_user ON problem_reports(user_sub, created_at);
`

func (s *SQLiteStore) GetLogSettings(ctx context.Context) (LogSettings, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT settings_json FROM log_settings WHERE id = 1`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return LogSettings{}, nil
	}
	if err != nil {
		return LogSettings{}, err
	}
	var ls LogSettings
	err = json.Unmarshal([]byte(raw), &ls)
	return ls, err
}

func (s *SQLiteStore) SetLogSettings(ctx context.Context, ls LogSettings) error {
	raw, err := json.Marshal(ls)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO log_settings (id, settings_json) VALUES (1, ?)
ON CONFLICT(id) DO UPDATE SET settings_json=excluded.settings_json`, string(raw))
	return err
}

func (s *SQLiteStore) CreateProblemReport(ctx context.Context, r ProblemReport) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO problem_reports (code, arcade_slug, cab_id, clip_id, user_sub, problem, note, start_time, end_time, facts_json, events_gz, created_at, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.Code, r.ArcadeSlug, r.CabID, r.ClipID, r.UserSub, r.Problem, r.Note, unixNanoOrZero(r.StartTime), unixNanoOrZero(r.EndTime),
		r.FactsJSON, r.EventsGz, unixNanoOrZero(r.CreatedAt), unixNanoOrZero(r.ExpiresAt))
	if isSQLiteUniqueErr(err) {
		return ErrAlreadyExists
	}
	return err
}

func (s *SQLiteStore) GetProblemReport(ctx context.Context, code string) (ProblemReport, error) {
	var (
		r                            ProblemReport
		start, end, created, expires int64
	)
	err := s.db.QueryRowContext(ctx, `
SELECT code, arcade_slug, cab_id, clip_id, user_sub, problem, note, start_time, end_time, facts_json, events_gz, created_at, expires_at
FROM problem_reports WHERE code = ?`, code).Scan(
		&r.Code, &r.ArcadeSlug, &r.CabID, &r.ClipID, &r.UserSub, &r.Problem, &r.Note, &start, &end, &r.FactsJSON, &r.EventsGz, &created, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return ProblemReport{}, ErrNotFound
	}
	r.StartTime, r.EndTime = fromUnixNano(start), fromUnixNano(end)
	r.CreatedAt, r.ExpiresAt = fromUnixNano(created), fromUnixNano(expires)
	return r, err
}

func (s *SQLiteStore) CountProblemReports(ctx context.Context, userSub string, since time.Time) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM problem_reports WHERE user_sub = ? AND created_at >= ?`,
		userSub, unixNanoOrZero(since)).Scan(&n)
	return n, err
}

// The super-admin list is in another document that is always replaced as a whole.
func (s *FirestoreStore) logSettingsRef() *firestore.DocumentRef {
	return s.client.Collection("platform_config").Doc("logging")
}

func (s *FirestoreStore) GetLogSettings(ctx context.Context) (LogSettings, error) {
	snap, err := s.logSettingsRef().Get(ctx)
	if isNotFoundErr(err) {
		return LogSettings{}, nil
	}
	if err != nil {
		return LogSettings{}, err
	}
	var ls LogSettings
	err = snap.DataTo(&ls)
	return ls, err
}

func (s *FirestoreStore) SetLogSettings(ctx context.Context, ls LogSettings) error {
	_, err := s.logSettingsRef().Set(ctx, ls)
	return err
}

func (s *FirestoreStore) CreateProblemReport(ctx context.Context, r ProblemReport) error {
	_, err := s.client.Collection("problem_reports").Doc(r.Code).Create(ctx, r)
	if isAlreadyExistsErr(err) {
		return ErrAlreadyExists
	}
	return err
}

func (s *FirestoreStore) GetProblemReport(ctx context.Context, code string) (ProblemReport, error) {
	if code == "" {
		return ProblemReport{}, ErrNotFound
	}
	snap, err := s.client.Collection("problem_reports").Doc(code).Get(ctx)
	if isNotFoundErr(err) {
		return ProblemReport{}, ErrNotFound
	}
	if err != nil {
		return ProblemReport{}, err
	}
	var r ProblemReport
	err = snap.DataTo(&r)
	r.StartTime, r.EndTime = r.StartTime.UTC(), r.EndTime.UTC()
	r.CreatedAt, r.ExpiresAt = r.CreatedAt.UTC(), r.ExpiresAt.UTC()
	return r, err
}

func (s *FirestoreStore) CountProblemReports(ctx context.Context, userSub string, since time.Time) (int, error) {
	// Filtering by time here avoids a composite index. A player has few reports, and only their dates are read.
	it := s.client.Collection("problem_reports").Where("user_sub", "==", userSub).Select("created_at").Documents(ctx)
	defer it.Stop()
	n := 0
	for {
		snap, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return n, nil
		}
		if err != nil {
			return 0, err
		}
		if at, _ := snap.Data()["created_at"].(time.Time); !at.Before(since) {
			n++
		}
	}
}

func (c *CachedStore) GetLogSettings(ctx context.Context) (LogSettings, error) {
	ls, err := c.inner.GetLogSettings(ctx)
	ls.Areas = maps.Clone(ls.Areas)
	return ls, err
}

func (c *CachedStore) SetLogSettings(ctx context.Context, ls LogSettings) error {
	return c.inner.SetLogSettings(ctx, ls)
}

func (c *CachedStore) CreateProblemReport(ctx context.Context, r ProblemReport) error {
	return c.inner.CreateProblemReport(ctx, r)
}

func (c *CachedStore) GetProblemReport(ctx context.Context, code string) (ProblemReport, error) {
	return c.inner.GetProblemReport(ctx, code)
}

func (c *CachedStore) CountProblemReports(ctx context.Context, userSub string, since time.Time) (int, error) {
	return c.inner.CountProblemReports(ctx, userSub, since)
}
