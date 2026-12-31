package client_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/api"
	"github.com/josegonzalez/actions-runner-vm/internal/backend"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/backendtest"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/duration"
	"github.com/josegonzalez/actions-runner-vm/internal/gitea"
	"github.com/josegonzalez/actions-runner-vm/internal/github"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics/metricstest"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
	"github.com/josegonzalez/actions-runner-vm/pkg/client"
)

// fakeGitHub answers the requests of the scale set client. Two jobs are assigned
// when arvm connects. The test decides when they start and complete.
type fakeGitHub struct {
	*httptest.Server
	messages chan string // Bodies of messages for arvm
	handled  chan string // IDs of messages that arvm deleted, once it had handled them

	mu       sync.Mutex
	acquired string
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	g := &fakeGitHub{messages: make(chan string, 1), handled: make(chan string, 2)}

	// The client reads when this token expires, but does not verify it
	encode := base64.RawURLEncoding.EncodeToString
	adminToken := encode([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." +
		encode(fmt.Appendf(nil, `{"exp":%d}`, time.Now().Add(time.Hour).Unix())) + "." + encode([]byte("x"))

	const scaleSets = "/tenant/_apis/runtime/runnerscalesets"
	mux := http.NewServeMux()
	g.Server = httptest.NewServer(mux)
	t.Cleanup(g.Close)

	reply := func(pattern string, status int, body string) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			io.WriteString(w, body)
		})
	}
	reply("POST /api/v3/app/installations/2/access_tokens", http.StatusCreated, `{"token":"t","expires_at":"2100-01-01T00:00:00Z"}`)
	reply("POST /api/v3/orgs/my-org/actions/runners/registration-token", http.StatusCreated, `{"token":"t","expires_at":"2100-01-01T00:00:00Z"}`)
	reply("GET /api/v3/rate_limit", http.StatusOK, `{"resources":{"core":{"limit":5000,"remaining":4990,"reset":1}}}`)
	reply("POST /api/v3/actions/runner-registration", http.StatusOK, fmt.Sprintf(`{"url":%q,"token":%q}`, g.URL+"/tenant", adminToken))
	reply("GET "+scaleSets, http.StatusOK, `{"count":0,"value":[]}`)
	reply("POST "+scaleSets, http.StatusOK, `{"id":1,"name":"arvm-linux"}`)
	reply("POST "+scaleSets+"/1/sessions", http.StatusOK, fmt.Sprintf(
		`{"sessionId":"6c1f2e9d-7b34-4f0b-8a57-5b0e3c1a92d4","messageQueueUrl":%q,"messageQueueAccessToken":"t","statistics":{"totalAssignedJobs":2}}`,
		g.URL+scaleSets+"/1/messages?sessionId=1"))
	reply("DELETE "+scaleSets+"/1/sessions/{id}", http.StatusNoContent, "")
	// Runners unregister after their job
	reply("GET /tenant/_apis/distributedtask/pools/0/agents", http.StatusOK, `{"count":0,"value":[]}`)

	mux.HandleFunc("DELETE "+scaleSets+"/1/messages/{id}", func(w http.ResponseWriter, r *http.Request) {
		g.handled <- r.PathValue("id")
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST "+scaleSets+"/1/acquirejobs", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		g.mu.Lock()
		g.acquired = string(body)
		g.mu.Unlock()
		io.WriteString(w, `{"count":1,"value":[5]}`)
	})
	mux.HandleFunc("POST "+scaleSets+"/1/generatejitconfig", func(w http.ResponseWriter, r *http.Request) {
		var setting struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&setting); err != nil {
			t.Error(err)
		}
		fmt.Fprintf(w, `{"runner":{"id":42,"name":%q},"encodedJITConfig":%q}`,
			setting.Name, base64.StdEncoding.EncodeToString([]byte(setting.Name)))
	})
	mux.HandleFunc("GET "+scaleSets+"/1/messages", func(w http.ResponseWriter, r *http.Request) {
		select {
		case message := <-g.messages:
			io.WriteString(w, message)
		case <-time.After(50 * time.Millisecond):
			w.WriteHeader(http.StatusAccepted)
		case <-r.Context().Done():
		}
	})
	return g
}

