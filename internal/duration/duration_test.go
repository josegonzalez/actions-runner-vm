package duration

import (
	"strings"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	tests := []struct {
		input string
		want  time.Duration
	}{
		{"24h", 24 * time.Hour},
		{"90m", 90 * time.Minute},
		{"1h30m", 90 * time.Minute},
		{"24h0m0s", 24 * time.Hour},
		{"1.5h", 90 * time.Minute},
		{"500ms", 500 * time.Millisecond},
		{"10µs", 10 * time.Microsecond},
		{"0", 0},
		{"0d", 0},
		{"7d", 7 * 24 * time.Hour},
		{"+7d", 7 * 24 * time.Hour},
		{"1d12h", 36 * time.Hour},
		{"12h1d", 36 * time.Hour},
		{"1d1d", 48 * time.Hour},
		{"1d12h30m", 36*time.Hour + 30*time.Minute},
		{"1.5d", 36 * time.Hour},
		{".5d", 12 * time.Hour},
		{"30d", 30 * 24 * time.Hour},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err := Parse(tt.input)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("Expected %v, got %v", tt.want, got)
			}
		})
	}
}

func TestParseInvalid(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"", `invalid duration ""`},
		{"7", `invalid duration "7"`},
		{"d", `invalid duration "d"`},
		{"7x", `invalid duration "7x"`},
		{"7dd", `invalid duration "7dd"`},
		{"7days", `invalid duration "7days"`},
		{"1d5", `invalid duration "1d5"`},
		{"1e3d", `invalid duration "1e3d"`},
		{"..5d", `invalid duration "..5d"`},
		{"1d-2h", `invalid duration "1d-2h"`},
		{" 7d", `invalid duration " 7d"`},
		{"+", `invalid duration "+"`},
		{"-1h", "must not be negative"},
		{"-7d", "must not be negative"},
		{"200000d", "too long"},
		{"106751d23h48m", "too long"},
		{"9999999999h", `invalid duration "9999999999h"`},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			_, err := Parse(tt.input)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Expected an error with %q, got %v", tt.want, err)
			}
		})
	}
}

func TestParseLifetime(t *testing.T) {
	tests := []struct {
		input string
		want  time.Duration
		err   string
	}{
		{"", 0, `invalid duration ""`},
		{"90m", 90 * time.Minute, ""},
		{"12h", 12 * time.Hour, ""},
		{"7d", 7 * Day, ""},
		{"1d12h", 36 * time.Hour, ""},
		{"0", 0, "must be above zero"},
		{"0d", 0, "must be above zero"},
		{"0h0m", 0, "must be above zero"},
		// Less than a nanosecond
		{"0.000000000000001d", 0, "must be above zero"},
		{"-1h", 0, "must not be negative"},
		{"-0", 0, "must not be negative"},
		{"soon", 0, `invalid duration "soon"`},
		{"90", 0, `invalid duration "90"`},
		{" ", 0, `invalid duration " "`},
		{"106751d", 106751 * Day, ""},
		{"2562047h", 2562047 * time.Hour, ""},
		{"2562048h", 0, "invalid duration"},
		{"106751d24h", 0, "too long"},
		{"99999999999999999999d", 0, "too long"},
		{"106751d106751d", 0, "too long"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err := ParseLifetime(tt.input)
			if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Fatalf("Expected error %q, got %v", tt.err, err)
			}
			if got != tt.want {
				t.Errorf("Expected %v, got %v", tt.want, got)
			}
		})
	}
}
