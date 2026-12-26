package doctor

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/hide"
	runnerversion "github.com/josegonzalez/actions-runner-vm/internal/runner/version"
)

const (
	installationToken = "ghs_1_" + "aTestTokenOfTheInstallation"
	registrationToken = "AREGISTRATIONTOKENFORTESTS29"
)

var (
	adminToken = "eyJhbGciOiJub25lIn0." +
		base64.RawURLEncoding.EncodeToString([]byte(`{"exp":4102444800}`)) + ".c2lnbmF0dXJl"

	testKey = sync.OnceValue(func() string {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	})
)

type answer struct {
	status int
	body   string
	header map[string]string
}

// fakeGitHub answers GET requests, and those for tokens. Any other request fails
// the test.
type fakeGitHub struct {
	*httptest.Server
	mu      sync.Mutex
	answers map[string]answer
	all     *answer // For every request, if it is set
	got     []string
}

const (
	installationPath = "/api/v3/app/installations/1"
	repoPath         = "/api/v3/repos/me/app"
	orgPath          = "/api/v3/orgs/my-org"
	policyPath       = repoPath + "/actions/permissions/fork-pr-contributor-approval"
	groupsPath       = orgPath + "/actions/runner-groups"
	scaleSetsPath    = "/tenant/_apis/runtime/runnerscalesets"
)

var (
	repoDates = repoPath + "/actions/runners/deprecations/" + runnerversion.Default
	orgDates  = orgPath + "/actions/runners/deprecations/" + runnerversion.Default
)

func installationOn(account, permissions string) string {
	return fmt.Sprintf(`{"id":1,"account":{"login":%q,"type":"Organization"},"permissions":{%s}}`, account, permissions)
}

func newGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{answers: map[string]answer{
		installationPath:           {body: installationOn("me", `"administration":"write"`)},
		repoPath + "/installation": {body: installationOn("me", `"administration":"write"`)},
		repoPath:                   {body: `{"visibility":"private","private":true}`},
		policyPath:                 {body: `{"approval_policy":"first_time_contributors"}`},
		groupsPath:                 {body: `{"total_count":2,"runner_groups":[{"id":7,"default":false,"allows_public_repositories":true},{"id":3,"default":true,"allows_public_repositories":false}]}`},
		repoDates:                  {body: `{}`},
		orgDates:                   {body: `{}`},
		scaleSetsPath:              {body: `{"count":0,"value":[]}`},
	}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.got = append(f.got, r.Method+" "+r.URL.Path)
		a, found := f.answers[r.URL.Path]
		if page := r.URL.Query().Get("page"); page != "" {
			a, found = f.answers[r.URL.Path+"?page="+page]
		}
		switch {
		case f.all != nil:
			a = *f.all
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/access_tokens"):
			a = answer{status: 201, body: fmt.Sprintf(`{"token":%q,"expires_at":"2100-01-01T00:00:00Z"}`, installationToken)}
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/actions/runners/registration-token"):
			a = answer{status: 201, body: fmt.Sprintf(`{"token":%q,"expires_at":"2100-01-01T00:00:00Z"}`, registrationToken)}
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/actions/runner-registration":
			a = answer{body: fmt.Sprintf(`{"url":"http://%s/tenant/","token":%q}`, r.Host, adminToken)}
		case r.Method != http.MethodGet:
			t.Errorf("Expected no request that changes something, got %s %s", r.Method, r.URL.Path)
			a = answer{status: 500}
		case !found:
			a = answer{status: 404, body: `{"message":"Not Found"}`}
		}
		w.Header().Set("Content-Type", "application/json")
		for name, value := range a.header {
			w.Header().Set(name, value)
		}
		if a.status != 0 {
			w.WriteHeader(a.status)
		}
		_, _ = w.Write([]byte(a.body))
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeGitHub) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.got)
}

// setup is an arvm server whose checks are all ok, until a test changes it.
type setup struct {
	t      *testing.T
	home   string
	bin    string // The only directory in PATH
	key    string
	github *fakeGitHub
	opts   Options

	// Parts of the configuration
	scope, global, app, backends, pools, rest string
	config                                    string // Path of the file
}

const dockerBackend = "  - {name: local, type: docker}\n"