// send queues a message about job 5. Its times are those of GitHub.
func (g *fakeGitHub) send(id int, jobMessages []string, runnerName string, assigned, running int) {
	var jobs []string
	for _, messageType := range jobMessages {
		jobs = append(jobs, fmt.Sprintf(`{"messageType":%q,"runnerRequestId":5,"workflowRunId":7,
			"ownerName":"my-org","repositoryName":"my-repo","jobDisplayName":"build","runnerName":%q,"result":"succeeded",
			"queueTime":%q,"runnerAssignTime":"2026-01-01T00:00:00Z","finishTime":"2026-01-01T00:01:30Z"}`,
			messageType, runnerName, time.Now().UTC().Format(time.RFC3339)))
	}
	g.messages <- fmt.Sprintf(`{"messageId":%d,"messageType":"RunnerScaleSetJobMessages","body":%q,
		"statistics":{"totalAssignedJobs":%d,"totalRunningJobs":%d}}`, id, "["+strings.Join(jobs, ",")+"]", assigned, running)
}

// fakeGitea has a job once the test queues it. The test decides when a runner gets it
// and when it completes.
type fakeGitea struct {
	*httptest.Server

	mu     sync.Mutex
	status string // Of job 5, or empty before it exists
	runner string // Name of the only runner, whose ID is 42 like that at GitHub
}

