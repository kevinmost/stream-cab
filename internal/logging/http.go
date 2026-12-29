package logging

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"runtime/debug"
	"strings"
	"time"
)

// HTTPMiddleware wraps an http.Handler with panic recovery and structured request logging.
// It logs 5xx at ERROR, 4xx at WARN, successful routine requests at DEBUG, and other 2xx/3xx at INFO,
// while preserving http.Flusher, http.Hijacker, and http.ResponseController Unwrap support.
// onError, if not nil, also hears about every 5xx, and where in the code it came from if it was a panic.
func HTTPMiddleware(logger *slog.Logger, next http.Handler, onError func(r *http.Request, status int, took time.Duration, panicAt string)) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		clientIP := extractClientIP(r)
		rw := &statusResponseWriter{
			ResponseWriter: w,
			status:         http.StatusOK,
		}

		var wrapped http.ResponseWriter = rw
		if fl, ok := w.(http.Flusher); ok {
			wrapped = &flusherResponseWriter{
				statusResponseWriter: rw,
				flusher:              fl,
			}
		}

		defer func() {
			if rec := recover(); rec != nil {
				if rec == http.ErrAbortHandler {
					panic(http.ErrAbortHandler)
				}
				if !rw.wroteHeader {
					rw.Header().Set("Content-Type", "application/json; charset=utf-8")
					rw.WriteHeader(http.StatusInternalServerError)
					_, _ = rw.Write([]byte(`{"error":"internal server error"}` + "\n"))
				}
				logger.ErrorContext(r.Context(), "HTTP handler panicked",
					"panic", rec,
					"stack", string(debug.Stack()),
					"method", r.Method,
					"path", r.URL.Path,
					"status", http.StatusInternalServerError,
					"bytes", rw.bytes,
					"duration_ms", time.Since(start).Milliseconds(),
					"client_ip", clientIP,
				)
				if onError != nil {
					onError(r, http.StatusInternalServerError, time.Since(start), panicLocation())
				}
			}
		}()

		next.ServeHTTP(wrapped, r)

		status := rw.status
		canceled := errors.Is(r.Context().Err(), context.Canceled)
		if canceled && !rw.wroteHeader {
			status = 499
		}
		if canceled && (status >= 500 || status == 499) {
			logger.DebugContext(r.Context(), "HTTP request",
				"method", r.Method,
				"path", r.URL.Path,
				"status", status,
				"bytes", rw.bytes,
				"duration_ms", time.Since(start).Milliseconds(),
				"client_ip", clientIP,
				"client_canceled", true,
			)
			return
		}
		if status >= 500 && onError != nil {
			onError(r, status, time.Since(start), "")
		}
		level := requestLogLevel(r.Method, r.URL.Path, status)
		logger.Log(r.Context(), level, "HTTP request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", status,
			"bytes", rw.bytes,
			"duration_ms", time.Since(start).Milliseconds(),
			"client_ip", clientIP,
		)
	})
}

// panicLocation returns the file and line in this repository that panicked. Call it from a deferred function.
func panicLocation() string {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for panicked := false; ; {
		f, more := frames.Next()
		if panicked && strings.HasPrefix(f.Function, "github.com/kevinmost/stream-cab/") {
			file := strings.ReplaceAll(f.File, `\`, "/")
			if i := strings.LastIndex(file, "/internal/"); i >= 0 {
				return fmt.Sprintf("%s:%d", file[i+1:], f.Line)
			}
		}
		panicked = panicked || f.Function == "runtime.gopanic"
		if !more {
			return ""
		}
	}
}

// isRoutine reports whether a request comes every few seconds from each cab, or from the uptime check.
func isRoutine(method, path string) bool {
	return path == "/healthz" || (method == http.MethodPost &&
		(path == "/daemon/v1/heartbeat" || path == "/daemon/v1/dvr/timeline" || path == "/daemon/v1/events"))
}

func requestLogLevel(method, path string, status int) slog.Level {
	switch {
	case status >= 500:
		return slog.LevelError
	case status >= 400:
		return slog.LevelWarn
	case isRoutine(method, path) && status >= 200 && status < 300:
		return slog.LevelDebug
	default:
		return slog.LevelInfo
	}
}

func extractClientIP(r *http.Request) string {
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		first := xff
		if idx := strings.IndexByte(xff, ','); idx >= 0 {
			first = xff[:idx]
		}
		if ip := strings.TrimSpace(first); ip != "" {
			return ip
		}
	}
	if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
		return xri
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

type statusResponseWriter struct {
	http.ResponseWriter
	status      int
	bytes       int64
	wroteHeader bool
}

func (w *statusResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.status = code
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusResponseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

// Hijack supports WebSocket upgrades, whose libraries type-assert http.Hijacker directly.
func (w *statusResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.status = http.StatusSwitchingProtocols
		w.wroteHeader = true
	}
	return conn, rw, err
}

func (w *statusResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

type flusherResponseWriter struct {
	*statusResponseWriter
	flusher http.Flusher
}

func (f *flusherResponseWriter) Flush() {
	if !f.wroteHeader {
		f.WriteHeader(http.StatusOK)
	}
	f.flusher.Flush()
}
