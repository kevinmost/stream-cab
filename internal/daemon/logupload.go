package daemon

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/events"
)

const (
	sendLogsCommandType    = "send_logs"
	logUploadStateFilename = "upload.json"
	logUploadInterval      = time.Minute
	logMaintainInterval    = time.Hour
	// sendLogsTimeout ends before the server stops accepting a one-time upload.
	sendLogsTimeout   = 25 * time.Minute
	logBatchEvents    = 1000
	logBatchAttempts  = 4
	logBatchRetryBase = 5 * time.Second
)

// errLogUploadOff means that the server does not take this cab's events.
var errLogUploadOff = errors.New("the server does not accept this cab's logs")

// logUploader sends the diagnostic log that this cab keeps on its own disk to the server, but only while
// an admin of the arcade allows it. The log itself is always kept, for two weeks.
type logUploader struct {
	store     *events.Store
	rec       *events.Recorder
	statePath string
	logger    *slog.Logger
	send      func(ctx context.Context, cmdID string, evs []events.Event) (kept int, err error)
	retryBase time.Duration

	mu     sync.Mutex
	state  logUploadState
	gen    int // changes whenever uploading is switched, so that a batch in progress cannot move the cursor
	levels events.Levels
	// failing is only used by run.
	failing bool
}

// logUploadState is kept on disk so that uploading goes on where it stopped after a restart.
type logUploadState struct {
	On     bool          `json:"on"`
	Cursor events.Cursor `json:"cursor"`
}

func newLogUploader(store *events.Store, rec *events.Recorder, dir string, logger *slog.Logger,
	send func(ctx context.Context, cmdID string, evs []events.Event) (int, error)) *logUploader {
	u := &logUploader{
		store: store, rec: rec, statePath: filepath.Join(dir, logUploadStateFilename), logger: logger,
		send: send, retryBase: logBatchRetryBase,
	}
	raw, err := os.ReadFile(u.statePath)
	if err == nil {
		err = json.Unmarshal(raw, &u.state)
	}
	if err != nil {
		u.state = logUploadState{}
		if !errors.Is(err, os.ErrNotExist) {
			logger.Info("Ignoring the saved log upload state", "path", u.statePath, "err", err)
		}
	}
	return u
}

// set applies the answer to a heartbeat. A nil on changes nothing, because the server does not know yet
// or is too old. Events from before uploading was turned on are not sent.
func (u *logUploader) set(on *bool, levels events.Levels) {
	if u == nil || on == nil {
		return
	}
	u.mu.Lock()
	u.levels = levels
	changed := u.state.On != *on
	u.mu.Unlock()
	if !changed {
		return
	}
	next := logUploadState{On: *on}
	if *on {
		u.rec.Flush()
		next.Cursor = u.store.End()
	}
	u.mu.Lock()
	u.state = next
	u.gen++
	u.saveLocked()
	u.mu.Unlock()
	u.logger.Info("Log upload changed by an admin", "on", *on)
	u.rec.Record(events.SettingChanged, events.F{"setting": "log_upload", "on": *on})
}

func (u *logUploader) saveLocked() {
	raw, err := json.Marshal(u.state)
	if err == nil {
		tmp := u.statePath + ".tmp"
		if err = os.WriteFile(tmp, raw, 0o600); err == nil {
			err = os.Rename(tmp, u.statePath)
		}
	}
	if err != nil {
		u.logger.Info("Could not save the log upload state", "path", u.statePath, "err", err)
	}
}

// run uploads new events every minute until ctx ends, and deletes old ones.
func (u *logUploader) run(ctx context.Context) {
	upload := time.NewTicker(logUploadInterval)
	defer upload.Stop()
	maintain := time.NewTicker(logMaintainInterval)
	defer maintain.Stop()
	u.maintain()
	for {
		select {
		case <-ctx.Done():
			return
		case <-maintain.C:
			u.maintain()
		case <-upload.C:
			err := u.uploadNew(ctx)
			if ctx.Err() != nil {
				return
			}
			// These are not warnings, because a warning would be one more event to upload.
			if err != nil && !u.failing {
				u.logger.Info("Could not upload the log; trying again every minute", "err", err)
			} else if err == nil && u.failing {
				u.logger.Info("Log upload works again")
			}
			u.failing = err != nil
		}
	}
}

func (u *logUploader) maintain() {
	if err := u.store.Maintain(); err != nil {
		u.logger.Info("Could not tidy up the diagnostic log", "err", err)
	}
}

