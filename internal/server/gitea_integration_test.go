//go:build integration && linux

package server

// This test runs a whole server with a real Gitea and with Docker containers as
// instances. It needs a Docker daemon and two images:
//
//	ARVM_IT_GITEA_IMAGE         Gitea server, see testdata/gitea/Dockerfile
//	ARVM_IT_GITEA_RUNNER_IMAGE  image of the instances, see testdata/runner/Dockerfile
//
// The instances download gitea-runner, so they need access to dl.gitea.com.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/backendtest"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/rs/zerolog"
)

const (
	itGitea = "arvm-it-server"
	itPool  = "it-gitea"
	// itInstances is what the names of all instances of itPool start with
	itInstances = "arvm-" + itPool + "-"
	itOrg       = "arvm-it"

	// waitingJob ends once its instance has the file /tmp/result, with the exit code
	// in it.
	waitingJob = "until [ -e /tmp/result ]; do sleep 0.2; done; exit \"$(cat /tmp/result)\""
)

// itTimeout limits each thing that a test waits for, such as an instance that has to
// download gitea-runner.
const itTimeout = 3 * time.Minute

// docker runs a docker command and returns its trimmed output.
func docker(stdin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("docker %s: %w: %s%s", args[0], err, &stdout, &stderr)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func mustDocker(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	out, err := docker(stdin, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// instances returns the names of the containers that the server created.
func instances() ([]string, error) {
	out, err := docker("", "ps", "--all", "--filter", "name=^/"+itInstances, "--format", "{{.Names}}")
	return strings.Fields(out), err
}

// removeContainers removes everything that this test or an earlier one left.
func removeContainers(t *testing.T) {
	names, err := instances()
	if err != nil {
		t.Error(err)
	}
	if _, err := docker("", append([]string{"rm", "--force", "--volumes", itGitea}, names...)...); err != nil {
		t.Error(err)
	}
}

// giteaIT is a Gitea server, and an arvm server that can be stopped and started.
type giteaIT struct {
	*testing.T
	url     string
	token   string
	cfg     *config.Config
	log     *bytes.Buffer
	srv     *Server
	stopSrv func()
}

func (g *giteaIT) eventually(what string, check func() error) {
	g.Helper()
	err := check()
	for end := time.Now().Add(itTimeout); err != nil; err = check() {
		if time.Now().After(end) {
			g.Fatalf("Timed out waiting for %s: %v", what, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// call sends a request to Gitea's API and decodes the answer into out, unless it is
// nil.
func (g *giteaIT) call(method, path string, body, out any) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, g.url+"/api/v1"+path, bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "token "+g.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, answer)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(answer, out)
}

func (g *giteaIT) mustCall(method, path string, body, out any) {
	g.Helper()
	if err := g.call(method, path, body, out); err != nil {
		g.Fatal(err)
	}
}

// startGitea starts the server with the image, and creates an organization and an
// access token.
func (g *giteaIT) startGitea(image string) {
	g.Helper()
	// Containers and this test reach Gitea at the same address
	var gateway string
	for _, address := range strings.Fields(mustDocker(g.T, "", "network", "inspect", "bridge", "--format", "{{range .IPAM.Config}}{{.Gateway}} {{end}}")) {
		if ip := net.ParseIP(address); ip != nil && ip.To4() != nil {
			gateway = cmp.Or(gateway, address)
		}
	}
	l, err := net.Listen("tcp", net.JoinHostPort(gateway, "0"))
	if err != nil {
		g.Fatalf("Cannot use the gateway of Docker's default bridge: %v", err)
	}
	address := l.Addr().String()
	_ = l.Close()
	g.url = "http://" + address

	mustDocker(g.T, "", "run", "--detach", "--name", itGitea, "--publish", address+":3000",
		"--env", "GITEA__database__DB_TYPE=sqlite3",
		"--env", "GITEA__security__INSTALL_LOCK=true",
		"--env", "GITEA__actions__ENABLED=true",
		"--env", "GITEA__server__ROOT_URL="+g.url+"/",
		image)
	g.eventually("Gitea to start", func() error {
		resp, err := http.Get(g.url + "/api/healthz")
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return errors.New(resp.Status)
		}
		return nil
	})

	admin := []string{"exec", "--user", "git", itGitea, "gitea", "admin", "user"}
	mustDocker(g.T, "", append(admin, "create", "--admin", "--username", "arvm-admin", "--random-password",
		"--email", "arvm-admin@example.com", "--must-change-password=false")...)
	g.token = mustDocker(g.T, "", append(admin, "generate-access-token", "--username", "arvm-admin", "--scopes", "all", "--raw")...)
	g.mustCall(http.MethodPost, "/orgs", map[string]any{"username": itOrg}, nil)
}

// start starts the arvm server.
func (g *giteaIT) start() {
	g.Helper()
	srv, err := New(g.cfg, logging.NewWithOutput("debug", zerolog.SyncWriter(g.log)))
	if err != nil {
		g.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	g.srv = srv
	g.stopSrv = func() {
		g.Helper()
		cancel()
		select {
		case err := <-done:
			if err != nil {
				g.Errorf("Unexpected error of the server: %v", err)
			}
		case <-time.After(itTimeout):
			g.Error("Timed out waiting for the server to stop")
		}
		g.stopSrv = func() {}
	}
}

// push creates a repository with a workflow that has these jobs, and returns the
// repository's name and the ID of the run.
func (g *giteaIT) push(name, jobs string) (repo string, run int64) {
	g.Helper()
	repo = itOrg + "/" + name
	g.mustCall(http.MethodPost, "/orgs/"+itOrg+"/repos", map[string]any{"name": name, "auto_init": true, "default_branch": "main"}, nil)
	g.mustCall(http.MethodPost, "/repos/"+repo+"/contents/.gitea/workflows/test.yml", map[string]any{
		"branch":  "main",
		"message": "Add a workflow",
		"content": base64.StdEncoding.EncodeToString([]byte("on: push\njobs:\n" + jobs)),
	}, nil)
	g.eventually("a workflow run", func() error {
		var runs struct {
			Runs []struct {
				ID int64 `json:"id"`
			} `json:"workflow_runs"`
		}
		if err := g.call(http.MethodGet, "/repos/"+repo+"/actions/runs", nil, &runs); err != nil {
			return err
		}
		if len(runs.Runs) != 1 {
			return fmt.Errorf("got %d runs", len(runs.Runs))
		}
		run = runs.Runs[0].ID
		return nil
	})
	return repo, run
}

// job returns the YAML of a job with one step.
func job(name, label, script string) string {
	return fmt.Sprintf("  %s:\n    runs-on: %s\n    steps:\n      - run: |\n          %s\n", name, label, script)
}

func runPath(repo string, run int64) string {
	return fmt.Sprintf("/repos/%s/actions/runs/%d", repo, run)
}

// waitForRun waits until Gitea has a result for a run.
func (g *giteaIT) waitForRun(repo string, run int64, want string) {
	g.Helper()
	g.eventually("the run to end with "+want, func() error {
		var got struct{ Status, Conclusion string }
		if err := g.call(http.MethodGet, runPath(repo, run), nil, &got); err != nil {
			return err
		}
		if got.Status != "completed" || got.Conclusion != want {
			return fmt.Errorf("got %+v", got)
		}
		return nil
	})
}

// waitForInstance waits until an instance runs a job, and returns its name.
func (g *giteaIT) waitForInstance() string {
	g.Helper()
	var name string
	g.eventually("an instance with a job", func() error {
		runners, err := g.srv.store.ListRunners("", "busy")
		if err != nil {
			return err
		}
		if len(runners) != 1 {
			return fmt.Errorf("got %d busy runners", len(runners))
		}
		name = runners[0].Name
		return nil
	})
	return name
}

// finish ends the waitingJob of an instance.
func (g *giteaIT) finish(instance string, code int) {
	g.Helper()
	mustDocker(g.T, "", "exec", instance, "bash", "-c", fmt.Sprintf("echo %d >/tmp/new && mv /tmp/new /tmp/result", code))
}

// waitForResults waits until arvm has these results for the jobs of a repository,
// oldest first.
func (g *giteaIT) waitForResults(repo string, want ...string) []*store.Job {
	g.Helper()
	var jobs []*store.Job
	g.eventually("the results in arvm", func() error {
		all, err := g.srv.store.ListJobs(time.Time{}, "")
		if err != nil {
			return err
		}
		jobs = nil
		var got []string
		for _, j := range all {
			if j.Repository.String == repo {
				jobs = append(jobs, j)
			}
		}
		slices.SortFunc(jobs, func(a, b *store.Job) int { return cmp.Compare(a.GitHubJobID, b.GitHubJobID) })
		for _, j := range jobs {
			got = append(got, j.Result.String)
		}
		if !slices.Equal(got, want) {
			return fmt.Errorf("expected %q, got %q", want, got)
		}
		return nil
	})
	return jobs
}

// checkNothingLeft checks that neither arvm nor Gitea has a runner.
func (g *giteaIT) checkNothingLeft() {
	g.Helper()
	g.eventually("everything to be removed", func() error {
		names, err := instances()
		if err != nil || len(names) > 0 {
			return fmt.Errorf("instances: %v, %w", names, err)
		}
		var list struct {
			Runners []struct{ Name, Status string } `json:"runners"`
		}
		if err := g.call(http.MethodGet, "/orgs/"+itOrg+"/actions/runners", nil, &list); err != nil {
			return err
		}
		runners, err := g.srv.store.ListRunners("", "")
		if err != nil || len(runners)+len(list.Runners) > 0 {
			return fmt.Errorf("%d runners in arvm, in Gitea: %+v, %w", len(runners), list.Runners, err)
		}
		return nil
	})
}

func TestIntegrationGitea(t *testing.T) {
	giteaImage := backendtest.RequireEnv(t, "ARVM_IT_GITEA_IMAGE")
	runnerImage := backendtest.RequireEnv(t, "ARVM_IT_GITEA_RUNNER_IMAGE")

	g := &giteaIT{T: t, log: &bytes.Buffer{}, stopSrv: func() {}}
	removeContainers(t)
	t.Cleanup(func() { removeContainers(t) })
	g.startGitea(giteaImage)

	var err error
	g.cfg, err = config.Parse(fmt.Appendf(nil, `
gitea:
  url: %s
  token: %s
  scope: {type: organization, name: %s}
  poll_interval: 1s
backends:
  - name: docker
    type: docker
    settings: {runtime: runc}
pools:
  - name: %s
    backend: docker
    labels: [it-linux]
    max_runners: 1
    ephemeral: true
    max_job_time: 1h
    instance: {image: %q, cpus: 1, memory_mb: 1024}
api:
  listen: 127.0.0.1:0
  auth: {mode: optional}
database:
  path: %s
`, g.url, g.token, itOrg, itPool, runnerImage, filepath.Join(t.TempDir(), "arvm.db")), "yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	g.start()
	t.Cleanup(func() {
		g.T = t
		g.stopSrv()
		if t.Failed() {
			t.Logf("Log of the server:\n%s", g.log)
		}
	})

	for _, tt := range []struct {
		name string
		run  func(g *giteaIT)
	}{
		{"success", testGiteaSuccess},
		{"failure-and-rerun", testGiteaRerun},
		{"canceled", testGiteaCanceled},
		{"three-jobs", testGiteaThreeJobs},
		{"no-pool", testGiteaNoPool},
		{"registration-token", testGiteaRegistrationToken},
		{"disabled-runner", testGiteaDisabledRunner},
		{"restart", testGiteaRestart},
		{"finished-while-stopped", testGiteaFinishedWhileStopped},
		{"job-time", testGiteaJobTime},
	} {
		if !t.Run(tt.name, func(t *testing.T) {
			g.T = t
			tt.run(g)
			g.checkNothingLeft()
		}) {
			break // The next one could wait for what this one left
		}
	}
}

func testGiteaSuccess(g *giteaIT) {
	repo, run := g.push("success", job("test", "it-linux", "git --version"))
	g.waitForRun(repo, run, "success")
	jobs := g.waitForResults(repo, "succeeded")
	g.checkNothingLeft() // The logs are saved before the instance is deleted

	w := httptest.NewRecorder()
	g.srv.apiServer.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://localhost/api/v1/runners/"+jobs[0].RunnerID.String+"/logs", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "[runner] ") {
		g.Errorf("Expected the logs of the runner, got %d: %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	g.srv.apiServer.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://localhost/ready", nil))
	if w.Code != http.StatusOK {
		g.Errorf("Expected the server to be ready, got %d", w.Code)
	}
}

// arvm looks at the instance every five seconds.
func (g *giteaIT) checkUsage(repo, result string) {
	g.Helper()
	g.eventually("what the job used", func() error {
		u := g.waitForResults(repo, result)[0].Usage
		if u.CPUSeconds.Float64 <= 0 || u.CPUSeconds.Float64 > 600 || u.MemoryPeakBytes.Int64 < 1<<20 || u.DiskUsedBytes.Valid {
			return fmt.Errorf("unexpected numbers: %+v", u)
		}
		return nil
	})
}

func testGiteaRerun(g *giteaIT) {
	repo, run := g.push("rerun", job("test", "it-linux", waitingJob))
	first := g.waitForInstance()
	time.Sleep(11 * time.Second)
	g.finish(first, 3)
	g.waitForRun(repo, run, "failure")
	g.checkUsage(repo, "failed")

	g.mustCall(http.MethodPost, runPath(repo, run)+"/rerun", nil, nil)
	second := g.waitForInstance()
	if second == first {
		g.Errorf("Expected another instance than %s", first)
	}
	g.finish(second, 0)
	g.waitForRun(repo, run, "success")
	g.waitForResults(repo, "failed", "succeeded")
}

func testGiteaCanceled(g *giteaIT) {
	repo, run := g.push("canceled", job("test", "it-linux", waitingJob))
	g.waitForInstance()
	g.mustCall(http.MethodPost, runPath(repo, run)+"/cancel", nil, nil)
	g.waitForRun(repo, run, "cancelled")
	g.waitForResults(repo, "canceled")
}

func testGiteaThreeJobs(g *giteaIT) {
	// Watch for a second instance until all jobs are done
	var most atomic.Int32
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			names, err := instances()
			if err != nil {
				g.Error(err)
			}
			most.Store(max(most.Load(), int32(len(names))))
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	repo, run := g.push("three-jobs", job("a", "it-linux", "sleep 1")+job("b", "it-linux", "sleep 1")+job("c", "it-linux", "sleep 1"))
	func() {
		defer func() {
			close(stop)
			<-stopped
		}()
		g.waitForRun(repo, run, "success")
		g.waitForResults(repo, "succeeded", "succeeded", "succeeded")
	}()
	if n := most.Load(); n != 1 {
		g.Errorf("Expected one instance at a time, got %d", n)
	}
}

func testGiteaNoPool(g *giteaIT) {
	repo, run := g.push("no-pool", job("test", "it-other", "true"))
	const logged = "No Gitea pool has the labels of a job"
	time.Sleep(5 * time.Second) // Several polls
	var got struct{ Status string }
	g.mustCall(http.MethodGet, runPath(repo, run), nil, &got)
	if names, err := instances(); err != nil || len(names) > 0 || got.Status != "queued" {
		g.Errorf("Expected the job to wait without an instance, got %q, %v, %v", got.Status, names, err)
	}
	g.waitForResults(repo) // None
	g.mustCall(http.MethodPost, runPath(repo, run)+"/cancel", nil, nil)
	g.waitForRun(repo, run, "cancelled")
	g.stopSrv() // Nothing may write to the log while it is read
	if n := strings.Count(g.log.String(), logged); n != 1 {
		g.Errorf("Expected %q once in the log, got %d", logged, n)
	}
	g.start()
}

// findSecret looks for the text from stdin in the files, the command lines and the
// environments of an instance. The text is in no file or argument of the search.
const findSecret = `IFS= read -r secret
places=()
for place in /*; do
  case "$place" in /proc | /sys) ;; *) places+=("$place") ;; esac
done
# Only one grep, since the secret can be read once
grep -rlFs -f <(printf '%s' "$secret") -- "${places[@]}"
for file in /proc/[0-9]*/environ /proc/[0-9]*/cmdline; do
  if tr '\0' '\n' <"$file" 2>/dev/null | grep -qF -f <(printf '%s' "$secret"); then echo "$file"; fi
done
true`

// A job must not be able to register runners, or to use arvm's access to Gitea.
func testGiteaRegistrationToken(g *giteaIT) {
	repo, run := g.push("registration-token", job("test", "it-linux", waitingJob))
	instance := g.waitForInstance()
	// Gitea returns the token that arvm got before, since it is shared
	var registration, again struct{ Token string }
	const path = "/orgs/" + itOrg + "/actions/runners/registration-token"
	g.mustCall(http.MethodPost, path, nil, &registration)
	g.mustCall(http.MethodPost, path, nil, &again)
	if registration.Token == "" || registration.Token != again.Token {
		g.Fatal("Expected Gitea to return the same registration token again")
	}

	search := func(secret string) string {
		g.Helper()
		return mustDocker(g.T, secret+"\n", "exec", "--interactive", instance, "bash", "-c", findSecret)
	}
	for name, secret := range map[string]string{"registration": registration.Token, "access": g.token} {
		if found := search(secret); found != "" {
			g.Errorf("Found the %s token in the instance: %s", name, found)
		}
	}
	// Show that the search works in files and in processes
	if found := search(instance); !strings.Contains(found, "/etc/hostname") || !strings.Contains(found, "/environ") {
		g.Errorf("Expected to find the host name in a file and in the environment, got %q", found)
	}
	if found := search("gitea-runner"); !strings.Contains(found, "/cmdline") {
		g.Errorf("Expected to find the runner's process, got %q", found)
	}

	g.finish(instance, 0)
	g.waitForRun(repo, run, "success")
	g.waitForResults(repo, "succeeded")
	g.checkNothingLeft()
	jobs, err := g.srv.store.ListJobs(time.Time{}, itPool)
	if err != nil {
		g.Fatal(err)
	}
	var logs strings.Builder
	for _, j := range jobs {
		entries, err := g.srv.store.ListRunnerLogs(j.RunnerID.String, 0)
		if err != nil {
			g.Fatal(err)
		}
		for _, entry := range entries {
			logs.WriteString(entry.Message)
		}
	}
	g.stopSrv() // Nothing may write to the log while it is read
	logs.WriteString(g.log.String())
	for name, secret := range map[string]string{"registration": registration.Token, "access": g.token} {
		if strings.Contains(logs.String(), secret) {
			g.Errorf("Found the %s token in arvm's logs", name)
		}
	}
	g.start()
}

// arvm disables a runner before it looks for a job that the runner may have. If it has
// one, it must still be gone from Gitea after the job.
func testGiteaDisabledRunner(g *giteaIT) {
	repo, run := g.push("disabled-runner", job("test", "it-linux", waitingJob))
	instance := g.waitForInstance()
	r, err := g.srv.store.GetRunnerByName(instance)
	if err != nil || r == nil {
		g.Fatalf("Expected the runner of the instance, got %v, %v", r, err)
	}
	g.mustCall(http.MethodPatch, fmt.Sprintf("/orgs/%s/actions/runners/%d", itOrg, r.GitHubRunnerID.Int64), map[string]any{"disabled": true}, nil)
	g.finish(instance, 0)
	g.waitForRun(repo, run, "success")
	g.waitForResults(repo, "succeeded")
}

func testGiteaRestart(g *giteaIT) {
	repo, run := g.push("restart", job("test", "it-linux", waitingJob))
	instance := g.waitForInstance()
	g.stopSrv()
	g.start()
	time.Sleep(3 * time.Second) // Several polls
	if got := g.waitForInstance(); got != instance {
		g.Errorf("Expected the instance %s to stay, got %s", instance, got)
	}
	g.finish(instance, 0)
	g.waitForRun(repo, run, "success")
	g.waitForResults(repo, "succeeded")
}

func testGiteaFinishedWhileStopped(g *giteaIT) {
	repo, run := g.push("finished-while-stopped", job("test", "it-linux", waitingJob))
	instance := g.waitForInstance()
	g.stopSrv()
	g.finish(instance, 0)
	g.waitForRun(repo, run, "success")
	g.start()
	g.waitForResults(repo, "succeeded")
}

// The real runner ends its job at the signal, also if the step ignores signals, and arvm
// gets the result before it would delete the instance with the job.
func testGiteaJobTime(g *giteaIT) {
	repo, run := g.push("job-time", job("test", "it-linux", "trap '' INT TERM; "+waitingJob))
	instance := g.waitForInstance()
	if _, err := g.srv.store.DB().Exec("UPDATE runners SET busy_at = ? WHERE name = ?", time.Now().Add(-2*time.Hour), instance); err != nil {
		g.Fatal(err)
	}
	g.waitForRun(repo, run, "cancelled")
	jobs := g.waitForResults(repo, "canceled")
	g.checkNothingLeft()

	w := httptest.NewRecorder()
	g.srv.apiServer.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://localhost/api/v1/runners/"+jobs[0].RunnerID.String+"/logs", nil))
	if !strings.Contains(w.Body.String(), "[limit] The job ran longer than max_job_time (1h), stopping it") {
		g.Errorf("Expected the reason in the logs of the runner, got %s", w.Body)
	}
	if strings.Contains(g.log.String(), "whose job did not stop in time") {
		g.Error("Expected that the runner stops by itself")
	}
}
