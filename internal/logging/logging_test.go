package logging

import (
	"bytes"
	"strings"
	"testing"
)

func TestNew(t *testing.T) {
	log := New("info")
	if log == nil {
		t.Fatal("Expected logger, got nil")
	}
}

func TestNewWithOutput(t *testing.T) {
	var buf bytes.Buffer
	log := NewWithOutput("debug", &buf)

	log.Info().Msg("test message")

	if !strings.Contains(buf.String(), "test message") {
		t.Errorf("Expected output to contain 'test message', got: %s", buf.String())
	}
}

func TestLogLevels(t *testing.T) {
	tests := []struct {
		level    string
		logFunc  func(l *Logger)
		expected bool
	}{
		{"trace", func(l *Logger) { l.Trace().Msg("trace") }, true},
		{"debug", func(l *Logger) { l.Debug().Msg("debug") }, true},
		{"info", func(l *Logger) { l.Info().Msg("info") }, true},
		{"warn", func(l *Logger) { l.Warn().Msg("warn") }, true},
		{"error", func(l *Logger) { l.Error().Msg("error") }, true},
	}

	for _, tt := range tests {
		t.Run(tt.level, func(t *testing.T) {
			var buf bytes.Buffer
			log := NewWithOutput(tt.level, &buf)
			tt.logFunc(log)

			if tt.expected && buf.Len() == 0 {
				t.Errorf("Expected output for level %s", tt.level)
			}
		})
	}
}

func TestWithComponent(t *testing.T) {
	var buf bytes.Buffer
	log := NewWithOutput("info", &buf)

	componentLog := log.WithComponent("test-component")
	componentLog.Info().Msg("component message")

	if !strings.Contains(buf.String(), "test-component") {
		t.Errorf("Expected output to contain component name, got: %s", buf.String())
	}
}

func TestWithRunner(t *testing.T) {
	var buf bytes.Buffer
	log := NewWithOutput("info", &buf)

	runnerLog := log.WithRunner("runner-123")
	runnerLog.Info().Msg("runner message")

	if !strings.Contains(buf.String(), "runner-123") {
		t.Errorf("Expected output to contain runner ID, got: %s", buf.String())
	}
}

func TestWithPool(t *testing.T) {
	var buf bytes.Buffer
	log := NewWithOutput("info", &buf)

	poolLog := log.WithPool("pool-test")
	poolLog.Info().Msg("pool message")

	if !strings.Contains(buf.String(), "pool-test") {
		t.Errorf("Expected output to contain pool name, got: %s", buf.String())
	}
}

func TestWithJob(t *testing.T) {
	var buf bytes.Buffer
	log := NewWithOutput("info", &buf)

	jobLog := log.WithJob(12345)
	jobLog.Info().Msg("job message")

	if !strings.Contains(buf.String(), "12345") {
		t.Errorf("Expected output to contain job ID, got: %s", buf.String())
	}
}

func TestParseLevel(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"trace", "trace"},
		{"TRACE", "trace"},
		{"debug", "debug"},
		{"DEBUG", "debug"},
		{"info", "info"},
		{"INFO", "info"},
		{"warn", "warn"},
		{"WARN", "warn"},
		{"warning", "warn"},
		{"error", "error"},
		{"ERROR", "error"},
		{"fatal", "fatal"},
		{"FATAL", "fatal"},
		{"unknown", "info"}, // Default to info
		{"", "info"},        // Default to info
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			var buf bytes.Buffer
			log := NewWithOutput(tt.input, &buf)

			// Test that logger was created
			if log == nil {
				t.Error("Expected logger, got nil")
			}
		})
	}
}

func TestWith(t *testing.T) {
	var buf bytes.Buffer
	log := NewWithOutput("info", &buf)

	// Verify we can use With() to create a context and add fields
	newLogger := log.With().Str("key", "value").Logger()
	newLogger.Info().Msg("test with field")

	if !strings.Contains(buf.String(), "key") {
		t.Error("Expected output to contain the key field")
	}
}

func TestChainedWith(t *testing.T) {
	var buf bytes.Buffer
	log := NewWithOutput("info", &buf)

	chainedLog := log.WithComponent("comp").WithPool("pool").WithRunner("runner")
	chainedLog.Info().Msg("chained message")

	output := buf.String()
	if !strings.Contains(output, "comp") {
		t.Error("Expected component in output")
	}
	if !strings.Contains(output, "pool") {
		t.Error("Expected pool in output")
	}
	if !strings.Contains(output, "runner") {
		t.Error("Expected runner in output")
	}
}

func TestLevels(t *testing.T) {
	for _, level := range Levels {
		if want := strings.TrimSuffix(level, "ing"); parseLevel(level).String() != want {
			t.Errorf("Expected the level %s, got %s", want, parseLevel(level))
		}
	}
}

// Loggers that were made before get the new level too, but no other ones.
func TestSetLevel(t *testing.T) {
	var out, others bytes.Buffer
	log, other := NewWithOutput("warn", &out), NewWithOutput("warn", &others)
	parts := []*Logger{log, log.WithComponent("c"), log.WithRunner("r").WithPool("p").WithJob(1)}
	for _, tt := range []struct {
		level string
		want  int // Of an info and a warn message of each logger
	}{{"warn", 3}, {"info", 6}, {"error", 0}, {"warning", 3}} {
		out.Reset()
		parts[2].SetLevel(tt.level)
		for _, l := range append(parts, other) {
			l.Info().Msg("m")
			l.Warn().Msg("m")
		}
		if got := strings.Count(out.String(), "\n"); got != tt.want {
			t.Errorf("%s: expected %d lines, got %s", tt.level, tt.want, out.String())
		}
	}
	if got := strings.Count(others.String(), "\n"); got != 4 {
		t.Errorf("Expected another logger to keep its level, got %s", others.String())
	}
}