// uploadNew sends everything since the last upload.
func (u *logUploader) uploadNew(ctx context.Context) error {
	for {
		u.mu.Lock()
		state, gen, levels := u.state, u.gen, u.levels
		u.mu.Unlock()
		if !state.On {
			return nil
		}
		evs, next, err := u.store.Next(state.Cursor, logBatchEvents)
		if err != nil {
			return err
		}
		if next == state.Cursor {
			return nil
		}
		if evs = allowedEvents(evs, levels); len(evs) > 0 {
			if _, err := u.send(ctx, "", evs); err != nil && !isRejectedBatch(err) {
				return err
			}
		}
		u.mu.Lock()
		if u.gen != gen {
			u.mu.Unlock()
			return nil
		}
		u.state.Cursor = next
		u.saveLocked()
		u.mu.Unlock()
	}
}

// sendRecent sends everything that is still on this cab, whether or not uploading is on. It returns how
// many events the server kept.
func (u *logUploader) sendRecent(ctx context.Context, cmdID string) (int, error) {
	u.rec.Flush()
	u.mu.Lock()
	levels := u.levels
	u.mu.Unlock()
	end := u.store.End()
	total := 0
	for cur := (events.Cursor{}); ; {
		evs, next, err := u.store.Next(cur, logBatchEvents)
		if err != nil {
			return total, err
		}
		if next == cur {
			return total, nil
		}
		cur = next
		if evs = allowedEvents(evs, levels); len(evs) > 0 {
			kept, err := u.sendWithRetry(ctx, cmdID, evs)
			if err != nil {
				return total, err
			}
			total += kept
		}
		if cur.Day == end.Day && cur.Offset >= end.Offset {
			return total, nil // Whatever was logged since the start can wait.
		}
	}
}

func (u *logUploader) sendWithRetry(ctx context.Context, cmdID string, evs []events.Event) (int, error) {
	for attempt := 1; ; attempt++ {
		kept, err := u.send(ctx, cmdID, evs)
		switch {
		case err == nil:
			return kept, nil
		case isRejectedBatch(err):
			return 0, nil
		case attempt == logBatchAttempts || errors.Is(err, errLogUploadOff) || ctx.Err() != nil:
			return 0, err
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(u.retryBase << (attempt - 1)):
		}
	}
}

func allowedEvents(evs []events.Event, levels events.Levels) []events.Event {
	return slices.DeleteFunc(evs, func(ev events.Event) bool { return !levels.Allows(ev.Area, ev.Sev) })
}

// isRejectedBatch reports whether the server will never accept a batch, so that sending it again is no use.
func isRejectedBatch(err error) bool {
	var statusErr *httpStatusError
	return errors.As(err, &statusErr) &&
		(statusErr.statusCode == http.StatusBadRequest || statusErr.statusCode == http.StatusRequestEntityTooLarge)
}

// postEvents sends one batch of events. cmdID is the admin's request that it answers, if any.
func (d *Daemon) postEvents(ctx context.Context, cmdID string, evs []events.Event) (int, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	err := json.NewEncoder(gz).Encode(struct {
		CommandID string         `json:"cmd_id,omitempty"`
		Events    []events.Event `json:"events"`
	}{cmdID, evs})
	if err := errors.Join(err, gz.Close()); err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/events", &buf)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	resp, err := d.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusForbidden:
		return 0, errLogUploadOff
	default:
		return 0, &httpStatusError{op: "upload log", statusCode: resp.StatusCode, body: strings.TrimSpace(string(body))}
	}
	var reply struct {
		Kept int `json:"kept"`
	}
	_ = json.Unmarshal(body, &reply)
	return reply.Kept, nil
}

func (d *Daemon) executeSendLogs(ctx context.Context, cmd cloudstore.Command) {
	fail := func(msg string) { _ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandFailed, msg, msg) }
	if d.logUpload == nil {
		fail("This cab does not keep a log.")
		return
	}
	if err := d.reportCommand(ctx, cmd.ID, cloudstore.CommandRunning, "Sending logs…", ""); err != nil {
		return
	}
	opCtx, cancel := context.WithTimeout(ctx, sendLogsTimeout)
	defer cancel()
	sent, err := d.logUpload.sendRecent(opCtx, cmd.ID)
	if err != nil {
		d.logger.Warn("Could not send recent logs", "cmd_id", cmd.ID, "sent", sent, "err", err)
		if errors.Is(err, errLogUploadOff) {
			fail("The server did not accept the logs. Logging may be turned off.")
		} else {
			fail("Could not reach the server to send the logs. Try again.")
		}
		return
	}
	detail := fmt.Sprintf("Sent %d log entries.", sent)
	switch sent {
	case 0:
		detail = "There were no logs to send."
	case 1:
		detail = "Sent 1 log entry."
	}
	d.logger.Info("Sent recent logs", "cmd_id", cmd.ID, "events", sent)
	_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandDone, detail, "")
}
