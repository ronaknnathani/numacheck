package main

import (
	"context"
	"flag"
	"io"
	"log/slog"
	"reflect"
	"testing"
)

// enabledLevels returns which of debug/info/warn/error a handler at level would emit.
func enabledLevels(t *testing.T, level slog.Level) []slog.Level {
	t.Helper()
	h := slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: level})
	var enabled []slog.Level
	for _, l := range []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError} {
		if h.Enabled(context.Background(), l) {
			enabled = append(enabled, l)
		}
	}
	return enabled
}

func levelPtr(l slog.Level) *slog.Level { return &l }

func TestParseLogLevel(t *testing.T) {
	tests := []struct {
		in      string
		want    slog.Level
		wantErr string
	}{
		{in: "debug", want: slog.LevelDebug},
		{in: "info", want: slog.LevelInfo},
		{in: "warn", want: slog.LevelWarn},
		{in: "error", want: slog.LevelError},
		{in: "", wantErr: `invalid log level "": must be one of debug, info, warn, error`},
		{in: "trace", wantErr: `invalid log level "trace": must be one of debug, info, warn, error`},
		{in: "DEBUG", wantErr: `invalid log level "DEBUG": must be one of debug, info, warn, error`},
		{in: "debug+4", wantErr: `invalid log level "debug+4": must be one of debug, info, warn, error`},
		{in: "warning", wantErr: `invalid log level "warning": must be one of debug, info, warn, error`},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := parseLogLevel(tt.in)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("parseLogLevel(%q) error = %v, want %q", tt.in, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseLogLevel(%q) unexpected error: %v", tt.in, err)
			}
			if got != tt.want {
				t.Errorf("parseLogLevel(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestLogLevelFlag(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    *slog.Level
		wantStr string
		wantErr bool
	}{
		{name: "unset", args: nil, want: nil, wantStr: ""},
		{name: "warn", args: []string{"-log-level=warn"}, want: levelPtr(slog.LevelWarn), wantStr: "warn"},
		{name: "debug", args: []string{"-log-level", "debug"}, want: levelPtr(slog.LevelDebug), wantStr: "debug"},
		{name: "empty", args: []string{"-log-level="}, wantErr: true},
		{name: "invalid", args: []string{"-log-level=trace"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var lf logLevelFlag
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			fs.Var(&lf, "log-level", "")
			err := fs.Parse(tt.args)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Parse(%v) succeeded, want error", tt.args)
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse(%v) unexpected error: %v", tt.args, err)
			}
			if !reflect.DeepEqual(lf.level, tt.want) {
				t.Errorf("level = %v, want %v", lf.level, tt.want)
			}
			if got := lf.String(); got != tt.wantStr {
				t.Errorf("String() = %q, want %q", got, tt.wantStr)
			}
		})
	}
}

func TestResolveLogLevel(t *testing.T) {
	all := []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError}
	tests := []struct {
		name        string
		debug       bool
		level       *slog.Level
		want        slog.Level
		wantEnabled []slog.Level
		wantErr     string
	}{
		{name: "neither", want: quietLevel, wantEnabled: nil},
		{name: "debug only", debug: true, want: slog.LevelDebug, wantEnabled: all},
		{name: "log-level debug", level: levelPtr(slog.LevelDebug), want: slog.LevelDebug, wantEnabled: all},
		{name: "log-level info", level: levelPtr(slog.LevelInfo), want: slog.LevelInfo, wantEnabled: all[1:]},
		{name: "log-level warn", level: levelPtr(slog.LevelWarn), want: slog.LevelWarn, wantEnabled: all[2:]},
		{name: "log-level error", level: levelPtr(slog.LevelError), want: slog.LevelError, wantEnabled: all[3:]},
		{name: "both debug", debug: true, level: levelPtr(slog.LevelDebug), want: slog.LevelDebug, wantEnabled: all},
		{name: "debug with info", debug: true, level: levelPtr(slog.LevelInfo), wantErr: "-debug conflicts with -log-level=info; use one or the other"},
		{name: "debug with warn", debug: true, level: levelPtr(slog.LevelWarn), wantErr: "-debug conflicts with -log-level=warn; use one or the other"},
		{name: "debug with error", debug: true, level: levelPtr(slog.LevelError), wantErr: "-debug conflicts with -log-level=error; use one or the other"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveLogLevel(tt.debug, tt.level)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("resolveLogLevel() error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveLogLevel() unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("resolveLogLevel() = %v, want %v", got, tt.want)
			}
			if enabled := enabledLevels(t, got); !reflect.DeepEqual(enabled, tt.wantEnabled) {
				t.Errorf("enabled levels = %v, want %v", enabled, tt.wantEnabled)
			}
		})
	}
}
