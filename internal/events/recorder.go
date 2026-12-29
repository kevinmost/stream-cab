package events

import (
	"sync"
	"time"
)

const (
	// repeatWindow is how long identical events are counted instead of being written again.
	repeatWindow   = time.Minute
	maxOpenRepeats = 2048
	queueSize      = 4096
	flushInterval  = 5 * time.Second
	errorInterval  = 10 * time.Minute
	// maxBatch limits how many events are written at once.
	maxBatch = 512
)

// Options configures a Recorder.
type Options struct {
	Source  Source
	Version string
	// Allow decides whether an event is kept. Nil keeps everything.
	Allow func(area Area, sev Severity) bool
	// Scope corrects which arcade and cab an event is about. Nil keeps them as they are.
	Scope func(arcade, cab string) (string, string)
	// Write stores events. It is called from one goroutine at a time.
	Write func([]Event) error
	// OnError hears about failed writes, at most every ten minutes.
	OnError func(error)
	Now     func() time.Time
}

// Recorder takes events from anywhere in the program and writes them in the background. Recording never
// blocks, and a nil Recorder does nothing.
type Recorder struct {
	opts  Options
	queue chan Event
	flush chan chan struct{}
	done  chan struct{}

	mu      sync.Mutex
	closed  bool
	dropped int
	// lastErrorAt is only used by run.
	lastErrorAt time.Time
}

// NewRecorder starts a recorder. Close stops it.
func NewRecorder(opts Options) *Recorder {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	r := &Recorder{opts: opts, queue: make(chan Event, queueSize), flush: make(chan chan struct{}), done: make(chan struct{})}
	go r.run()
	return r
}

// Record logs something that happened on this cab.
func (r *Recorder) Record(kind string, fields F) { r.RecordFor("", "", kind, SevInfo, fields) }

// RecordFor logs something about one cab. The arcade and cab are left empty on a cab, because the server
// already knows which cab it is talking to.
func (r *Recorder) RecordFor(arcade, cab, kind string, sev Severity, fields F) {
	r.record(Event{Arcade: arcade, Cab: cab, Kind: kind, Sev: sev, Fields: fields})
}

func (r *Recorder) record(ev Event) {
	if r == nil {
		return
	}
	if ev.Time.IsZero() {
		ev.Time = r.opts.Now()
	}
	ev.Source, ev.Version = r.opts.Source, r.opts.Version
	if ev.Source == SourceCab {
		ev.Arcade, ev.Cab = "", ""
	} else if r.opts.Scope != nil {
		ev.Arcade, ev.Cab = r.opts.Scope(ev.Arcade, ev.Cab)
	}
	clean, ok := Sanitize(ev)
	if !ok || (r.opts.Allow != nil && !r.opts.Allow(clean.Area, clean.Sev)) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	select {
	case r.queue <- clean:
	default:
		r.dropped++
	}
}

// Flush waits until everything recorded so far is written.
func (r *Recorder) Flush() {
	if r == nil {
		return
	}
	ack := make(chan struct{})
	select {
	case r.flush <- ack:
		<-ack
	case <-r.done:
	}
}

// Close writes what is left and stops the recorder.
func (r *Recorder) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	already := r.closed
	r.closed = true
	if !already {
		close(r.queue)
	}
	r.mu.Unlock()
	<-r.done
}

type repeat struct {
	first Event // the event that was already written
	ev    Event // the first repeat, or zero if there was none
	last  time.Time
	count int
}

func (r *Recorder) run() {
	defer close(r.done)
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()
	open := map[string]*repeat{}

	for {
		select {
		case ev, ok := <-r.queue:
			batch := []Event{}
			for ok {
				batch = r.collapse(batch, open, ev)
				if len(batch) >= maxBatch {
					r.write(batch)
					batch = nil
				}
				select {
				case ev, ok = <-r.queue:
					continue
				default:
				}
				break
			}
			if !ok {
				r.write(closeRepeats(batch, open, time.Time{}))
				return
			}
			r.write(batch)
		case ack := <-r.flush:
			var batch []Event
			for drained := false; !drained; {
				select {
				case ev, ok := <-r.queue:
					if !ok {
						drained = true
						break
					}
					batch = r.collapse(batch, open, ev)
				default:
					drained = true
				}
			}
			r.write(closeRepeats(batch, open, time.Time{}))
			close(ack)
		case <-ticker.C:
			r.write(closeRepeats(nil, open, r.opts.Now().Add(-repeatWindow)))
		}
	}
}

// collapse adds ev to batch, or counts it if the same event was written in the last minute.
func (r *Recorder) collapse(batch []Event, open map[string]*repeat, ev Event) []Event {
	key := ev.key()
	// The clock can be set back, and events from two goroutines can swap places.
	if rep, ok := open[key]; ok && ev.Time.Sub(rep.first.Time).Abs() < repeatWindow {
		if rep.count == 0 || ev.Time.Before(rep.ev.Time) {
			rep.ev = ev
		}
		rep.count++
		if ev.Time.After(rep.last) {
			rep.last = ev.Time
		}
		return batch
	} else if ok {
		batch = appendRepeat(batch, rep)
	}
	if len(open) >= maxOpenRepeats {
		batch = closeRepeats(batch, open, time.Time{})
	}
	open[key] = &repeat{first: ev}
	return append(batch, ev)
}

func appendRepeat(batch []Event, rep *repeat) []Event {
	if rep.count == 0 {
		return batch
	}
	ev := rep.ev
	if rep.count > 1 {
		last := rep.last
		ev.Repeats, ev.Last = rep.count-1, &last
	}
	return append(batch, ev)
}

// closeRepeats writes the counts of events first seen before the cutoff, or of all if it is zero.
func closeRepeats(batch []Event, open map[string]*repeat, cutoff time.Time) []Event {
	for key, rep := range open {
		if cutoff.IsZero() || rep.first.Time.Before(cutoff) {
			batch = appendRepeat(batch, rep)
			delete(open, key)
		}
	}
	return batch
}

func (r *Recorder) write(batch []Event) {
	r.mu.Lock()
	dropped := r.dropped
	r.dropped = 0
	r.mu.Unlock()
	if dropped > 0 {
		if ev, ok := Sanitize(Event{Time: r.opts.Now(), Source: r.opts.Source, Version: r.opts.Version, Kind: LogsDropped,
			Fields: F{"reason": "busy", "dropped": dropped}}); ok {
			batch = append(batch, ev)
		}
	}
	if len(batch) == 0 || r.opts.Write == nil {
		return
	}
	if err := r.opts.Write(batch); err != nil && r.opts.OnError != nil {
		if now := r.opts.Now(); now.Sub(r.lastErrorAt) >= errorInterval {
			r.lastErrorAt = now
			r.opts.OnError(err)
		}
	}
}
