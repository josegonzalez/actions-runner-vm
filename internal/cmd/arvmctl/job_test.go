package arvmctl

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestJobListSince(t *testing.T) {
	tests := []struct {
		since string
		want  string
	}{
		{"24h", "24h0m0s"},
		{"90m", "1h30m0s"},
		{"7d", "168h0m0s"},
		{"1d12h", "36h0m0s"},
	}

	for _, tt := range tests {
		t.Run(tt.since, func(t *testing.T) {
			var got string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.URL.Query().Get("since")
				io.WriteString(w, "[]")
			}))
			defer server.Close()

			oldURL := serverURL
			serverURL, jobListSince = server.URL, tt.since
			defer func() { serverURL, jobListSince = oldURL, "24h" }()

			cmd := &cobra.Command{}
			cmd.SetContext(context.Background())
			if err := runJobList(cmd, nil); err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("Expected since=%s, got %q", tt.want, got)
			}
		})
	}
}

func TestJobListSinceInvalid(t *testing.T) {
	for _, since := range []string{"7x", "-7d", ""} {
		t.Run(since, func(t *testing.T) {
			jobListSince = since
			defer func() { jobListSince = "24h" }()

			cmd := &cobra.Command{}
			cmd.SetContext(context.Background())
			err := runJobList(cmd, nil)
			if err == nil || !strings.Contains(err.Error(), "invalid --since") {
				t.Errorf("Expected an invalid --since error, got %v", err)
			}
		})
	}
}