func newSetup(t *testing.T) *setup {
	t.Helper()
	s := &setup{
		t: t, home: t.TempDir(), bin: t.TempDir(), github: newGitHub(t),
		scope: "{type: repository, name: me/app}", backends: dockerBackend,
		pools: "  - {name: p1, backend: local, labels: [linux], instance: {image: x}}\n",
		rest:  "api: {listen: '127.0.0.1:0'}\n",
	}
	t.Setenv("HOME", s.home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("PATH", s.bin)
	s.key = s.write(filepath.Join(t.TempDir(), "key.pem"), testKey(), 0o600)
	s.app = "  private_key_path: " + s.key + "\n"
	s.config = filepath.Join(s.home, ".config", "arvm", "config.yaml")
	s.tool("docker", `echo '{"sysbox-runc":{}}'`)
	s.opts = Options{
		GOOS: "linux", Program: "/opt/arvm",
		Free: func(string) (uint64, error) { return 212e9, nil },
		Printable: func(text string) string {
			clean := []rune(strings.Map(func(r rune) rune {
				if !unicode.IsPrint(r) {
					return '?'
				}
				return r
			}, text))
			return string(clean[:min(len(clean), 500)])
		},
	}
	if os.Geteuid() == 0 {
		// Root does not open a database below a directory such as /tmp
		s.opts.Euid = func() int { return 1 }
	}
	return s
}

func (s *setup) write(path, text string, mode fs.FileMode) string {
	s.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		s.t.Fatal(err)
	}
	s.chmod(path, mode)
	return path
}

// chmod changes a mode until the test ends.
func (s *setup) chmod(path string, mode fs.FileMode) {
	s.t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { _ = os.Chmod(path, 0o700) })
}

// tool adds a program to PATH that runs a shell script.
func (s *setup) tool(name, script string) {
	s.t.Helper()
	s.write(filepath.Join(s.bin, name), "#!/bin/sh\n"+script+"\n", 0o700)
}

func (s *setup) organization() {
	s.scope = "{type: organization, name: my-org}"
	s.github.answers[installationPath] = answer{body: installationOn("my-org", `"organization_self_hosted_runners":"write"`)}
}

type line struct{ status, name, text, fix string }

type output struct {
	t        *testing.T
	text     string
	problems int
	lines    []line
	counts   string
}

// run writes the configuration and runs all checks.
func (s *setup) run() *output {
	s.t.Helper()
	s.configure()
	return s.check()
}

func (s *setup) configure() {
	s.t.Helper()
	s.write(s.config, fmt.Sprintf("%sgithub:\n  app_id: 5\n  installation_id: 1\n  api_url: %s/api/v3\n  scope: %s\n%sbackends:\n%spools:\n%s%s",
		s.global, s.github.URL, s.scope, s.app, s.backends, s.pools, s.rest), 0o600)
}

func (s *setup) options(out io.Writer) Options {
	opts := s.opts
	opts.Out = out
	opts.Load = func() (*config.Config, string, error) {
		cfg, err := config.Load(s.config)
		return cfg, s.config, err
	}
	return opts
}

// check runs all checks with the files as they are.
func (s *setup) check() *output {
	s.t.Helper()
	var out bytes.Buffer
	problems, err := Run(s.t.Context(), s.options(&out))
	if err != nil {
		s.t.Fatal(err)
	}

	o := &output{t: s.t, text: out.String(), problems: problems}
	secrets := []string{installationToken, registrationToken, adminToken, "PRIVATE KEY"}
	for _, secret := range append(secrets, strings.Fields(testKey())[4:20]...) {
		if strings.Contains(o.text, secret) {
			s.t.Errorf("Expected the output to have no secret, got %s in:\n%s", secret, o.text)
		}
	}
	checks, counts, _ := strings.Cut(o.text, "\n\n")
	note, counts, _ := strings.Cut(strings.TrimSpace(counts), "\n")
	if note != privacy {
		s.t.Errorf("Expected a note about the contents, got %q", note)
	}
	o.counts = counts
	width := 0
	for text := range strings.Lines(checks + "\n") {
		text = strings.TrimSuffix(text, "\n")
		if fix, ok := strings.CutPrefix(text, "         Fix: "); ok {
			o.lines[len(o.lines)-1].fix = fix
			continue
		}
		if width == 0 {
			// The first text is the path of the configuration, or an error about it
			rest := strings.TrimPrefix(text[9:], "configuration")
			width = len("configuration") + len(rest) - len(strings.TrimLeft(rest, " "))
		}
		o.lines = append(o.lines, line{
			strings.TrimSpace(text[:9]), strings.TrimSpace(text[9 : 9+width]), text[9+width:], "",
		})
	}
	for _, l := range o.lines {
		if needsFix := l.status == "warning" || l.status == "problem"; needsFix != (l.fix != "") {
			s.t.Errorf("Expected a fix for problems and warnings only, got %+v", l)
		}
	}
	return o
}

func (o *output) find(name string) []line {
	return slices.DeleteFunc(slices.Clone(o.lines), func(l line) bool { return l.name != name })
}

