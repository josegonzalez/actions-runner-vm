package doctor

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGitHubApp_Key(t *testing.T) {
	other := "Run this as the user of the server"
	if name, _ := testUser(); name == serviceUser {
		other = "Let arvm read the file"
	}
	fixes := map[string]bool{}
	for _, tt := range []struct {
		name  string
		app   func(s *setup) string
		parts []string
	}{
		{"missing", func(s *setup) string { return "  private_key_path: /missing.pem\n" }, []string{"the file of github.private_key_path does not exist: /missing.pem"}},
		{"credential", func(s *setup) string {
			return "  private_key_path: /run/credentials/arvm.service/missing.pem\n"
		}, []string{"does not exist: /run/credentials/arvm.service/missing.pem", "systemd.md#run-a-command-that-needs-the-key"}},
		{"not readable", func(s *setup) string {
			notRoot(t)
			s.chmod(s.key, 0)
			return s.app
		}, []string{"may not read the file of github.private_key_path", "chmod u+r"}},
		{"not a key", func(s *setup) string {
			return "  private_key_path: " + s.write(filepath.Join(s.home, "hello.pem"), "hello", 0o600) + "\n"
		}, []string{"hello.pem is not a private key"}},
		{"text that is not a key", func(s *setup) string { return "  private_key: hello\n" }, []string{"github.private_key is not"}},
		{"key as the path", func(s *setup) string {
			return "  private_key_path: |\n    " + strings.ReplaceAll(strings.TrimSpace(testKey()), "\n", "\n    ") + "\n"
		}, []string{"has a key instead of a path"}},
		{"link", func(s *setup) string {
			notRoot(t)
			s.chmod(s.key, 0)
			link := filepath.Join(s.home, "link.pem")
			if err := os.Symlink(s.key, link); err != nil {
				t.Fatal(err)
			}
			return "  private_key_path: " + link + "\n"
		}, []string{"may not read the file of github.private_key_path", other}},
	} {
		s := newSetup(t)
		s.app = tt.app(s)
		o := s.run()
		found := o.expect(Problem, "GitHub App", tt.parts...)
		if fixes[found.fix] {
			t.Errorf("Expected another fix for %s, got %s", tt.name, found.fix)
		}
		fixes[found.fix] = true
		if got := s.github.requests(); len(got) != 0 {
			t.Errorf("Expected no request for %s, got %v", tt.name, got)
		}
		o.expect(OK, "backend local")
	}
}

func TestGitHubApp_Installation(t *testing.T) {
	fixes := map[string]bool{}
	for _, tt := range []struct {
		name  string
		got   answer
		want  Status
		parts []string
	}{
		{"wrong key", answer{status: 401, body: `{"message":"A JSON web token could not be decoded"}`}, Problem, []string{"app 5", "could not be decoded"}},
		{"wrong clock", answer{status: 401, body: `{}`, header: map[string]string{
			"Date": time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)}}, Problem, []string{"Set the clock"}},
		{"missing", answer{status: 404, body: `{}`}, Problem, []string{"app 5 has no installation 1"}},
		{"suspended", answer{body: `{"id":1,"account":{"login":"my-org"},"suspended_at":"2026-12-01T00:00:00Z"}`}, Problem, []string{"suspended"}},
		{"other account", answer{body: installationOn("other", "")}, Problem, []string{"belongs to other", "my-org"}},
		{"user", answer{body: `{"id":1,"account":{"login":"my-org","type":"User"}}`}, Problem, []string{"is a user"}},
		{"server error", answer{status: 500, body: `{}`}, Problem, []string{"status 500", "Try again later"}},
		{"rate limit", answer{status: 403, body: `{}`, header: map[string]string{"X-RateLimit-Remaining": "0"}}, Problem, []string{"limits the rate"}},
		{"website", answer{body: `<html>`}, Problem, []string{"github.api_url"}},
		{"other case", answer{body: installationOn("My-Org", `"organization_self_hosted_runners":"write"`)}, OK, []string{"My-Org"}},
	} {
		s := newSetup(t)
		s.organization()
		s.github.answers[installationPath] = tt.got
		o := s.run()
		found := o.expect(tt.want, "GitHub App", tt.parts...)
		if fixes[found.fix] {
			t.Errorf("Expected another fix for %s, got %s", tt.name, found.fix)
		}
		fixes[found.fix] = true
		if tt.want == OK {
			o.only()
		} else if o.problems != 1 {
			t.Errorf("Expected one problem for %s, got:\n%s", tt.name, o.text)
		}
	}
}

func TestGitHubApp_ScopeName(t *testing.T) {
	for _, scope := range []string{
		"{type: repository, name: me}", "{type: repository, name: me/app/x}", "{type: repository, name: me/}", "{type: organization, name: me/app}",
	} {
		s := newSetup(t)
		s.scope = scope
		s.run().expect(Problem, "GitHub App", "github.scope.name", "owner/repo")
		if got := s.github.requests(); len(got) != 0 {
			t.Errorf("Expected no request, got %v", got)
		}
	}
}

