package runner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/jobusage"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

var (
	commit1 = strings.Repeat("1", 40)
	commit2 = strings.Repeat("2", 40)
	commit3 = strings.Repeat("3", 40)
)

// archiveOf returns an archive as GitHub makes them, with files of these names.
func archiveOf(t *testing.T, commit string, names ...string) string {
	t.Helper()
	var data bytes.Buffer
	zipped := gzip.NewWriter(&data)
	archive := tar.NewWriter(zipped)
	headers := []*tar.Header{{Typeflag: tar.TypeXGlobalHeader, Name: "pax_global_header", PAXRecords: map[string]string{"comment": commit}}}
	for _, name := range names {
		headers = append(headers, &tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(name))})
	}
	for _, h := range headers {
		if err := archive.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			if _, err := archive.Write([]byte(h.Name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := errors.Join(archive.Close(), zipped.Close()); err != nil {
		t.Fatal(err)
	}
	return data.String()
}

// refsOf returns the answer of a git server with these lines.
func refsOf(lines ...string) string {
	packet := func(line string) string { return fmt.Sprintf("%04x%s", len(line)+4, line) }
	text := packet("# service=git-upload-pack\n") + "0000" + packet(commit3+" HEAD\x00multi_ack\n")
	for _, line := range lines {
		text += packet(line + "\n")
	}
	return text + "0000"
}

// actionTest is a manager with an actionCache, and stands in for GitHub.
type actionTest struct {
	*tracked
	h    *hostTest
	dir  string
	refs map[string][]string // By the repository in lowercase
	// change replaces an answer
	change func(r *http.Request) *http.Response
}

func newActionTest(t *testing.T, entries ...string) *actionTest {
	t.Helper()
	at := &actionTest{tracked: newTracked(t), h: newHostTest(t)}
	at.h.answer = at.answer
	at.refs = map[string][]string{"actions/checkout": {commit1 + " refs/tags/v5"}, "a/b": {commit2 + " refs/heads/main"}}
	at.m.log, at.m.now = at.h.m.log, time.Now
	at.dir = filepath.Join(filepath.Dir(at.h.dir), "actions")
	actions, err := config.ParseCachedActions(entries)
	if err != nil {
		t.Fatal(err)
	}
	at.m.actions = newActionCache(filepath.Dir(at.dir), actions)
	if at.m.actions != nil {
		at.m.actions.client.Transport = at.h
		at.m.actions.free = func(string) (uint64, error) { return at.h.free, nil }
		at.m.prepareActions()
	}
	return at
}

func (at *actionTest) answer(r *http.Request) (*http.Response, error) {
	resp := reply(http.StatusUnauthorized, "")
	path := strings.ToLower(strings.Trim(r.URL.Path, "/"))
	if repository, isRefs := strings.CutSuffix(path, "/info/refs"); isRefs {
		if refs, ok := at.refs[repository]; ok && r.URL.RawQuery == "service=git-upload-pack" {
			resp = reply(http.StatusOK, refsOf(refs...))
		}
	} else if repository, file, ok := strings.Cut(path, "/archive/"); ok {
		resp = reply(http.StatusFound, "")
		resp.Header.Set("Location", "https://codeload.github.com/"+repository+"/tar.gz/"+strings.TrimSuffix(file, ".tar.gz"))
	} else if r.URL.Host == "codeload.github.com" {
		commit := path[strings.LastIndex(path, "/")+1:]
		resp = reply(http.StatusOK, archiveOf(at.T, commit, "top/action.yml", "top/dist/"+commit))
		resp.ContentLength = -1
	}
	if at.change != nil {
		if other := at.change(r); other != nil {
			resp = other
		}
	}
	resp.Request = r
	return resp, nil
}

func (at *actionTest) wantFiles(want ...string) {
	at.Helper()
	entries, err := os.ReadDir(at.dir)
	if err != nil {
		at.Fatal(err)
	}
	var got []string
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	if !slices.Equal(got, want) {
		at.Errorf("Expected the files %v, got %v", want, got)
	}
}

func (at *actionTest) wantWarnings(n int, texts ...string) {
	at.Helper()
	log := at.h.logs.String()
	if got := strings.Count(log, `"warn"`); got != n {
		at.Errorf("Expected %d warnings, got:\n%s", n, log)
	}
	for _, text := range texts {
		if !strings.Contains(log, text) {
			at.Errorf("Expected %q in the log, got:\n%s", text, log)
		}
	}
}

func fileOf(repository, commit string) string {
	return strings.ReplaceAll(repository, "/", "_") + "_" + commit + ".tar.gz"
}

func TestActions_FindCommit(t *testing.T) {
	for _, tc := range []struct {
		name, reference string
		refs            []string
		want, warning   string
	}{
		{"tag", "v5", []string{commit1 + " refs/tags/v5"}, commit1, ""},
		{"branch", "main", []string{commit1 + " refs/heads/main"}, commit1, ""},
		{"slash", "releases/v1", []string{commit1 + " refs/heads/v1", commit2 + " refs/heads/releases/v1"}, commit2, ""},
		{"annotated tag", "v5", []string{commit1 + " refs/tags/v5", commit2 + " refs/tags/v5^{}"}, commit2, ""},
		{"annotated tag and branch", "v5", []string{commit2 + " refs/heads/v5", commit1 + " refs/tags/v5", commit2 + " refs/tags/v5^{}"}, commit2, ""},
		{"tag and branch", "v5", []string{commit2 + " refs/heads/v5", commit1 + " refs/tags/v5"}, "", commit1 + " for the tag and " + commit2 + " for the branch"},
		{"other names", "v5", []string{commit1 + " refs/tags/v5.0", commit1 + " refs/pull/v5", commit1 + " refs/tags/V5"}, "", "no such tag or branch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := newActionTest(t, "actions/checkout@"+tc.reference)
			at.refs["actions/checkout"] = tc.refs
			at.m.updateActions(t.Context())
			if tc.want == "" {
				at.wantFiles()
				at.wantWarnings(1, tc.warning, `"action":"actions/checkout@`+tc.reference)
				return
			}
			at.wantFiles(fileOf("actions/checkout", tc.want))
			at.wantWarnings(0)
		})
	}

	commit := strings.Repeat("ab12", 10)
	at := newActionTest(t, "actions/checkout@"+commit1, "a/b@"+strings.ToUpper(commit))
	at.m.updateActions(t.Context())
	at.wantFiles(fileOf("a/b", commit), fileOf("actions/checkout", commit1))
	at.wantWarnings(0)
	for _, request := range at.h.requests {
		if strings.Contains(request, "info/refs") {
			t.Errorf("Expected no lookup of a commit, got %s", request)
		}
	}
}

func TestReadRefs_Damaged(t *testing.T) {
	good := refsOf(commit1 + " refs/tags/v5")
	for _, text := range []string{"", "<html>not a list</html>", good[:len(good)-4], good[:len(good)-10], "0003", "zzzz"} {
		if refs, err := readRefs(strings.NewReader(text), "refs/tags/v5"); err == nil {
			t.Errorf("%q: expected an error, got %v", text, refs)
		}
	}
	if refs, err := readRefs(strings.NewReader(good), "refs/tags/v5", "refs/tags/v6"); err != nil || !slices.Equal(refs, []string{commit1, ""}) {
		t.Errorf("Expected the commit, got %v, %v", refs, err)
	}
}

func redirect(to string) *http.Response {
	resp := reply(http.StatusFound, "")
	resp.Header.Set("Location", to)
	return resp
}

func TestActions_Download(t *testing.T) {
	archive := func(content string) func(r *http.Request) *http.Response {
		return func(r *http.Request) *http.Response {
			if r.URL.Host != "codeload.github.com" {
				return nil
			}
			return reply(http.StatusOK, content)
		}
	}
	leads := func(to string) func(r *http.Request) *http.Response {
		return func(r *http.Request) *http.Response {
			if !strings.Contains(r.URL.Path, "/archive/") {
				return nil
			}
			return redirect(strings.ReplaceAll(to, "COMMIT", commit1))
		}
	}
	good := archiveOf(t, commit1, "top/a")
	for _, tc := range []struct {
		name    string
		change  func(r *http.Request) *http.Response
		free    uint64
		warning string
	}{
		{"good", archive(good), 0, ""},
		{"spelling", leads("https://codeload.github.com/actions/checkout/tar.gz/COMMIT"), 0, ""},
		{"other host", leads("https://example.com/actions/checkout/tar.gz/COMMIT"), 0, "unexpected redirect"},
		{"HTTP", leads("http://codeload.github.com/actions/checkout/tar.gz/COMMIT"), 0, "unexpected redirect"},
		{"other repository", leads("https://codeload.github.com/actions/other/tar.gz/COMMIT"), 0, "the repository is actions/other now"},
		{"other form", leads("https://codeload.github.com/actions/checkout/new/tar.gz/COMMIT"), 0, "unexpected address"},
		{"signed", leads("https://codeload.github.com/actions/checkout/new/COMMIT?sig=s3cret"), 0, "unexpected address on codeload.github.com"},
		{"other commit", leads("https://codeload.github.com/actions/checkout/tar.gz/" + commit2), 0, "unexpected address"},
		{"no redirect", func(r *http.Request) *http.Response {
			if strings.Contains(r.URL.Path, "/archive/") {
				return reply(http.StatusOK, good)
			}
			return nil
		}, 0, "unexpected address"},
		{"other host of GitHub", func(r *http.Request) *http.Response {
			switch {
			case strings.Contains(r.URL.Path, "/archive/"):
				return redirect("https://github.com/actions/checkout/tar.gz/" + commit1)
			case strings.Contains(r.URL.Path, "/tar.gz/"):
				return reply(http.StatusOK, good)
			}
			return nil
		}, 0, "unexpected address"},
		{"missing", func(r *http.Request) *http.Response {
			if strings.Contains(r.URL.Path, "/archive/") {
				return reply(http.StatusNotFound, "")
			}
			return nil
		}, 0, "the repository or commit does not exist, or the repository is private"},
		{"page", archive("<html></html>"), 0, "not a complete archive"},
		{"cut off", archive(good[:len(good)-30]), 0, "not a complete archive"},
		{"wrong checksum", archive(good[:len(good)-8] + "12345678"), 0, "not a complete archive"},
		{"two directories", archive(archiveOf(t, commit1, "top/a", "other/a")), 0, "exactly one directory"},
		{"no directory", archive(archiveOf(t, commit1, "a")), 0, "exactly one directory"},
		{"empty", archive(archiveOf(t, commit1)), 0, "it is empty"},
		{"for another commit", archive(archiveOf(t, commit2, "top/a")), 0, "another commit"},
		{"too large", func(r *http.Request) *http.Response {
			if r.URL.Host != "codeload.github.com" {
				return nil
			}
			resp := reply(http.StatusOK, "")
			resp.Body, resp.ContentLength = io.NopCloser(io.LimitReader(zeros{}, maxAction+5)), -1
			return resp
		}, 0, "larger than 200 MB"},
		{"no space", nil, 1<<30 + maxAction - 1, "are free in"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := newActionTest(t, "Actions/Checkout@v5")
			at.change = tc.change
			if tc.free != 0 {
				at.h.free = tc.free
			}
			at.m.updateActions(t.Context())
			if tc.warning != "" {
				at.wantFiles()
				at.wantWarnings(1, tc.warning)
				if strings.Contains(at.h.logs.String(), "s3cret") {
					t.Errorf("Expected no address, got:\n%s", at.h.logs.String())
				}
				return
			}
			at.wantFiles(fileOf("actions/checkout", commit1))
			at.wantWarnings(0)
			if info, err := os.Stat(filepath.Join(at.dir, fileOf("actions/checkout", commit1))); err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("Expected a private file, got %v, %v", info, err)
			}
		})
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestActions_NewCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		at := newActionTest(t, "actions/checkout@v5", "actions/checkout@v5.0", "a/b@main")
		at.refs["actions/checkout"] = []string{commit1 + " refs/tags/v5", commit1 + " refs/tags/v5.0"}
		at.m.updateActions(t.Context())
		old, other := fileOf("actions/checkout", commit1), fileOf("a/b", commit2)
		at.wantFiles(other, old)
		if at.h.count() != 7 { // Three lookups, and two downloads with a redirect
			t.Errorf("Expected one download for each commit, got %v", at.h.requests)
		}

		at.refs["actions/checkout"] = []string{commit3 + " refs/tags/v5", commit1 + " refs/tags/v5.0"}
		time.Sleep(actionInterval - time.Second)
		at.m.updateActions(t.Context())
		if at.h.count() != 7 {
			t.Errorf("Expected no request before a day, got %v", at.h.requests)
		}
		// The download of the new commit fails, and a/b is private now
		delete(at.refs, "a/b")
		at.change = func(r *http.Request) *http.Response {
			if r.URL.Host == "codeload.github.com" {
				return reply(http.StatusBadGateway, "")
			}
			return nil
		}
		time.Sleep(time.Second)
		at.m.updateActions(t.Context())
		at.wantFiles(other, old)
		at.wantWarnings(2, "codeload.github.com answered with status 502", "the repository does not exist or is private")

		at.change = nil
		time.Sleep(downloadRetry)
		at.m.updateActions(t.Context())
		at.wantFiles(other, old, fileOf("actions/checkout", commit3))
		at.refs["actions/checkout"][1] = commit3 + " refs/tags/v5.0"
		time.Sleep(actionInterval)
		at.m.updateActions(t.Context())
		at.wantFiles(other, fileOf("actions/checkout", commit3))
		at.wantWarnings(2)

		// A failure after a success is new, and its first retry comes soon
		at.refs["a/b"] = []string{commit2 + " refs/heads/main"}
		time.Sleep(maxActionRetry)
		at.m.updateActions(t.Context())
		delete(at.refs, "a/b")
		time.Sleep(actionInterval)
		at.m.updateActions(t.Context())
		at.wantWarnings(3)
		at.refs["a/b"] = []string{commit3 + " refs/heads/main"}
		time.Sleep(downloadRetry)
		at.m.updateActions(t.Context())
		at.wantFiles(fileOf("a/b", commit3), fileOf("actions/checkout", commit3))
	})
}

