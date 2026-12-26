// Package logging provides structured logging utilities.
package logging

import (
	"io"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
)

// Logger wraps zerolog.Logger with additional methods.
type Logger struct {
	zerolog.Logger
	level *levelWriter
}

// New creates a new Logger with the specified level.
func New(level string) *Logger {
	return newLogger(level, zerolog.ConsoleWriter{
		Out:        os.Stdout,
		TimeFormat: time.RFC3339,
	})
}

// NewWithOutput creates a logger with a custom output.
func NewWithOutput(level string, w io.Writer) *Logger {
	return newLogger(level, w)
}

func newLogger(level string, w io.Writer) *Logger {
	out := &levelWriter{Writer: w}
	out.min.Store(int32(parseLevel(level)))
	// The writer decides, since copies of the logger keep the level that they have
	return &Logger{Logger: zerolog.New(out).Level(zerolog.TraceLevel).With().Timestamp().Logger(), level: out}
}

// SetLevel changes the level of this logger and all others that were made from it.
func (l *Logger) SetLevel(level string) {
	l.level.min.Store(int32(parseLevel(level)))
}

// levelWriter leaves out entries below a level that can change.
type levelWriter struct {
	io.Writer
	min atomic.Int32 // A zerolog.Level
}

// WriteLevel implements zerolog.LevelWriter.
func (w *levelWriter) WriteLevel(level zerolog.Level, p []byte) (int, error) {
	if level < zerolog.Level(w.min.Load()) {
		return len(p), nil
	}
	return w.Write(p)
}

// Quieter reports whether a level logs less than another.
func Quieter(level, than string) bool { return parseLevel(level) > parseLevel(than) }

// With returns a logger with additional context fields.
func (l *Logger) With() zerolog.Context {
	return l.Logger.With()
}

// WithComponent returns a logger for a specific component.
func (l *Logger) WithComponent(name string) *Logger {
	return &Logger{
		Logger: l.Logger.With().Str("component", name).Logger(),
		level:  l.level,
	}
}

// WithRunner returns a logger for a specific runner.
func (l *Logger) WithRunner(id string) *Logger {
	return &Logger{
		Logger: l.Logger.With().Str("runner_id", id).Logger(),
		level:  l.level,
	}
}

// WithPool returns a logger for a specific pool.
func (l *Logger) WithPool(name string) *Logger {
	return &Logger{
		Logger: l.Logger.With().Str("pool", name).Logger(),
		level:  l.level,
	}
}

// WithJob returns a logger for a specific job.
func (l *Logger) WithJob(id int64) *Logger {
	return &Logger{
		Logger: l.Logger.With().Int64("job_id", id).Logger(),
		level:  l.level,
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