// expect checks the only line with a name. Each part must be in its text or fix.
func (o *output) expect(status Status, name string, parts ...string) line {
	o.t.Helper()
	found := o.find(name)
	if len(found) != 1 || found[0].status != string(status) {
		o.t.Errorf("Expected one line %s %s, got:\n%s", status, name, o.text)
		return line{}
	}
	for _, part := range parts {
		if !strings.Contains(found[0].text+"\n"+found[0].fix, part) {
			o.t.Errorf("Expected %q in %+v", part, found[0])
		}
	}
	return found[0]
}

// only checks that all other lines are ok.
func (o *output) only(names ...string) {
	o.t.Helper()
	for _, l := range o.lines {
		if l.status != "ok" && !slices.Contains(names, l.name) {
			o.t.Errorf("Expected only %v not to be ok, got %+v", names, l)
		}
	}
}

func notRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root can access every file")
	}
}

// snapshot describes everything in a directory.
func snapshot(t *testing.T, dirs ...string) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := e.Info()
			if err != nil {
				return err
			}
			var data []byte
			if info.Mode().IsRegular() {
				if data, err = os.ReadFile(path); err != nil {
					return err
				}
			}
			files[path] = fmt.Sprintf("%s %d %s %x", info.Mode(), info.Size(), info.ModTime(), data)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return files
}

func expectSame(t *testing.T, before, after map[string]string) {
	t.Helper()
	if maps.Equal(before, after) {
		return
	}
	for path := range after {
		if before[path] != after[path] {
			t.Errorf("Expected nothing to change, but %s did", path)
		}
	}
	if len(before) != len(after) {
		t.Errorf("Expected %d files, got %d", len(before), len(after))
	}
}

func TestRun_AllOK(t *testing.T) {
	for _, org := range []bool{false, true} {
		s := newSetup(t)
		if org {
			s.organization()
		}
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		s.write(s.config, "", 0o600)
		s.run() // Writes the configuration
		before := snapshot(t, s.home, s.bin, tmp)
		o := s.check()
		expectSame(t, before, snapshot(t, s.home, s.bin, tmp))

		o.only()
		if o.problems != 0 || o.counts != "0 problems, 0 warnings" {
			t.Errorf("Expected no findings, got %d and %q", o.problems, o.counts)
		}
		var names []string
		for _, l := range o.lines {
			names = append(names, l.name)
		}
		want := []string{"configuration", "data directory", "database", "disk", "GitHub App", "permissions",
			"repository", "public repositories", "runner version", "backend local", "scale sets"}
		if org {
			want = slices.DeleteFunc(want, func(name string) bool { return name == "repository" })
		}
		if !slices.Equal(names, want) {
			t.Errorf("Expected the lines %v, got %v", want, names)
		}
		o.expect(OK, "configuration", s.config)
		o.expect(OK, "data directory", filepath.Join(s.home, ".local/share/arvm"))
		o.expect(OK, "disk", "212 GB free")
	}
}

func TestRun_Output(t *testing.T) {
	s := newSetup(t)
	s.opts.Free = func(string) (uint64, error) { return 9e9, nil }
	s.github.answers[installationPath] = answer{body: installationOn("me", `"administration":"read"`)}
	o := s.run()
	o.expect(OK, "configuration")
	o.expect(Warning, "disk", "9.0 GB")
	o.expect(Problem, "permissions", "read, needs write")
	o.expect(Skipped, "scale sets", `needs the check "permissions" above`)
	o.only("disk", "permissions", "scale sets")
	if o.problems != 1 || o.counts != "1 problem, 1 warning" {
		t.Errorf("Expected one problem and one warning, got %d and %q", o.problems, o.counts)
	}
}

func TestRun_GitHubRefusesEverything(t *testing.T) {
	s := newSetup(t)
	s.github.all = &answer{status: 401, body: `{"message":"Bad credentials"}`}
	o := s.run()
	o.expect(Problem, "GitHub App", "does not accept the private key for app 5", "Bad credentials", "github.app_id")
	for _, name := range []string{"permissions", "repository", "public repositories", "runner version", "scale sets"} {
		o.expect(Skipped, name, `"GitHub App"`)
	}
	o.expect(OK, "backend local")
}

func TestRun_TimeLimit(t *testing.T) {
	s := newSetup(t)
	s.backends = "  - {name: slow, type: docker}\n  - {name: open, type: incus-vm}\n  - {name: local, type: lxd}\n"
	s.tool("docker", "exec /bin/sleep 60")
	s.tool("incus", "/bin/sleep 3 &") // Keeps its output open
	s.tool("lxc", "echo 5.0")
	s.opts.BackendLimit = 2 * time.Second
	start := time.Now()
	o := s.run()
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("Expected the checks to end, took %s", took)
	}
	o.expect(Warning, "backend slow", "timed out after 2s", "docker info")
	o.expect(OK, "backend local")
	o.expect(OK, "scale sets")
}