// Requests get rarer while an entry fails, and the other one is not affected.
func TestActions_Retry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		at := newActionTest(t, "actions/checkout@v5", "private/action@v1")
		at.b.onHost = true
		var times []time.Duration
		start := time.Now()
		at.change = func(r *http.Request) *http.Response {
			if strings.HasPrefix(r.URL.Path, "/private/") {
				times = append(times, time.Since(start))
			}
			return nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), 23*time.Hour)
		defer cancel()
		at.m.actionLoop(ctx)
		want := []time.Duration{0, 5 * time.Minute, 15 * time.Minute, 35 * time.Minute, 75 * time.Minute, 155 * time.Minute, 315 * time.Minute, 635 * time.Minute, 995 * time.Minute, 1355 * time.Minute}
		if !slices.Equal(times, want) {
			t.Errorf("Expected requests after %v, got %v", want, times)
		}
		if at.h.count() != len(want)+3 {
			t.Errorf("Expected one lookup and one download of the other entry, got %v", at.h.requests)
		}
		at.wantFiles(fileOf("actions/checkout", commit1))
		at.wantWarnings(1, "private/action@v1", "github.com answered with status 401")
	})
}

// A file that changed on the host comes back after some minutes, and not after a day.
func TestActions_ChangedFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		at := newActionTest(t, "actions/checkout@v5")
		at.b.onHost = true
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go at.m.actionLoop(ctx)
		time.Sleep(time.Hour + time.Second)
		name := fileOf("actions/checkout", commit1)
		at.wantFiles(name)

		writeFile(t, filepath.Join(at.dir, name), "changed")
		if files := at.m.openActions(); len(files) != 0 {
			t.Errorf("Expected no file, got %v", files)
		}
		time.Sleep(downloadRetry - time.Second)
		synctest.Wait()
		at.wantFiles()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		at.wantFiles(name)
		at.wantWarnings(1, "not as it was downloaded")
	})
}

