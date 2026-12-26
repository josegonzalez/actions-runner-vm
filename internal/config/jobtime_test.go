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
