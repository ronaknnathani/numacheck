package main

import (
	"fmt"
	"log/slog"
	"strings"
)

// quietLevel suppresses all slog output; the CLI default.
const quietLevel = slog.LevelError + 1

// logLevels maps the accepted -log-level values to slog levels.
var logLevels = map[string]slog.Level{
	"debug": slog.LevelDebug,
	"info":  slog.LevelInfo,
	"warn":  slog.LevelWarn,
	"error": slog.LevelError,
}

// parseLogLevel converts an exact, lowercase level name (debug, info, warn, error) to a slog.Level.
func parseLogLevel(s string) (slog.Level, error) {
	level, ok := logLevels[s]
	if !ok {
		return 0, fmt.Errorf("invalid log level %q: must be one of debug, info, warn, error", s)
	}
	return level, nil
}

// logLevelFlag is a flag.Value for -log-level. A nil level means the flag was not set.
type logLevelFlag struct {
	level *slog.Level
}

// String returns the lowercase level name, or "" when unset.
func (f *logLevelFlag) String() string {
	if f.level == nil {
		return ""
	}
	return strings.ToLower(f.level.String())
}

// Set parses s with parseLogLevel and records the result.
func (f *logLevelFlag) Set(s string) error {
	level, err := parseLogLevel(s)
	if err != nil {
		return err
	}
	f.level = &level
	return nil
}

// resolveLogLevel combines -debug (an alias for -log-level=debug) with -log-level. It returns
// quietLevel when neither is set and an error when both are set to different levels.
func resolveLogLevel(debug bool, level *slog.Level) (slog.Level, error) {
	if level == nil {
		if debug {
			return slog.LevelDebug, nil
		}
		return quietLevel, nil
	}
	if debug && *level != slog.LevelDebug {
		return 0, fmt.Errorf("-debug conflicts with -log-level=%s; use one or the other", strings.ToLower(level.String()))
	}
	return *level, nil
}