func TestActions_OnlyRemote(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		at := newActionTest(t, "actions/checkout@v5")
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		at.m.actionLoop(ctx)
		at.wantWarnings(1, "global.cached_actions has no effect")
		if at.h.count() != 0 {
			t.Errorf("Expected no requests, got %v", at.h.requests)
		}
	})
}

// A manager that stops ends a download.
func TestActions_Stop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		at := newActionTest(t, "actions/checkout@v5")
		at.b.onHost = true
		at.h.answer = func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		go func() {
			time.Sleep(time.Second)
			close(at.m.stopCh)
		}()
		at.m.actionLoop(t.Context())
		at.wantWarnings(0)
	})
}

func TestActions_Prepare(t *testing.T) {
	at := newActionTest(t, "actions/checkout@v5")
	outside := t.TempDir()
	ours := fileOf("actions/checkout", commit1)
	writeFile(t, filepath.Join(outside, ours), "kept")
	keep := []string{fileOf("a/dir", commit1), fileOf("a/link", commit1), "actions_checkout_v5.tar.gz", "linked", "notes.txt"}
	if err := errors.Join(
		os.Mkdir(filepath.Join(at.dir, keep[0]), 0o700),
		os.Symlink(filepath.Join(outside, ours), filepath.Join(at.dir, keep[1])),
		os.Symlink(outside, filepath.Join(at.dir, "linked")),
	); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{ours, ours + ".123.part", keep[2], keep[4]} {
		writeFile(t, filepath.Join(at.dir, name), "x")
	}
	at.m.prepareActions()
	at.wantFiles(keep...)
	at.wantWarnings(0)
	if !exists(t, filepath.Join(outside, ours)) {
		t.Error("Expected the file behind the link to stay")
	}

	for name, change := range map[string]func(dir string) error{
		"no data directory": func(dir string) error { return os.RemoveAll(filepath.Dir(dir)) },
		"file":              func(dir string) error { return errors.Join(os.Remove(dir), os.WriteFile(dir, nil, 0o600)) },
		"link":              func(dir string) error { return errors.Join(os.Remove(dir), os.Symlink(outside, dir)) },
		"not writable":      func(dir string) error { return os.Chmod(dir, 0o500) },
	} {
		t.Run(name, func(t *testing.T) {
			if name == "not writable" && os.Getuid() == 0 {
				t.Skip("root can write everywhere")
			}
			at := newActionTest(t, "actions/checkout@v5")
			if err := change(at.dir); err != nil {
				t.Fatal(err)
			}
			at.m.prepareActions()
			at.m.prepareActions()
			at.wantWarnings(1, "Cannot keep the actions")
			if at.m.actions != nil || !exists(t, filepath.Join(outside, ours)) {
				t.Error("Expected no actions, and nothing to change behind the link")
			}
			at.b.onHost = true
			id := at.start()
			at.m.wg.Wait()
			at.want(id, StateIdle, true)
		})
	}
}

