package events

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
)

// Handler passes log records on to another handler, and also records every warning and error as a
// Problem. A problem says where in the code it was logged, the kind of error, and which clip, job or cab
// it is about. The message and all other attributes stay out of it, because they can hold names and paths.
type Handler struct {
	next  slog.Handler
	rec   *Recorder
	attrs []slog.Attr
	group bool
}

// NewHandler wraps next.
func NewHandler(next slog.Handler, rec *Recorder) *Handler { return &Handler{next: next, rec: rec} }

func (h *Handler) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= slog.LevelWarn || h.next.Enabled(ctx, level)
}

func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := *h
	out.next = h.next.WithAttrs(attrs)
	if !h.group {
		out.attrs = append(append([]slog.Attr{}, h.attrs...), attrs...)
	}
	return &out
}

func (h *Handler) WithGroup(name string) slog.Handler {
	out := *h
	out.next = h.next.WithGroup(name)
	out.group = out.group || name != ""
	return &out
}

func (h *Handler) Handle(ctx context.Context, rec slog.Record) error {
	if rec.Level >= slog.LevelWarn {
		h.problem(rec)
	}
	if !h.next.Enabled(ctx, rec.Level) {
		return nil
	}
	return h.next.Handle(ctx, rec)
}

func (h *Handler) problem(rec slog.Record) {
	at := codeLocation(rec.PC)
	if strings.HasPrefix(at, "internal/logging/") {
		return // HTTP requests have their own event, which is recorded with the route.
	}
	ev := Event{Time: rec.Time, Kind: Problem, Sev: SevWarn, Area: areaOf(at), Fields: F{"at": at}}
	if rec.Level >= slog.LevelError {
		ev.Sev = SevError
	}
	take := func(a slog.Attr) bool {
		v := a.Value.Resolve()
		switch a.Key {
		case "err", "error":
			if err, ok := v.Any().(error); ok {
				if strings.HasPrefix(at, "internal/obs/") {
					ev.Fields.AddOBSError(err)
				} else {
					ev.Fields.AddError(err)
				}
			}
		case "clip_id", "job_id", "cmd_id":
			ev.Fields[a.Key] = v.String()
			switch a.Key {
			case "clip_id":
				ev.Area = AreaClips
			case "job_id":
				ev.Area = AreaUploads
			}
		case "http_status":
			if v.Kind() == slog.KindInt64 {
				ev.Fields[a.Key] = v.Int64()
			}
		case "arcade": // A "slug" can be anything that a visitor typed.
			ev.Arcade = v.String()
		case "cab", "cab_id":
			ev.Cab = v.String()
		}
		return true
	}
	for _, a := range h.attrs {
		take(a)
	}
	if !h.group {
		rec.Attrs(take)
	}
	h.rec.record(ev)
}

// Problem records an error that the program's own log leaves out or only mentions at the debug level.
func (r *Recorder) Problem(area Area, err error) {
	if r == nil {
		return
	}
	var pc [1]uintptr
	runtime.Callers(2, pc[:])
	r.record(Event{Kind: Problem, Sev: SevWarn, Area: area, Fields: F{"at": codeLocation(pc[0])}.AddError(err)})
}

// codeLocation returns the source file and line of pc, without the folder the program was built in.
func codeLocation(pc uintptr) string {
	if pc == 0 {
		return ""
	}
	frame, _ := runtime.CallersFrames([]uintptr{pc}).Next()
	file := strings.ReplaceAll(frame.File, `\`, "/")
	cut := max(strings.LastIndex(file, "/internal/"), strings.LastIndex(file, "/cmd/"))
	if cut < 0 {
		return ""
	}
	return fmt.Sprintf("%s:%d", file[cut+1:], frame.Line)
}

// areaOf returns the area that code belongs to, for problems that are not about a clip or an upload.
func areaOf(at string) Area {
	file, _, _ := strings.Cut(at, ":")
	switch file {
	case "internal/cloudserver/autosave.go", "internal/daemon/work_queue.go":
		return AreaClips
	case "internal/cloudserver/tunnel.go", "internal/cloudserver/daemon_handlers.go", "internal/daemon/daemon.go":
		return AreaConnection
	case "internal/daemon/control.go", "internal/daemon/dvr_sync.go":
		return AreaRecording
	}
	for prefix, area := range map[string]Area{
		"internal/obs/": AreaRecording, "internal/media/": AreaRecording, "internal/gamedetect/": AreaSongs,
		"internal/youtube/": AreaUploads, "internal/cloudserver/": AreaWebsite, "internal/cloudstore/": AreaWebsite,
	} {
		if strings.HasPrefix(file, prefix) {
			return area
		}
	}
	return AreaConnection
}
