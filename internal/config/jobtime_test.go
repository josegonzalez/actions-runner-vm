package config

import (
	"strings"
	"testing"
	"time"
)

func TestMaxJobTime(t *testing.T) {
	for _, tt := range []struct {
		name             string
		yaml, toml, json string
		want             time.Duration
	}{
		{"missing", "", "", "", 0},
		{"hours", "    max_job_time: 8h\n", "max_job_time = \"8h\"\n", `"max_job_time": "8h", `, 8 * time.Hour},
		{"days", "    max_job_time: 1d12h\n", "max_job_time = \"1d12h\"\n", `"max_job_time": "1d12h", `, 36 * time.Hour},
		{"least", "    max_job_time: 1m\n", "max_job_time = \"60s\"\n", `"max_job_time": "1m0s", `, time.Minute},
	} {
		for format, content := range enabledSamples(tt.yaml, tt.toml, tt.json) {
			t.Run(tt.name+"/"+format, func(t *testing.T) {
				cfg := mustParse(t, content, format)
				if err := cfg.Validate(); err != nil {
					t.Fatal(err)
				}
				if got, err := cfg.Pools[0].JobTimeLimit(); err != nil || got != tt.want {
					t.Errorf("Expected %s, got %s, %v", tt.want, got, err)
				}
			})
		}
	}

	for value, want := range map[string]string{
		"0": "at least 1m", "0s": "at least 1m", "30s": "at least 1m", "59s": "at least 1m",
		"-1h": "must not be negative", "soon": "invalid duration", "8": "invalid duration",
	} {
		cfg := mustParse(t, parseSample, "yaml")
		cfg.Pools[0].MaxJobTime = value
		err := cfg.Validate()
		if err == nil || !strings.HasPrefix(err.Error(), `pool "linux" has an invalid max_job_time: `) || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: expected an error with %q that names the pool, got %v", value, want, err)
		}
	}
}

func TestKeepFailed(t *testing.T) {
	for _, tt := range []struct {
		name             string
		yaml, toml, json string
		want             time.Duration
	}{
		{"missing", "", "", "", 0},
		{"minutes", "    keep_failed: 30m\n", "keep_failed = \"30m\"\n", `"keep_failed": "30m", `, 30 * time.Minute},
		{"least", "    keep_failed: 1m\n", "keep_failed = \"60s\"\n", `"keep_failed": "1m0s", `, time.Minute},
		{"most", "    keep_failed: 24h\n", "keep_failed = \"1d\"\n", `"keep_failed": "24h", `, 24 * time.Hour},
	} {
		for format, content := range enabledSamples(tt.yaml, tt.toml, tt.json) {
			t.Run(tt.name+"/"+format, func(t *testing.T) {
				cfg := mustParse(t, content, format)
				if err := cfg.Validate(); err != nil {
					t.Fatal(err)
				}
				if got, err := cfg.Pools[0].KeepFailedTime(); err != nil || got != tt.want {
					t.Errorf("Expected %s, got %s, %v", tt.want, got, err)
				}
			})
		}
	}

	for _, value := range []string{"0", "30s", "59s", "25h", "24h1s", "-1h", "x", "30"} {
		cfg := mustParse(t, parseSample, "yaml")
		cfg.Pools[0].KeepFailed = value
		if err := cfg.Validate(); err == nil || !strings.HasPrefix(err.Error(), `pool "linux" has an invalid keep_failed: `) {
			t.Errorf("%q: expected an error that names the pool, got %v", value, err)
		}
	}
}

func TestKeepFailedWarnings(t *testing.T) {
	pool := func(name, keep string, places int) PoolConfig {
		return PoolConfig{Name: name, KeepFailed: keep, MaxRunners: places}
	}
	off := pool("off", "1h", 1)
	off.Enabled = new(false)
	for name, tt := range map[string]struct {
		limit int
		pools []PoolConfig
		want  []string // Parts of the warnings
	}{
		"not set":         {1, []PoolConfig{pool("a", "", 1)}, nil},
		"room":            {3, []PoolConfig{pool("a", "1h", 2), pool("b", "1h", 2)}, nil},
		"disabled":        {1, []PoolConfig{off}, nil},
		"one place":       {10, []PoolConfig{pool("a", "1h", 1), pool("b", "", 1)}, []string{`pool "a" runs no jobs`}},
		"all places":      {2, []PoolConfig{pool("a", "1h", 5), pool("b", "1h", 5)}, []string{"is 2 and global.max_concurrent_runners is 2"}},
		"place and limit": {1, []PoolConfig{pool("a", "1h", 1)}, []string{`pool "a"`, "is 1 and global.max_concurrent_runners is 1"}},
	} {
		t.Run(name, func(t *testing.T) {
			got := (&Config{Global: GlobalConfig{MaxConcurrentRunners: tt.limit}, Pools: tt.pools}).KeepFailedWarnings()
			if len(got) != len(tt.want) {
				t.Fatalf("Expected %d warnings, got %q", len(tt.want), got)
			}
			for i, want := range tt.want {
				if !strings.Contains(got[i], want) {
					t.Errorf("Expected %q in %q", want, got[i])
				}
			}
		})
	}
}
