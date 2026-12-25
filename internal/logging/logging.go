// Package logging provides structured logging utilities.
package logging

import (
	"io"
	"os"
	"strings"
	"time"

	"github.com/rs/zerolog"
)

// Logger wraps zerolog.Logger with additional methods.
type Logger struct {
	zerolog.Logger
}

// New creates a new Logger with the specified level.
func New(level string) *Logger {
	// Configure zerolog
	output := zerolog.ConsoleWriter{
		Out:        os.Stdout,
		TimeFormat: time.RFC3339,
	}

	lvl := parseLevel(level)
	logger := zerolog.New(output).
		Level(lvl).
		With().
		Timestamp().
		Logger()

	return &Logger{Logger: logger}
}

// NewWithOutput creates a logger with a custom output.
func NewWithOutput(level string, w io.Writer) *Logger {
	lvl := parseLevel(level)
	logger := zerolog.New(w).
		Level(lvl).
		With().
		Timestamp().
		Logger()

	return &Logger{Logger: logger}
}

// With returns a logger with additional context fields.
func (l *Logger) With() zerolog.Context {
	return l.Logger.With()
}

// WithComponent returns a logger for a specific component.
func (l *Logger) WithComponent(name string) *Logger {
	return &Logger{
		Logger: l.Logger.With().Str("component", name).Logger(),
	}
}

// WithRunner returns a logger for a specific runner.
func (l *Logger) WithRunner(id string) *Logger {
	return &Logger{
		Logger: l.Logger.With().Str("runner_id", id).Logger(),
	}
}

// WithPool returns a logger for a specific pool.
func (l *Logger) WithPool(name string) *Logger {
	return &Logger{
		Logger: l.Logger.With().Str("pool", name).Logger(),
	}
}

// WithJob returns a logger for a specific job.
func (l *Logger) WithJob(id int64) *Logger {
	return &Logger{
		Logger: l.Logger.With().Int64("job_id", id).Logger(),
	}
}

// Levels are the accepted log levels.
var Levels = []string{"trace", "debug", "info", "warn", "warning", "error", "fatal"}

func parseLevel(level string) zerolog.Level {
	switch strings.ToLower(level) {
	case "trace":
		return zerolog.TraceLevel
	case "debug":
		return zerolog.DebugLevel
	case "info":
		return zerolog.InfoLevel
	case "warn", "warning":
		return zerolog.WarnLevel
	case "error":
		return zerolog.ErrorLevel
	case "fatal":
		return zerolog.FatalLevel
	default:
		return zerolog.InfoLevel
	}
}