// copyBackend runs copyActionsScript for a directory that stands in for an instance.
type copyBackend struct {
	types.Backend
	dir string
}

func (copyBackend) OnThisHost(context.Context) bool { return true }

func (b copyBackend) Exec(ctx context.Context, _ string, cmd []string, stdin io.Reader) (*types.ExecResult, error) {
	c := exec.CommandContext(ctx, "bash", "-c", "umask 077\n"+strings.ReplaceAll(cmd[2], actionsPath, b.dir))
	var errOut bytes.Buffer
	c.Stdin, c.Stderr = stdin, &errOut
	err := c.Run()
	return &types.ExecResult{ExitCode: c.ProcessState.ExitCode(), Stderr: errOut.String()}, err
}

func (at *actionTest) copy(b types.Backend) bool {
	return at.m.copyActions(at.Context(), b, "i", "r", at.m.poolMgr.Get("test-pool").Config)
}

func TestCopyActions(t *testing.T) {
	at := newActionTest(t, "actions/checkout@v5", "actions/checkout@"+commit3, "a/b@main")
	dir := filepath.Join(t.TempDir(), "opt", "arvm", "actions")
	b := copyBackend{dir: dir}
	if at.copy(b) || exists(t, dir) {
		t.Error("Expected no copy without files")
	}
	at.m.updateActions(t.Context())
	for range 2 { // Also in place of what is there
		if !at.copy(b) {
			t.Fatalf("Expected a copy, got:\n%s", at.h.logs.String())
		}
	}
	for path, mode := range map[string]os.FileMode{"..": 0o755, "": 0o755, "a_b": 0o755, "actions_checkout": 0o755} {
		if info, err := os.Stat(filepath.Join(dir, path)); err != nil || info.Mode().Perm() != mode {
			t.Errorf("Expected %q with the mode %o, got %v, %v", path, mode, info, err)
		}
	}
	paths := map[string]string{"a_b/" + commit2: fileOf("a/b", commit2), "actions_checkout/" + commit1: fileOf("actions/checkout", commit1), "actions_checkout/" + commit3: fileOf("actions/checkout", commit3)}
	for path, file := range paths {
		got, err := os.ReadFile(filepath.Join(dir, path+".tar.gz"))
		want, wantErr := os.ReadFile(filepath.Join(at.dir, file))
		if err != nil || wantErr != nil || !bytes.Equal(got, want) {
			t.Errorf("Expected the file %s, got %v, %v", path, err, wantErr)
		}
		if info, err := os.Stat(filepath.Join(dir, path+".tar.gz")); err != nil || info.Mode().Perm() != 0o644 {
			t.Errorf("Expected a file that all can read, got %v, %v", info, err)
		}
	}
	if exists(t, dir+".part") {
		t.Error("Expected no temporary directory")
	}

	// A file that changed is left out, and downloaded again, but not at once
	name := fileOf("a/b", commit2)
	writeFile(t, filepath.Join(at.dir, name), "changed")
	first, second := at.copy(b), at.copy(b)
	if !first || !second || exists(t, filepath.Join(dir, "a_b")) || !exists(t, filepath.Join(dir, "actions_checkout")) {
		t.Error("Expected a copy without the changed file")
	}
	at.wantWarnings(1, name, "not as it was downloaded")
	requests := at.h.count()
	at.m.updateActions(t.Context())
	if at.h.count() != requests {
		t.Errorf("Expected no download yet, got %v", at.h.requests[requests:])
	}
	at.m.now = func() time.Time { return time.Now().Add(downloadRetry) }
	at.m.updateActions(t.Context())
	if !at.copy(b) || !exists(t, filepath.Join(dir, "a_b", commit2+".tar.gz")) {
		t.Error("Expected the file again")
	}
	at.wantWarnings(1)
}