func TestRun_NeverEndingAnswer(t *testing.T) {
	s := newSetup(t)
	block := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-block }))
	t.Cleanup(slow.Close)
	t.Cleanup(func() { close(block) })
	s.github.URL = slow.URL
	s.opts.Limit = time.Second
	o := s.run()
	o.expect(Problem, "GitHub App", "timed out after 1s")
	o.expect(OK, "backend local")
}

func TestTry_Panic(t *testing.T) {
	d := &doctor{Options: Options{Limit: time.Minute}}
	got := d.try(t.Context(), check{run: func(context.Context) []Result { panic("oops") }})
	if len(got) != 1 || got[0].Status != Problem || !strings.Contains(got[0].Text, "oops") {
		t.Errorf("Expected a problem, got %+v", got)
	}
}

func TestRun_NoSecretsOrControlCharacters(t *testing.T) {
	s := newSetup(t)
	keyLine := strings.Split(testKey(), "\n")[3]
	s.app = "  private_key: |\n    " + strings.ReplaceAll(strings.TrimSpace(testKey()), "\n", "\n    ") + "\n"
	s.backends = "  - {name: local, type: docker, remote: 'tcp://admin:hunter2@host:1'}\n"
	s.tool("docker", `printf '\033[31mred https://bob:hunter2@host/x?key=hunter2 `+keyLine+` \342\200\256\n' >&2; exit 1`)
	s.github.all = &answer{status: 401, body: fmt.Sprintf(`{"message":"no \u001b[31m %s %s %s Bearer %s"}`,
		installationToken, adminToken, keyLine, strings.Repeat("a", 40))}
	o := s.run()
	o.expect(Problem, "backend local", "red")
	o.expect(Problem, "GitHub App", hide.Hidden)
	for _, bad := range []string{"\x1b", "\u202e", "hunter2", strings.Repeat("a", 40), keyLine} {
		if strings.Contains(o.text, bad) {
			t.Errorf("Expected no %q in:\n%s", bad, o.text)
		}
	}
}

func TestClean(t *testing.T) {
	d := &doctor{Options: Options{Printable: func(s string) string { return s }}}
	for text, want := range map[string]string{
		"docker -H ssh://pi@pi1 info":                      "docker -H ssh://pi@pi1 info",
		"docker -H ssh://pi:secret@pi1 info":               "docker -H ssh://pi@pi1 info",
		"Get \"https://secret@example.com/x?a=b\": failed": "Get \"https://example.com/x\": failed",
		"2 problems:\na: wrong\nb: wrong\n":                "2 problems: a: wrong; b: wrong",
		"open -----BEGIN RSA PRIVATE KEY-----\nabc":        "open " + hide.Hidden,
		"/var/lib/arvm_production/state.db":                "/var/lib/arvm_production/state.db",
		"arvm_" + strings.Repeat("0a", 32):                 hide.Hidden,
	} {
		if got := d.clean(text); got != want {
			t.Errorf("Expected %q, got %q", want, got)
		}
	}
}

// A command that is cut off could do something else.
func TestClean_LongFix(t *testing.T) {
	d := &doctor{Options: Options{Printable: func(s string) string { return s[:min(len(s), 500)] }}}
	long := strings.Repeat("0123456789 ", 100) + "end"
	if got := d.whole(long); got != long {
		t.Errorf("Expected the whole text, got %s", got)
	}
	if got := d.clean(long); len(got) != 500 {
		t.Errorf("Expected a short text, got %d", len(got))
	}
}

func TestShell(t *testing.T) {
	d := &doctor{Options: Options{Printable: func(s string) string { return strings.ReplaceAll(s[:min(len(s), 500)], "\x1b", "?") }}}
	if got, want := d.shell("a", "b c", "it's", "", "x=y", "~", "#5"), `a 'b c' 'it'\''s' '' 'x=y' '~' '#5'`; got != want {
		t.Errorf("Expected %s, got %s", want, got)
	}
	// A command with a changed value would do something else
	for _, word := range []string{"a\x1bb", "a\nb", "a\tb", "a ", strings.Repeat("a", 501), "https://bob:hunter2@host", "ghp_0123456789abcdef"} {
		if got := d.shell("rm", word); got != "" {
			t.Errorf("Expected no command for %q, got %s", word, got)
		}
	}
}
