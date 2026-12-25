package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
)

func TestWarnUnused(t *testing.T) {
	old := scaleset.Label{Name: "old"}
	api := &fakeAPI{sets: []scaleset.RunnerScaleSet{
		existingSet(true), {Name: "arvm-bbbbbbbbbbbb", Labels: []scaleset.Label{old}}, {Name: "arvm-pi-bbbbbbbbbbbb"}, {Name: "arvm-test"},
	}}
	logs := &syncBuffer{}
	newListener(api, "arvm", []pool.Group{testGroup}, nil, nil, logging.NewWithOutput("warn", logs)).warnUnused(context.Background())
	if got := logs.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "arvm-bbbbbbbbbbbb") ||
		!strings.Contains(got, `"old"`) || !strings.Contains(got, "arvm scale-set prune") {
		t.Errorf("Expected one warning that names the command, got %s", got)
	}
}

// The real client encodes the requests, and decides what an answer means.
func TestDeleteUnused_Requests(t *testing.T) {
	const path = "/tenant/_apis/runtime/runnerscalesets"
	const set = `{"id":9,"name":"arvm-bbbbbbbbbbbb","runnerGroupId":1,"labels":[{"type":"system","name":"old"}],"createdOn":"2026-05-01T00:00:00Z"%s}`
	const none = `,"statistics":{"totalAssignedJobs":0}`
	const session = `{"sessionId":"11111111-1111-1111-1111-111111111111","statistics":{"totalRegisteredRunners":%d}}`
	const read, remove = "GET /9", "DELETE /9"
	const opened = "POST /9/sessions"
	const closed = "DELETE /9/sessions/11111111-1111-1111-1111-111111111111"
	ok := answer{status: 200, body: fmt.Sprintf(set, none)}
	free := answer{status: 200, body: fmt.Sprintf(session, 0)}
	removed := answer{status: 204}
	missing := answer{status: 404, body: `{"typeName":"RunnerScaleSetNotFoundException","message":"gone"}`}
	checked := []string{read, opened, read, closed}

	for _, tt := range []struct {
		name                         string
		get, open, closing, deletion answer
		kept                         string
		fails                        bool
		requests                     []string // After the list
	}{
		{name: "deleted", get: ok, open: free, closing: removed, deletion: removed, requests: append(slices.Clone(checked), remove)},
		{name: "gone", get: missing, requests: []string{read}},
		{name: "gone before the session", get: ok, open: missing, requests: []string{read, opened}},
		{name: "gone before the deletion", get: ok, open: free, closing: removed, deletion: missing, requests: append(slices.Clone(checked), remove)},
		{name: "connected", get: ok, open: answer{status: 409, body: `{"typeName":"RunnerScaleSetSessionConflictException","message":"active session"}`},
			kept: "connected", requests: []string{read, opened}},
		{name: "runner in the session", get: ok, open: answer{status: 200, body: fmt.Sprintf(session, 1)}, closing: removed,
			kept: "registered runners", requests: checked},
		{name: "session refused", get: ok, open: answer{status: 403, body: `{}`}, fails: true, requests: []string{read, opened}},
		{name: "session stays open", get: ok, open: free, closing: answer{status: 400, body: `{}`}, fails: true, requests: checked},
		{name: "null", get: answer{status: 200, body: `null`}, fails: true, requests: []string{read}},
		// 501 is not retried, unlike 500
		{name: "deletion fails", get: ok, open: free, closing: removed, deletion: answer{status: 501, body: `{}`}, fails: true, requests: append(slices.Clone(checked), remove)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var requests []string
			mux := newScaleSetMux()
			mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
				if got := r.URL.Query().Get("runnerGroupId"); got != "1" {
					t.Errorf("Expected the default runner group, got %q", got)
				}
				answer{status: 200, body: `{"count":1,"value":[` + fmt.Sprintf(set, none) + `]}`}.write(w)
			})
			mux.HandleFunc(path+"/", func(w http.ResponseWriter, r *http.Request) {
				request := r.Method + " " + strings.TrimPrefix(r.URL.Path, path)
				requests = append(requests, request)
				switch request {
				case read:
					tt.get.write(w)
				case opened:
					tt.open.write(w)
				case closed:
					tt.closing.write(w)
				default:
					tt.deletion.write(w)
				}
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			c, err := NewClient(testConfig(t, srv.URL), metrics.New(), logging.New("error"))
			if err != nil {
				t.Fatal(err)
			}

			sets, err := UnusedScaleSets(context.Background(), c.ScaleSets(), "arvm", []pool.Group{testGroup})
			if err != nil || len(sets) != 1 || sets[0].ID != 9 || sets[0].InUse() != "" {
				t.Fatalf("Expected scale set 9, got %+v and %v", sets, err)
			}
			kept, err := DeleteUnused(context.Background(), c.ScaleSets(), sets[0])
			if (err != nil) != tt.fails {
				t.Errorf("Expected an error: %t, got %v", tt.fails, err)
			}
			if (kept == "") != (tt.kept == "") || !strings.Contains(kept, tt.kept) {
				t.Errorf("Expected %q as the reason, got %q", tt.kept, kept)
			}
			if !slices.Equal(requests, tt.requests) {
				t.Errorf("Expected %v, got %v", tt.requests, requests)
			}
		})
	}
}

// A 404 to a request for a token says nothing about the scale set.
func TestScaleSetGone_Token(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer{status: 404, body: `{"message":"Not Found"}`}.write(w)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(testConfig(t, srv.URL), metrics.New(), logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DeleteUnused(context.Background(), c.ScaleSets(), ScaleSet{ID: 9}); err == nil || errors.Is(err, ErrScaleSetGone) {
		t.Errorf("Expected an error other than ErrScaleSetGone, got %v", err)
	}
}

// Ctrl-C while GitHub opens the session must not leave it open.
func TestDeleteUnused_CanceledWhileOpening(t *testing.T) {
	const path = "/tenant/_apis/runtime/runnerscalesets/9"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var closed, deleted atomic.Bool
	mux := newScaleSetMux()
	mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
		answer{status: 200, body: `{"id":9,"name":"arvm-bbbbbbbbbbbb","statistics":{}}`}.write(w)
	})
	mux.HandleFunc("POST "+path+"/sessions", func(w http.ResponseWriter, r *http.Request) {
		cancel()
		time.Sleep(50 * time.Millisecond) // A canceled request would end now
		answer{status: 200, body: `{"sessionId":"11111111-1111-1111-1111-111111111111","statistics":{}}`}.write(w)
	})
	mux.HandleFunc("DELETE "+path+"/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		closed.Store(true)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE "+path, func(w http.ResponseWriter, r *http.Request) { deleted.Store(true) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c, err := NewClient(testConfig(t, srv.URL), metrics.New(), logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}

	_, err = DeleteUnused(ctx, c.ScaleSets(), ScaleSet{ID: 9, Name: "arvm-bbbbbbbbbbbb", Statistics: &scaleset.RunnerScaleSetStatistic{}})
	if !errors.Is(err, context.Canceled) || !closed.Load() || deleted.Load() {
		t.Errorf("Expected a closed session and no deletion, got %v, closed: %t, deleted: %t", err, closed.Load(), deleted.Load())
	}
}