// What arrived of a copy that failed or was stopped takes no space in the instance.
func TestCopyActions_Deletes(t *testing.T) {
	for name, end := range map[string]string{"fails": "exit 2", "stopped": "kill -TERM $PPID"} {
		t.Run(name, func(t *testing.T) {
			at := newActionTest(t, "actions/checkout@v5")
			at.m.updateActions(t.Context())
			bin, dir := t.TempDir(), filepath.Join(t.TempDir(), "actions")
			ran := filepath.Join(bin, "ran")
			script := "#!/bin/bash\necho x > " + dir + ".part/file && echo x > " + ran + "\n" + end + "\n"
			if err := os.WriteFile(filepath.Join(bin, "tar"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			if at.copy(copyBackend{dir: dir}) {
				t.Error("Expected no copy")
			}
			if !exists(t, ran) || exists(t, dir+".part") || exists(t, dir) {
				t.Error("Expected tar to run, and none of its files to stay")
			}
			at.wantWarnings(1, "Failed to copy the actions")
		})
	}
}

// A file that changes while it is sent must not become a part of a copy.
func TestWriteActions_Changed(t *testing.T) {
	at := newActionTest(t, "actions/checkout@v5")
	at.m.updateActions(t.Context())
	files := at.m.openActions()
	if len(files) != 1 {
		t.Fatalf("Expected a file, got %v", files)
	}
	defer func() { _ = files[0].file.Close() }()
	path := filepath.Join(at.dir, files[0].name)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[5]++
	writeFile(t, path, string(data))
	if err := writeActions(io.Discard, files); !errors.Is(err, errChanged) {
		t.Errorf("Expected an error, got %v", err)
	}
}

// changingBackend changes a file while an instance reads it, and its script notices nothing.
type changingBackend struct {
	types.Backend
	change func()
}

func (changingBackend) OnThisHost(context.Context) bool { return true }

func (b changingBackend) Exec(_ context.Context, _ string, _ []string, stdin io.Reader) (*types.ExecResult, error) {
	b.change()
	_, _ = io.Copy(io.Discard, stdin)
	return &types.ExecResult{}, nil
}

func TestCopyActions_ChangedWhileSent(t *testing.T) {
	at := newActionTest(t, "actions/checkout@v5")
	at.m.updateActions(t.Context())
	if !at.copy(changingBackend{change: func() {}}) {
		t.Error("Expected a copy")
	}
	path := filepath.Join(at.dir, fileOf("actions/checkout", commit1))
	if at.copy(changingBackend{change: func() { writeFile(t, path, strings.Repeat("x", 1000)) }}) {
		t.Error("Expected no copy")
	}
	at.wantWarnings(1, "Failed to copy the actions")
}

func TestCopyActions_Provisioning(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(at *actionTest, p *config.PoolConfig)
		copies int
		args   []string // Of the start script
	}{
		{"copied", nil, 1, []string{"start", "", "", actionsPath}},
		{"user", func(_ *actionTest, p *config.PoolConfig) { p.Instance.User = "ci" }, 1, []string{"start", "", "ci", actionsPath}},
		{"root", func(_ *actionTest, p *config.PoolConfig) { p.Instance.User = config.RootUser }, 1, []string{"start", "", "", actionsPath}},
		{"remote", func(at *actionTest, _ *config.PoolConfig) { at.b.onHost = false }, 0, nil},
		{"off", func(at *actionTest, _ *config.PoolConfig) { at.m.actions = nil }, 0, nil},
		{"own variable", func(_ *actionTest, p *config.PoolConfig) { p.Instance.Env = map[string]string{actionsVariable: "/x"} }, 0, nil},
		{"fails", func(at *actionTest, _ *config.PoolConfig) {
			at.b.results = map[string]*types.ExecResult{copyActionsScript: {ExitCode: 2, Stderr: "no space"}}
		}, 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := newActionTest(t, "actions/checkout@v5")
			at.m.updateActions(t.Context())
			at.b.onHost = true
			p := at.m.poolMgr.Get("test-pool").Config
			if tc.change != nil {
				tc.change(at, &p)
			}
			at.m.poolMgr = pool.NewManager([]config.PoolConfig{p}, at.s, at.m.log)
			id := at.start()
			at.m.wg.Wait()
			at.want(id, StateIdle, true)
			var order []string
			copies := 0
			for _, e := range at.b.execs {
				switch e.cmd[2] {
				case copyActionsScript:
					copies++
					order = append(order, "copy")
				case startScript:
					order = append(order, "start")
					want := tc.args
					if want == nil {
						want = []string{"start", "", p.Instance.User, ""}
					}
					want = append(want, jobusage.Kind(at.b.asBackend().Type()))
					if !slices.Equal(e.cmd[3:], want) || !strings.HasPrefix(e.stdin, "secret\n") {
						t.Errorf("Expected the arguments %q, got %q", want, e.cmd[3:])
					}
				}
			}
			if copies != tc.copies || order[len(order)-1] != "start" {
				t.Errorf("Expected %d copies before the start, got %v", tc.copies, order)
			}
			if failed := strings.Contains(at.h.logs.String(), "no space"); failed != (tc.name == "fails") {
				t.Errorf("Unexpected log:\n%s", at.h.logs.String())
			}
		})
	}
}