func newFakeGitea(t *testing.T) *fakeGitea {
	t.Helper()
	g := &fakeGitea{}
	mux := http.NewServeMux()
	g.Server = httptest.NewServer(mux)
	t.Cleanup(g.Close)

	handle := func(pattern string, answer func(w http.ResponseWriter, r *http.Request)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			g.mu.Lock()
			defer g.mu.Unlock()
			answer(w, r)
		})
	}
	// Like Gitea, which forgets the name of an ephemeral runner after its job
	job := func() string {
		conclusion, runnerID, runnerName, completedAt := "", 0, "", "1970-01-01T00:00:00Z"
		switch g.status {
		case "in_progress":
			runnerID, runnerName = 42, g.runner
		case "completed":
			conclusion, runnerID, completedAt = "success", 42, "2026-01-01T00:01:30Z"
		}
		return fmt.Sprintf(`{"id":5,"run_id":7,"name":"test","labels":["linux"],"status":%q,"conclusion":%q,"runner_id":%d,"runner_name":%q,
			"url":"%s/api/v1/repos/my-org/my-repo/actions/jobs/5","created_at":%q,"started_at":"2026-01-01T00:00:00Z","completed_at":%q}`,
			g.status, conclusion, runnerID, runnerName, g.URL, time.Now().UTC().Format(time.RFC3339), completedAt)
	}
	handle("GET /api/v1/orgs/my-org/actions/jobs", func(w http.ResponseWriter, r *http.Request) {
		if g.status == "" || r.URL.Query().Get("status") != g.status {
			_, _ = io.WriteString(w, `{"total_count":0,"jobs":[]}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"total_count":1,"jobs":[%s]}`, job())
	})
	handle("GET /api/v1/repos/my-org/my-repo/actions/jobs/5", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, job()) })
	handle("POST /api/v1/orgs/my-org/actions/runners/registration-token", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"token":"registration"}`)
	})
	handle("POST /api/actions/runner.v1.RunnerService/Register", func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Name, Token string }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Token != "registration" || g.runner != "" {
			t.Errorf("Unexpected registration %+v after runner %q, error: %v", request, g.runner, err)
		}
		g.runner = request.Name
		_, _ = fmt.Fprintf(w, `{"runner":{"id":"42","uuid":"u","name":%q,"token":"own","ephemeral":true}}`, g.runner)
	})
	handle("GET /api/v1/orgs/my-org/actions/runners/42", func(w http.ResponseWriter, r *http.Request) {
		if g.status == "completed" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"not found","url":"u"}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"id":42,"name":%q,"status":"online","ephemeral":true}`, g.runner)
	})
	handle("GET /api/v1/orgs/my-org/actions/runners", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"runners":[]}`) })
	return g
}

func (g *fakeGitea) setJob(status string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.status = status
}

// e2eBackend can also create the instance of the fake backend, as a clone of a
// base.
type e2eBackend struct {
	*backendtest.Fake
	bases   sync.Map
	runners chan string // Names of runners that were started
	// giteaRunners has the names and servers of those for Gitea
	giteaRunners chan string
}

func (*e2eBackend) Name() string { return "test-backend" }

func (*e2eBackend) Create(ctx context.Context, spec types.InstanceSpec) (*types.Instance, error) {
	if spec.Image == "missing" {
		return nil, errors.New("no such image")
	}
	return &types.Instance{ID: spec.Name}, nil
}

func (*e2eBackend) WaitForReady(ctx context.Context, id string, timeout time.Duration) error {
	return nil
}

// e2eVariables is what the instances of the pool for GitHub get.
const e2eVariables = "A=1 2\n"

func (b *e2eBackend) Exec(ctx context.Context, id string, cmd []string, stdin io.Reader) (*types.ExecResult, error) {
	if stdin != nil {
		// The script that starts the runner reads the JIT config of GitHub, or the .runner
		// file of Gitea. The runner cannot get a job before that. The variables of the pool
		// follow, and the script before that also reads them.
		input, err := io.ReadAll(stdin)
		if err != nil {
			return nil, err
		}
		if string(input) == e2eVariables {
			return &types.ExecResult{}, nil
		}
		input, hasVariables := bytes.CutSuffix(input, []byte("\n"+e2eVariables))
		var file struct{ Name, Address string }
		if json.Unmarshal(input, &file) == nil {
			b.giteaRunners <- file.Name + " " + file.Address
			return &types.ExecResult{}, nil
		}
		name, err := base64.StdEncoding.DecodeString(string(input))
		if err != nil {
			return nil, err
		}
		if !hasVariables {
			return nil, errors.New("the variables of the pool are missing")
		}
		b.runners <- string(name)
		return &types.ExecResult{}, nil
	}
	if cmd[0] == "bash" {
		return &types.ExecResult{Stdout: "installed"}, nil
	}
	return b.Fake.Exec(ctx, id, cmd, stdin)
}

func (*e2eBackend) BaseKey(spec types.InstanceSpec) (string, error) { return spec.Image, nil }

func (b *e2eBackend) ListBases(ctx context.Context) (names []string, err error) {
	b.bases.Range(func(name, _ any) bool {
		names = append(names, name.(string))
		return true
	})
	return names, nil
}

func (b *e2eBackend) SealBase(ctx context.Context, name, newName string) error {
	b.bases.Store(newName, true)
	return nil
}

func (b *e2eBackend) Clone(ctx context.Context, base string, spec types.InstanceSpec) (*types.Instance, error) {
	if _, ok := b.bases.Load(base); !ok {
		return nil, errors.New("no such base")
	}
	return &types.Instance{ID: spec.Name}, nil
}

type e2eBackends struct{ types.Backend }

func (b e2eBackends) Get(string) (types.Backend, error) { return b.Backend, nil }

func (b e2eBackends) Configured(string) (types.Backend, error) { return b.Backend, nil }

// eventually waits until check returns no error.
func eventually(t *testing.T, what string, check func() error) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for err := check(); err != nil; err = check() {
		if time.Now().After(deadline) {
			t.Fatalf("Timed out waiting for %s: %v", what, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// checkSeries returns an error that names every series without the wanted value.
func checkSeries(got metricstest.Series, want map[string]float64) error {
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if value, ok := got[name]; !ok || value != want[name] {
			errs = append(errs, fmt.Errorf("expected %s %v, got %v (exists: %v)", name, want[name], value, ok))
		}
	}
	return errors.Join(errs...)
}

// TestEndToEnd runs a job of each provider with everything but the providers and the
// backend being real.
func TestEndToEnd(t *testing.T) {
	gh, gt := newFakeGitHub(t), newFakeGitea(t)
	s, err := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	log, m := logging.New("error"), metrics.New()
	ghClient, err := github.NewClient(config.GitHubConfig{
		AppID:          1,
		InstallationID: 2,
		PrivateKey:     string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
		APIURL:         gh.URL + "/api/v3",
		Scope:          config.ScopeConfig{Type: "organization", Name: "my-org"},
	}, m, log)
	if err != nil {
		t.Fatal(err)
	}
	giteaClient, err := gitea.NewClient(config.GiteaConfig{URL: gt.URL, Token: "access", Scope: config.ScopeConfig{Type: "organization", Name: "my-org"}}, m)
	if err != nil {
		t.Fatal(err)
	}

	labels := []string{"linux"}
	poolMgr := pool.NewManager([]config.PoolConfig{
		{Name: "linux", Backend: "test-backend", Labels: labels, MaxRunners: 1, Instance: config.InstanceConfig{Env: map[string]string{"A": "1 2"}}},
		{Name: "linux-gitea", Provider: config.ProviderGitea, Backend: "test-backend", Labels: labels, MaxRunners: 1},
		{Name: "broken", Backend: "test-backend", Labels: labels, MaxRunners: 1, Instance: config.InstanceConfig{Image: "missing"}, Enabled: new(false)},
	}, s, log)
	fake := &backendtest.Fake{}
	started, startedGitea := make(chan string, 1), make(chan string, 1)
	runnerMgr := runner.NewManager(s, e2eBackends{backend.Instrument(&e2eBackend{Fake: fake, runners: started, giteaRunners: startedGitea}, m)}, runner.Providers{GitHub: ghClient, Gitea: giteaClient}, poolMgr, runner.Options{
		FollowInterval: 5 * time.Millisecond,
		BaseMaxAges:    map[string]time.Duration{"test-backend": 7 * duration.Day},
		Metrics:        m,
	}, log)
	// Both providers share the only place for a runner
	disp := dispatcher.New(1, runnerMgr, poolMgr, log)
	listener := github.NewListener(ghClient, "arvm", poolMgr.GroupsOf(config.ProviderGitHub), disp, runnerMgr, log)
	giteaListener := gitea.NewListener(giteaClient, 5*time.Millisecond, poolMgr, s, disp, runnerMgr, log)
	apiServer := api.NewServer(config.APIConfig{Auth: config.AuthConfig{Mode: "required"}}, s, runnerMgr, poolMgr, disp, m, log)
	apiServer.WatchGitHub(listener.LastResponse)
	apiServer.WatchGitea(giteaListener.LastResponse, 5*time.Millisecond)
	server := httptest.NewServer(apiServer.Handler())
	t.Cleanup(server.Close)

	// Create a token for monitoring with the first token of the server
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, secret, err := s.CreateToken("first", []string{"admin"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	admin := client.New(server.URL, secret)
	token, err := admin.CreateToken(ctx, "monitoring", []string{"read"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	reader := client.New(server.URL, token.Token)
	checkTokens := func(revoked bool) {
		t.Helper()
		tokens, err := admin.ListTokens(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(tokens) != 2 || tokens[0].Name != "first" || tokens[0].Revoked || tokens[1].ID != token.ID || tokens[1].Name != "monitoring" || tokens[1].Revoked != revoked {
			t.Errorf("Expected the first token and the monitoring token with revoked=%v, got %+v", revoked, tokens)
		}
	}
	checkTokens(false)

	request := func(path, token string) *http.Response {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	scrape := func() metricstest.Series {
		t.Helper()
		resp := request("/api/v1/metrics", token.Token)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("Expected 200, got %d", resp.StatusCode)
		}
		return metricstest.Parse(t, resp.Body)
	}

	// Start a runner for the first of two jobs. The pool has no room for both.
	if ready, err := reader.Ready(ctx); ready || err != nil {
		t.Errorf("Expected not to be ready before the start, got %t and %v", ready, err)
	}
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		ghClient.WatchRateLimits(ctx)
	}()
	defer func() {
		cancel()
		<-watched
	}()
	if err := listener.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(listener.Stop)
	var name string
	select {
	case name = <-started:
	case <-time.After(20 * time.Second):
		t.Fatal("Timed out waiting for a runner")
	}
	if ready, err := reader.Ready(ctx); ready || err != nil {
		t.Errorf("Expected not to be ready before Gitea answers, got %t and %v", ready, err)
	}
	gt.setJob("queued")
	if err := giteaListener.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(giteaListener.Stop)
	eventually(t, "the server to be ready", func() error {
		if ready, err := reader.Ready(ctx); !ready || err != nil {
			return fmt.Errorf("got %t and %v", ready, err)
		}
		return nil
	})
	gh.send(1, []string{"JobAvailable", "JobStarted"}, name, 2, 1)

	var r client.Runner
	eventually(t, "a busy runner", func() error {
		runners, err := reader.ListRunners(ctx, "linux", "busy")
		if err != nil {
			t.Fatal(err)
		}
		if len(runners) != 1 {
			return fmt.Errorf("got %d busy runners", len(runners))
		}
		r = runners[0]
		return nil
	})
	if r.Name != name || r.CurrentJobID != 5 {
		t.Errorf("Unexpected runner: %+v", r)
	}
	for _, filter := range [][2]string{{"broken", ""}, {"linux", "idle"}} {
		if runners, err := reader.ListRunners(ctx, filter[0], filter[1]); err != nil || len(runners) != 0 {
			t.Errorf("Expected no runners for %v, got %v, %v", filter, runners, err)
		}
	}
	gh.mu.Lock()
	if gh.acquired != "[5]" {
		t.Errorf("Expected job 5 to be acquired, got %s", gh.acquired)
	}
	gh.mu.Unlock()

	// Follow its logs
	logs, logsWriter := io.Pipe()
	followed := make(chan error, 1)
	go func() {
		err := reader.FollowRunnerLogs(ctx, r.ID, logsWriter)
		logsWriter.CloseWithError(err)
		followed <- err
	}()
	fake.Append("Running job: build\n")
	var text strings.Builder
	for buf := make([]byte, 4096); !strings.Contains(text.String(), "[runner] Running job: build\n"); {
		n, err := logs.Read(buf)
		if err != nil {
			t.Fatalf("Expected the runner's output, got %q, %v", text.String(), err)
		}
		text.Write(buf[:n])
	}
	go func() { _, _ = io.Copy(io.Discard, logs) }()
	if !strings.Contains(text.String(), "[setup] installed\n") {
		t.Errorf("Expected the output of the setup, got %q", text.String())
	}

	// Collectors run at the same time, so wait for every series that is checked.
	// The runner can also get its job before arvm records that it was provisioned.
	var during metricstest.Series
	eventually(t, "the demand", func() error {
		during = scrape()
		return checkSeries(during, map[string]float64{
			`arvm_active_jobs`:                        1,
			`arvm_queue_size`:                         2, // One of each provider
			`arvm_runners{pool="linux",state="busy"}`: 1,
			`arvm_runner_provisioning_duration_seconds_count{backend="test-backend",pool="linux"}`: 1,
		})
	})

	// Complete the job
	select {
	case name := <-startedGitea:
		t.Errorf("Expected no runner for Gitea while that of GitHub is busy, got %s", name)
	default:
	}
	gh.send(2, []string{"JobCompleted"}, name, 0, 0)
	for id, timeout := "", time.After(20*time.Second); id != "2"; {
		select {
		case id = <-gh.handled:
		case <-timeout:
			t.Fatal("Timed out waiting for arvm to handle the completed job")
		}
	}
	// Do not wait for this. arvm also records the demand every 10 seconds, which
	// would hide that it did not do so for the message.
	if err := checkSeries(scrape(), map[string]float64{`arvm_active_jobs`: 0, `arvm_queue_size`: 1}); err != nil {
		t.Errorf("Expected only the demand of Gitea after the job: %v", err)
	}
	select {
	case err := <-followed:
		if err != nil {
			t.Errorf("Expected following to end with the runner, got %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Timed out waiting for the runner to be deleted")
	}
	for poolName, want := range map[string]int{"linux": 1, "linux-gitea": 0, "broken": 0} {
		jobs, err := reader.ListJobs(ctx, time.Hour, poolName)
		if err != nil || len(jobs) != want {
			t.Fatalf("Expected %d jobs in %s, got %v, %v", want, poolName, jobs, err)
		}
		if want == 1 && (jobs[0].Result != "succeeded" || jobs[0].RunnerID != r.ID || jobs[0].Repository != "my-org/my-repo" || jobs[0].Provider != "github" || r.Provider != "github") {
			t.Errorf("Unexpected job: %+v", jobs[0])
		}
	}

	// Now there is room for the job of Gitea
	select {
	case started := <-startedGitea:
		if name, address, _ := strings.Cut(started, " "); name == "" || name == r.Name || address != gt.URL {
			t.Errorf("Expected another runner for %s, got %q", gt.URL, started)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Timed out waiting for a runner for Gitea")
	}
	gt.setJob("in_progress")
	eventually(t, "a busy runner for Gitea", func() error {
		return checkSeries(scrape(), map[string]float64{
			`arvm_active_jobs`: 1,
			`arvm_queue_size`:  0,
			`arvm_runners{pool="linux-gitea",state="busy"}`: 1,
		})
	})
	gt.setJob("completed")
	eventually(t, "the runner of Gitea to be deleted", func() error {
		if runners, err := reader.ListRunners(ctx, "", ""); err != nil || len(runners) != 0 {
			return fmt.Errorf("got %v, %v", runners, err)
		}
		return nil
	})
	jobs, err := reader.ListJobs(ctx, time.Hour, "linux-gitea")
	if err != nil || len(jobs) != 1 || jobs[0].Result != "succeeded" || jobs[0].Repository != "my-org/my-repo" || jobs[0].Provider != "gitea" {
		t.Errorf("Expected a job of Gitea that succeeded, got %+v, %v", jobs, err)
	}

	// Look back in days, from the client and with since=7d
	if err := s.CreateJob(&store.Job{PoolID: "linux", Status: "completed", QueuedAt: time.Now().Add(-3 * duration.Day)}); err != nil {
		t.Fatal(err)
	}
	if jobs, err := reader.ListJobs(ctx, 7*duration.Day, "linux"); err != nil || len(jobs) != 2 {
		t.Errorf("Expected 2 jobs in the last 7 days, got %v, %v", jobs, err)
	}
	for since, want := range map[string]int{"7d": 2, "1d": 1} {
		resp := request("/api/v1/jobs?pool=linux&since="+since, token.Token)
		var jobs []client.Job
		if err := json.NewDecoder(resp.Body).Decode(&jobs); err != nil || len(jobs) != want {
			t.Errorf("Expected %d jobs since %s, got %v, %v", want, since, jobs, err)
		}
	}

	// Fail to provision a runner. No job is left, so the pool gets no others
	if err := poolMgr.Enable("broken"); err != nil {
		t.Fatal(err)
	}
	failed, err := runnerMgr.CreateRunner(ctx, "broken", nil)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the failure", func() error {
		return checkSeries(scrape(), map[string]float64{
			`arvm_runner_provisioning_failures_total{backend="test-backend",pool="broken"}`: 1,
			`arvm_runners{pool="broken",state="failed"}`:                                    1,
		})
	})
	// Collectors run at the same time, so that scrape can have older values of the
	// other series. arvm recorded all of them before the failure.
	after := scrape()
	if r, err := reader.GetRunner(ctx, failed); err != nil || !strings.Contains(r.ErrorMessage, "no such image") {
		t.Errorf("Expected the reason of the failure, got %+v, %v", r, err)
	}

	if err := checkSeries(after, map[string]float64{
		`arvm_queue_size`:                                                                      0,
		`arvm_active_jobs`:                                                                     0,
		`arvm_runners{pool="linux",state="busy"}`:                                              0,
		`arvm_runners{pool="broken",state="failed"}`:                                           1,
		`arvm_jobs_completed_total{pool="linux",result="succeeded"}`:                           1,
		`arvm_jobs_completed_total{pool="linux-gitea",result="succeeded"}`:                     1,
		`arvm_job_duration_seconds_sum{pool="linux"}`:                                          90,
		`arvm_job_duration_seconds_sum{pool="linux-gitea"}`:                                    90,
		`arvm_runner_provisioning_duration_seconds_count{backend="test-backend",pool="linux"}`: 1,
		// Each provider has a base of its own
		`arvm_backend_operations_total{backend="test-backend",operation="create",result="success"}`: 2,
		`arvm_backend_operations_total{backend="test-backend",operation="create",result="error"}`:   1,
		// Both runners, and the machine of the failed build
		`arvm_backend_operations_total{backend="test-backend",operation="delete",result="success"}`: 3,
		`arvm_backend_operations_total{backend="test-backend",operation="clone",result="success"}`:  2,
		`arvm_base_builds_total{backend="test-backend",result="success"}`:                           2,
		`arvm_base_builds_total{backend="test-backend",result="error"}`:                             1,
		`arvm_github_requests_total{code="200",endpoint="jit_config",method="POST"}`:                1,
		`arvm_github_requests_total{code="200",endpoint="acquire_jobs",method="POST"}`:              1,
		`arvm_github_requests_total{code="200",endpoint="messages",method="GET"}`:                   2,
		`arvm_gitea_requests_total{code="200",endpoint="register",method="POST"}`:                   1,
		`arvm_api_requests_total{code="201",method="POST",path="/api/v1/tokens"}`:                   1,
		`arvm_api_requests_total{code="200",method="GET",path="/api/v1/runners/{id}/logs"}`:         1,
	}); err != nil {
		t.Error(err)
	}

	if err := admin.Pause(ctx); err != nil {
		t.Fatal(err)
	}
	if status, err := reader.GetPause(ctx); err != nil || !status.Paused || time.Since(status.Since) > time.Minute || status.WaitingJobs != 0 {
		t.Errorf("Expected a pause, got %+v, %v", status, err)
	}
	paused := scrape()
	if err := admin.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	if status, err := reader.GetPause(ctx); err != nil || *status != (client.PauseStatus{}) {
		t.Errorf("Expected no pause, got %+v, %v", status, err)
	}

	// Every metric that is defined must really be recorded
	names := metricstest.Names(m, "arvm_")
	if len(names) < 10 {
		t.Errorf("Expected more metrics, got %v", names)
	}
	for _, name := range names {
		recorded := false
		for _, series := range []metricstest.Series{during, after, paused} {
			for key := range series {
				base, _, _ := strings.Cut(key, "{")
				recorded = recorded || (strings.TrimSuffix(base, "_count") == name && series[key] > 0)
			}
		}
		if !recorded {
			t.Errorf("Nothing recorded %s", name)
		}
	}

	// A revoked token cannot read them
	if err := admin.RevokeToken(ctx, token.ID); err != nil {
		t.Fatal(err)
	}
	checkTokens(true)
	if resp := request("/api/v1/metrics", token.Token); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("Expected 401, got %d", resp.StatusCode)
	}
}
