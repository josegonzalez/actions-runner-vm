package arvmctl

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/pkg/client"
	"github.com/spf13/cobra"
)

// answers is a server whose lists of runners are sent one after the other. The last
// one is repeated.
type answers struct {
	mu       sync.Mutex
	runners  [][]client.Runner
	pools    []client.Pool
	waiting  int
	resumes  int // The number of the request for the pause that is told that there is none
	pauses   int
	requests []string
	onList   func()
}

func (a *answers) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.requests = append(a.requests, r.Method+" "+r.URL.Path)
	switch r.Method + " " + r.URL.Path {
	case "GET /api/v1/pause":
		a.pauses++
		_ = json.NewEncoder(w).Encode(client.PauseStatus{Paused: a.pauses != a.resumes, WaitingJobs: a.waiting})
	case "GET /api/v1/runners":
		if a.onList != nil {
			a.onList()
		}
		_ = json.NewEncoder(w).Encode(a.runners[0])
		if len(a.runners) > 1 {
			a.runners = a.runners[1:]
		}
	case "GET /api/v1/pools":
		_ = json.NewEncoder(w).Encode(a.pools)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (a *answers) wait(t *testing.T, ctx context.Context, stuckAfter time.Duration) (string, error) {
	t.Helper()
	server := httptest.NewServer(a)
	defer server.Close()
	var out bytes.Buffer
	err := drainWait{client: client.New(server.URL, ""), out: &out, interval: time.Millisecond, stuckAfter: stuckAfter}.run(ctx)
	return out.String(), err
}

const end = "No runner has to be waited for\n"

func TestPauseWait(t *testing.T) {
	busy := client.Runner{Name: "r1", State: "busy", InstanceID: "i"}
	failed := client.Runner{Name: "r2", State: "failed"}
	terminating := client.Runner{Name: "r3", State: "terminating", InstanceID: "i", BackendType: "down"}
	none := []client.Runner{}
	for name, tt := range map[string]struct {
		a     *answers
		stuck time.Duration
		want  string
	}{
		"busy twice":  {&answers{runners: [][]client.Runner{{busy}, {busy}, none}}, time.Hour, "1 runner left\n" + end},
		"two":         {&answers{runners: [][]client.Runner{{busy, terminating}, {busy}, none}}, time.Hour, "2 runners left\n1 runner left\n" + end},
		"failed":      {&answers{runners: [][]client.Runner{{failed}}}, time.Hour, end + "1 failed runner is kept\n"},
		"terminating": {&answers{runners: [][]client.Runner{{terminating, busy}, {terminating, busy}, {terminating, busy}, none}}, 0, "2 runners left\n  r3 is terminating\n" + end},
		"unavailable": {
			&answers{runners: [][]client.Runner{{terminating}, {terminating}, none}, pools: []client.Pool{{Backend: "down", Available: new(false)}}}, 0,
			"1 runner left\n  r3 is terminating. Its instance cannot be deleted until the backend down works again\n" + end,
		},
		"waiting jobs": {&answers{runners: [][]client.Runner{none}, waiting: 2}, time.Hour, end + "2 jobs wait until arvm resumes\n"},
	} {
		t.Run(name, func(t *testing.T) {
			if out, err := tt.a.wait(t, t.Context(), tt.stuck); err != nil || out != tt.want {
				t.Errorf("Expected %q, got %q, %v", tt.want, out, err)
			}
		})
	}

	a := &answers{runners: [][]client.Runner{{busy}}, resumes: 2}
	if _, err := a.wait(t, t.Context(), time.Hour); err == nil || !strings.Contains(err.Error(), "resumed") {
		t.Errorf("Expected an error after arvm was resumed, got %v", err)
	}
}

func TestPauseWait_Canceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := &answers{runners: [][]client.Runner{{{Name: "r1", State: "busy"}}}, onList: cancel}
	if _, err := a.wait(t, ctx, time.Hour); err == nil {
		t.Error("Expected an error")
	}
	if slices.Contains(a.requests, "POST /api/v1/resume") {
		t.Errorf("Expected the pause to stay, got %v", a.requests)
	}
}

func TestPauseCommands(t *testing.T) {
	a := &answers{runners: [][]client.Runner{{}}}
	server := httptest.NewServer(a)
	defer server.Close()
	oldURL := serverURL
	serverURL = server.URL
	defer func() { serverURL, pauseWait = oldURL, false }()
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.SetOut(&out)

	for _, step := range []struct {
		run  func(*cobra.Command, []string) error
		wait bool
		want string
	}{
		{runPause, false, "arvm is paused\n"},
		{runPause, true, "arvm is paused\n" + end},
		{runResume, false, "arvm is not paused any more\n"},
	} {
		out.Reset()
		pauseWait = step.wait
		if err := step.run(cmd, nil); err != nil || out.String() != step.want {
			t.Errorf("Expected %q, got %q, %v", step.want, out.String(), err)
		}
	}
	want := []string{"POST /api/v1/pause", "POST /api/v1/pause", "GET /api/v1/pause", "GET /api/v1/runners", "POST /api/v1/resume"}
	if !slices.Equal(a.requests, want) {
		t.Errorf("Expected %v, got %v", want, a.requests)
	}

	server.Config.Handler = http.NotFoundHandler()
	if runPause(cmd, nil) == nil || runResume(cmd, nil) == nil {
		t.Error("Expected errors")
	}
}
