package main

import (
	"log/slog"
	"path/filepath"
	"sync"

	"github.com/kevinmost/stream-cab/internal/events"
)

const (
	eventLogMaxBytes    = 100 << 20
	eventLogMaxDayBytes = 10 << 20
)

// eventLog is the diagnostic log that this PC keeps for two weeks. It holds no names, scores or pictures;
// see package events. All of its fields are nil if it could not be opened.
type eventLog struct {
	store    *events.Store
	rec      *events.Recorder
	stopOnce sync.Once
}

func openEventLog(dataDir string, logger *slog.Logger) *eventLog {
	store, err := events.OpenStore(events.StoreConfig{
		Dir: filepath.Join(dataDir, "events"), MaxBytes: eventLogMaxBytes, MaxDayBytes: eventLogMaxDayBytes,
	})
	if err != nil {
		logger.Warn("Running without a diagnostic log", "err", err)
		return &eventLog{}
	}
	return &eventLog{store: store, rec: events.NewRecorder(events.Options{
		Source: events.SourceCab, Version: version,
		Write: func(evs []events.Event) error {
			_, err := store.Append(evs)
			return err
		},
		OnError: func(err error) { logger.Warn("Writing the diagnostic log failed", "err", err) },
	})}
}

// logger returns a logger that also records warnings and errors in the diagnostic log.
func (l *eventLog) logger(next *slog.Logger) *slog.Logger {
	if l.rec == nil {
		return next
	}
	return slog.New(events.NewHandler(next.Handler(), l.rec))
}

// stopping logs why the daemon stops. Only the first call counts. It returns once that is written, because
// the process may be replaced or ended right after.
func (l *eventLog) stopping(reason string) {
	l.stopOnce.Do(func() {
		l.rec.Record(events.DaemonStopping, events.F{"reason": reason})
		l.rec.Flush()
	})
}