// Copying that never ends must not keep a runner from starting.
func TestCopyActions_Limit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		at := newActionTest(t, "actions/checkout@v5")
		at.m.updateActions(t.Context())
		at.b.onHost = true
		at.b.onExec = func(ctx context.Context, script string) error {
			if script == copyActionsScript {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}
		start := time.Now()
		id := at.start()
		at.m.wg.Wait()
		at.want(id, StateIdle, true)
		if took := time.Since(start); took < actionCopyLimit || took > actionCopyLimit+time.Second {
			t.Errorf("Expected the copy to end after its limit, took %s", took)
		}
		at.wantWarnings(1, "Failed to copy the actions")
	})
}

func TestStartScript_CachedActions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, st *startTest)
		want    string
	}{
		{"copied", func(_ *testing.T, st *startTest) {}, actionsPath},
		{"not copied", func(_ *testing.T, st *startTest) { st.args = nil }, "none"},
		{"image", func(_ *testing.T, st *startTest) { st.env = append(st.env, actionsVariable+"=/x") }, "/x"},
		{"turned off by the image", func(_ *testing.T, st *startTest) { st.env = append(st.env, actionsVariable+"=") }, ""},
		{"/etc/environment", func(t *testing.T, st *startTest) {
			writeFile(t, filepath.Join(st.dir, "environment"), actionsVariable+"=/x\n")
		}, "/x"},
		{"pool", func(_ *testing.T, st *startTest) { st.variables = actionsVariable + "=/x\n" }, "/x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newStartTest(t, config.ProviderGitHub)
			st.args = []string{"start", "", "", actionsPath}
			tc.prepare(t, st)
			vars, _ := st.run(t)
			got, ok := vars[actionsVariable]
			if !ok {
				got = "none"
			}
			if got != tc.want {
				t.Errorf("Expected %q, got %q", tc.want, got)
			}
			if vars["RUNNER_TOOL_CACHE"] == "" {
				t.Error("Expected the tool cache to stay")
			}
		})
	}
}