func TestGitHubApp_NotReachable(t *testing.T) {
	s := newSetup(t)
	s.github.Close()
	s.run().expect(Problem, "GitHub App", "connection refused", "Check the network")
}

func TestPermissions(t *testing.T) {
	for _, tt := range []struct {
		org         bool
		permissions string
		want        Status
		parts       []string
	}{
		{false, `"administration":"read"`, Problem, []string{"repository administration: read, needs write", "me then has to accept"}},
		{false, `"organization_self_hosted_runners":"write"`, Problem, []string{"no access, needs write"}},
		{false, `"administration":"write"`, OK, nil},
		{true, `"organization_self_hosted_runners":"write"`, OK, nil},
		{true, `"administration":"write"`, Problem, []string{"organization self-hosted runners: no access", "my-org then has to accept"}},
	} {
		s := newSetup(t)
		account := "me"
		if tt.org {
			s.organization()
			account = "my-org"
		}
		s.github.answers[installationPath] = answer{body: installationOn(account, tt.permissions)}
		o := s.run()
		o.expect(tt.want, "permissions", tt.parts...)
		o.expect(OK, "runner version")
		if tt.want == Problem {
			o.expect(Skipped, "scale sets", `"permissions"`)
		}
	}
}

func TestRepository(t *testing.T) {
	s := newSetup(t)
	s.github.answers[repoPath] = answer{body: `{"visibility":"public"}`}
	delete(s.github.answers, repoPath+"/installation")
	o := s.run()
	o.expect(Problem, "repository", "not installed on me/app")
	o.expect(Skipped, "scale sets", `"repository"`)

	s = newSetup(t)
	s.github.answers[repoPath+"/installation"] = answer{body: `{"id":2,"account":{"login":"me"}}`}
	s.run().expect(Problem, "repository", "is 2, not 1", "Set github.installation_id to 2")
}

func TestPublicRepositories(t *testing.T) {
	policy := func(name string) answer { return answer{body: fmt.Sprintf(`{"approval_policy":%q}`, name)} }
	for _, tt := range []struct {
		repo, policy answer
		want         Status
		parts        []string
	}{
		{answer{body: `{"visibility":"public"}`}, policy("first_time_contributors_new_to_github"), Warning, []string{"first_time_contributors_new_to_github", "Require approval for all external contributors"}},
		{answer{body: `{"visibility":"public"}`}, policy("first_time_contributors"), Warning, []string{": first_time_contributors"}},
		{answer{body: `{"visibility":"public"}`}, policy("all_external_contributors"), Warning, []string{"All outside contributors need an approval"}},
		{answer{body: `{"visibility":"public"}`}, answer{status: 404, body: `{}`}, Skipped, []string{"is public"}},
		{answer{body: `{"visibility":"public"}`}, answer{status: 403, body: `{}`}, Skipped, []string{"is public"}},
		{answer{body: `{"private":false}`}, policy("first_time_contributors"), Warning, nil},
		{answer{body: `{"visibility":"private"}`}, policy("first_time_contributors"), OK, nil},
		{answer{body: `{"visibility":"internal"}`}, policy("first_time_contributors"), OK, nil},
		{answer{status: 500, body: `{}`}, policy("first_time_contributors"), Problem, []string{"status 500"}},
	} {
		s := newSetup(t)
		s.github.answers[repoPath], s.github.answers[policyPath] = tt.repo, tt.policy
		o := s.run()
		o.expect(tt.want, "public repositories", tt.parts...)
		o.only("public repositories")
	}
}

func TestPublicRepositories_Organization(t *testing.T) {
	for _, tt := range []struct {
		got  answer
		want Status
	}{
		{answer{body: `{"runner_groups":[{"id":1,"default":true,"allows_public_repositories":true}]}`}, Warning},
		{answer{status: 404, body: `{}`}, Skipped},
		{answer{status: 403, body: `{}`}, Skipped},
		{answer{body: `{"runner_groups":[]}`}, Problem},
	} {
		s := newSetup(t)
		s.organization()
		s.github.answers[groupsPath] = tt.got
		o := s.run()
		o.expect(tt.want, "public repositories", "default runner group")
		o.only("public repositories")
	}
}

func TestPublicRepositories_NextPage(t *testing.T) {
	s := newSetup(t)
	s.organization()
	s.github.answers[groupsPath] = answer{
		body:   `{"runner_groups":[{"id":7,"default":false,"allows_public_repositories":false}]}`,
		header: map[string]string{"Link": "<" + s.github.URL + groupsPath + `?page=2>; rel="next"`},
	}
	s.github.answers[groupsPath+"?page=2"] = answer{body: `{"runner_groups":[{"id":1,"default":true,"allows_public_repositories":true}]}`}
	s.run().expect(Warning, "public repositories", "the default runner group allows public repositories")
}

