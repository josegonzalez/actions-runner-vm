package arvmctl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/pkg/client"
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

func TestJobListRunURL(t *testing.T) {
	const field = `"run_url": "https://github.com/me/app/actions/runs/42"`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `[{"id":1,`+field+`},{"id":2}]`)
	}))
	defer server.Close()

	oldURL := serverURL
	serverURL = server.URL
	defer func() { serverURL = oldURL }()

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(&out)
	if err := runJobList(cmd, nil); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if got := out.String(); !strings.Contains(got, field) || strings.Count(got, "run_url") != 1 {
		t.Errorf("Expected only the first job to have %s, got %s", field, got)
	}
}

func TestListJobsError(t *testing.T) {
	tooLarge := fmt.Errorf("%w: more than 1 MiB", client.ErrAnswerTooLarge)
	want := "failed to list jobs: " + tooLarge.Error() + ". Use a shorter --since, or --pool for the jobs of one pool"
	if err := listJobsError(tooLarge); err.Error() != want || !errors.Is(err, client.ErrAnswerTooLarge) {
		t.Errorf("Expected %q, got %v", want, err)
	}
	refused := &url.Error{Op: "Get", URL: "http://localhost:8080", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}
	for _, other := range []error{io.ErrUnexpectedEOF, refused} {
		if err := listJobsError(other); err.Error() != "failed to list jobs: "+other.Error() {
			t.Errorf("Expected no advice, got %v", err)
		}
	}
}

// The error of the command itself has the advice.
func TestJobList_TooSlow(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "[")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	oldURL := serverURL
	serverURL = server.URL
	defer func() { serverURL = oldURL }()

	// It ends like the time limit of the client, which is longer
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	const want = "deadline exceeded. If there are many jobs, use a shorter --since, or --pool for the jobs of one pool"
	if err := runJobList(cmd, nil); err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Errorf("Expected an error that ends with %q, got %v", want, err)
	}
}