// Each clone gets the files, and the base has none.
func TestCopyActions_Cloning(t *testing.T) {
	at, bt := newActionTest(t, "actions/checkout@v5"), newBaseTest(t, baseOptions{})
	at.m.updateActions(t.Context())
	bt.m.actions, bt.b.onHost = at.m.actions, true
	var copied, started []string
	bt.b.onExec = func(id string, cmd []string, stdin io.Reader) *types.ExecResult {
		switch cmd[2] {
		case copyActionsScript:
			data, err := io.ReadAll(stdin)
			if err != nil || !bytes.Contains(data, []byte("actions_checkout/"+commit1+".tar.gz")) {
				t.Errorf("Expected the file, got %d bytes, %v", len(data), err)
			}
			copied = append(copied, id)
		case startScript:
			started = append(started, id+" "+cmd[6])
		}
		return nil
	}
	first, second := bt.run("p1"), bt.run("p1")
	bt.wantState(first.ID, StateIdle, "")
	bt.wantState(second.ID, StateIdle, "")
	bt.wantCount("seal", 1)
	if !slices.Equal(copied, []string{first.Name, second.Name}) || !slices.Equal(started, []string{first.Name + " " + actionsPath, second.Name + " " + actionsPath}) {
		t.Errorf("Expected a copy for each clone, got %v and %v", copied, started)
	}
}