func TestRunnerVersion(t *testing.T) {
	in := func(days int) answer {
		return answer{body: fmt.Sprintf(`{"registration_deprecates_at":%q}`, time.Now().AddDate(0, 0, days).UTC().Format(time.RFC3339))}
	}
	for _, tt := range []struct {
		got   answer
		want  Status
		parts []string
	}{
		{in(-1), Problem, []string{"no longer accepts", "Update arvm"}},
		{in(13), Warning, []string{"stops accepting"}},
		{in(15), OK, []string{"accepts until"}},
		{answer{body: `{}`}, OK, nil},
		{answer{status: 404, body: `{}`}, Skipped, nil},
		{answer{status: 403, body: `{}`}, Skipped, nil},
	} {
		s := newSetup(t)
		s.github.answers[repoDates] = tt.got
		o := s.run()
		o.expect(tt.want, "runner version", tt.parts...)
		o.only("runner version")
	}

	s := newSetup(t)
	s.global = "global: {runner_version: 1.2.3}\n"
	s.github.answers[repoPath+"/actions/runners/deprecations/1.2.3"] = in(-1)
	s.run().expect(Problem, "runner version", "1.2.3", "global.runner_version")
}

func TestScaleSets(t *testing.T) {
	const none = `"statistics":{"totalRegisteredRunners":0}`
	s := newSetup(t)
	// The first name belongs to the labels of the only pool
	sum := sha256.Sum256([]byte("linux"))
	used := "arvm-" + hex.EncodeToString(sum[:])[:12]
	s.github.answers[scaleSetsPath] = answer{body: fmt.Sprintf(
		`{"count":3,"value":[{"id":1,"name":%q,%s},{"id":2,"name":"arvm-000000000000","labels":[{"name":"old"}],%s},{"id":3,"name":"other-1",%s}]}`,
		used, none, none, none)}
	o := s.run()
	o.expect(Warning, "scale sets", "arvm-000000000000 with the labels old: No pool uses this scale set.",
		"delete it with: /opt/arvm scale-set prune --config "+s.config)
	o.only("scale sets")

	s.github.answers[scaleSetsPath] = answer{body: `{"count":2,"value":[` +
		`{"id":2,"name":"arvm-000000000000","statistics":{"totalRegisteredRunners":1}},{"id":3,"name":"arvm-111111111111",` + none + `}]}`}
	o = s.run()
	found := o.find("scale sets")
	if len(found) != 2 || !strings.Contains(found[0].fix, "it has registered runners now") || strings.Contains(found[1].fix, "now") {
		t.Errorf("Expected a warning for each scale set, got:\n%s", o.text)
	}

	s.github.answers[scaleSetsPath] = answer{status: 403, body: `{"message":"no"}`}
	s.run().expect(Problem, "scale sets", "cannot use scale sets")
}

// Requests have tokens, so none may go to another server. A renamed repository is a
// redirect on the same one.
func TestGitHub_Redirects(t *testing.T) {
	other := newGitHub(t)
	s := newSetup(t)
	s.github.answers[installationPath] = answer{status: 302, header: map[string]string{"Location": other.URL + installationPath}}
	s.run().expect(Problem, "GitHub App", "refused a redirect to another server")
	if got := other.requests(); len(got) != 0 {
		t.Errorf("Expected no request to another server, got %v", got)
	}

	s = newSetup(t)
	s.github.answers["/api/v3/moved"] = s.github.answers[repoPath+"/installation"]
	s.github.answers[repoPath+"/installation"] = answer{status: 301, header: map[string]string{"Location": "/api/v3/moved"}}
	s.run().only()
}

// Neither a broken answer nor the query or password of an address is printed.
func TestGitHub_ErrorsWithoutDetails(t *testing.T) {
	for _, tt := range []struct {
		name, path, check string
		answer            answer
	}{
		{"installation", installationPath, "GitHub App", answer{body: `{"id": "hunter2"}`}},
		{"installation header", installationPath, "GitHub App", answer{status: 302, header: map[string]string{"Location": "http://bob:hunter2@127.0.0.1:1/x?key=hunter2"}}},
		{"installation error", installationPath, "GitHub App", answer{status: 500, body: `{"message":"see https://bob:hunter2@example.com/x?key=hunter2"}`}},
		{"installation time", installationPath, "GitHub App", answer{body: `{"id": 1, "created_at": "hunter2"}`}},
		{"repository", repoPath, "public repositories", answer{body: `{"id": "hunter2", "created_at": "hunter2"}`}},
		{"repository time", repoPath, "public repositories", answer{body: `{"created_at": "hunter2"}`}},
		{"repository installation", repoPath + "/installation", "repository", answer{body: `{"id": 1, "created_at": "hunter2"}`}},
		{"repository error", repoPath + "/installation", "repository", answer{status: 500, body: `{"message":"see https://bob:hunter2@example.com/x?key=hunter2"}`}},
		{"scale sets", scaleSetsPath, "scale sets", answer{body: `{"count": hunter2`}},
		{"versions", repoDates, "runner version", answer{body: `{"message": hunter2`}},
	} {
		s := newSetup(t)
		s.github.answers[tt.path] = tt.answer
		o := s.run()
		if found := o.find(tt.check); len(found) != 1 || found[0].status == "ok" {
			t.Errorf("Expected %s to fail for %s, got:\n%s", tt.check, tt.name, o.text)
		}
		if strings.Contains(o.text, "hunter2") {
			t.Errorf("Expected no detail of the answer for %s, got:\n%s", tt.name, o.text)
		}
	}
}
