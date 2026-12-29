package logging

import (
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"
)

// ParseLevel parses a log level name (debug, info, warn/warning, error).
// Unrecognized or empty values default to slog.LevelInfo.
func ParseLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "info", "":
		return slog.LevelInfo
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// NewCloudLogger returns a structured JSON logger formatted for Google Cloud Logging.
// Top-level "level" is mapped to "severity" (DEBUG/INFO/WARNING/ERROR) and "msg" to "message".
func NewCloudLogger(w io.Writer, level slog.Level) *slog.Logger {
	if w == nil {
		w = os.Stdout
	}
	opts := &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			a = hideAccounts(a)
			if len(groups) > 0 {
				return a
			}
			switch a.Key {
			case slog.LevelKey:
				if lvl, ok := a.Value.Any().(slog.Level); ok {
					return slog.String("severity", cloudSeverity(lvl))
				}
				return slog.String("severity", strings.ToUpper(a.Value.String()))
			case slog.MessageKey:
				a.Key = "message"
				return a
			}
			return a
		},
	}
	return slog.New(slog.NewJSONHandler(w, opts))
}

// accountRe matches Google account IDs, which can turn up in web addresses and error messages.
var accountRe = regexp.MustCompile(`\b[0-9]{17,}\b`)

func hideAccounts(a slog.Attr) slog.Attr {
	text := ""
	switch v := a.Value.Any().(type) {
	case string:
		text = v
	case error:
		text = v.Error()
	case []byte:
		text = string(v)
	}
	if accountRe.MatchString(text) {
		a.Value = slog.StringValue(accountRe.ReplaceAllString(text, "[account]"))
	}
	return a
}

func cloudSeverity(l slog.Level) string {
	switch {
	case l < slog.LevelInfo:
		return "DEBUG"
	case l < slog.LevelWarn:
		return "INFO"
	case l < slog.LevelError:
		return "WARNING"
	default:
		return "ERROR"
	}
}