func TestActions_Gitea(t *testing.T) {
	at := newActionTest(t, "actions/checkout@v5")
	at.m.updateActions(t.Context())
	at.b.onHost = true
	p := at.m.poolMgr.Get("test-pool").Config
	p.Provider = config.ProviderGitea
	if at.m.copyActions(t.Context(), at.b.asBackend(), "i", "r", p) || len(at.b.execs) != 0 {
		t.Error("Expected no copy for Gitea")
	}
	for _, tc := range []struct {
		provider       string
		unavailable    bool
		local, unknown bool
	}{
		{config.ProviderGitHub, false, true, false}, {config.ProviderGitHub, true, false, true}, {config.ProviderGitea, false, false, false},
	} {
		p.Provider = tc.provider
		at.m.poolMgr = pool.NewManager([]config.PoolConfig{p}, at.s, at.m.log)
		at.b.unavailable.Store(tc.unavailable)
		if local, unknown := at.m.hasLocalActions(t.Context()); local != tc.local || unknown != tc.unknown {
			t.Errorf("Expected %+v, got %v and %v", tc, local, unknown)
		}
	}
}

// Start deletes the old files and downloads the actions, without waiting for that.
func TestActions_Start(t *testing.T) {
	at := newActionTest(t)
	dataDir := filepath.Dir(at.dir)
	old := fileOf("actions/checkout", commit2)
	if err := os.Mkdir(at.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(at.dir, old), "old")
	at.b.onHost = true
	at.m = NewManager(at.s, at.b, Providers{GitHub: at.gh}, at.m.poolMgr, Options{
		DataDir: dataDir, CachedActions: []config.CachedAction{{Repository: "actions/checkout", Reference: "v5"}},
	}, at.m.log)
	release := make(chan struct{})
	at.h.answer = func(r *http.Request) (*http.Response, error) { <-release; return at.answer(r) }
	at.m.actions.client.Transport = at.h
	if err := at.m.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	at.wantFiles()
	close(release)
	waitFor(t, func() bool { return exists(t, filepath.Join(at.dir, fileOf("actions/checkout", commit1))) })
	at.m.Stop()
	at.wantWarnings(0)

	if m := NewManager(at.s, at.b, Providers{}, at.m.poolMgr, Options{DataDir: dataDir}, at.m.log); m.actions != nil {
		t.Error("Expected nothing to be kept without entries")
	}
}
