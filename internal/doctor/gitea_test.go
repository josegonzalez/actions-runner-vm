package doctor

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const giteaToken = "0123456789abcdef0123456789abcdef01234567"

// gitea adds a Gitea server that answers every request in the same way, and
// returns the requests that it got.
func (s *setup) gitea(status int, body, token string) *[]string {
	var got []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "token "+giteaToken {
			s.t.Errorf("Expected the token, got %q", r.Header.Get("Authorization"))
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	s.t.Cleanup(server.Close)
	s.rest += "gitea: {url: '" + server.URL + "', " + token + ", scope: {type: instance}}\n"
	return &got
}

func TestGitea(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		body   string
		want   Status
		parts  []string
	}{
		{"access", 200, `{"runners":[],"total_count":0}`, OK, []string{"list the runners of the instance"}},
		{"wrong token", 401, `{"message":"invalid token ` + giteaToken + `"}`, Problem, []string{"401", "whether the token is valid"}},
		{"another server", 200, `<a href="https://bob:hunter2@host/?x=hunter2">`, Problem, []string{"gitea.url"}},
		{"error with an address", 500, `{"message":"see https://bob:hunter2@host/?x=hunter2"}`, Problem, []string{"500"}},
	} {
		s := newSetup(t)
		got := s.gitea(tt.status, tt.body, "token: "+giteaToken)
		o := s.run()
		o.expect(tt.want, "Gitea", tt.parts...)
		o.only("Gitea")
		if want := []string{"GET /api/v1/admin/actions/runners"}; !slices.Equal(*got, want) {
			t.Errorf("Expected %v for %s, got %v", want, tt.name, *got)
		}
		if strings.Contains(o.text, giteaToken) || strings.Contains(o.text, "hunter2") {
			t.Errorf("Expected no secret for %s, got:\n%s", tt.name, o.text)
		}
	}
}

func TestGitea_Token(t *testing.T) {
	for _, tt := range []struct {
		name  string
		path  func(s *setup) string
		parts []string // None if the token works
	}{
		{"file", func(s *setup) string { return s.write(filepath.Join(s.home, "token"), giteaToken+"\n", 0o600) }, nil},
		{"missing", func(*setup) string { return "/missing" }, []string{"the file of gitea.token_path does not exist: /missing"}},
		{"credential", func(*setup) string { return "/run/credentials/arvm.service/missing" }, []string{"does not exist", "systemd.md#run-a-command-that-needs-the-key"}},
		{"not readable", func(s *setup) string {
			notRoot(s.t)
			return s.write(filepath.Join(s.home, "token"), giteaToken, 0)
		}, []string{"may not read the file of gitea.token_path", "chmod u+r"}},
		{"empty", func(s *setup) string { return s.write(filepath.Join(s.home, "token"), "", 0o600) }, []string{"token is empty"}},
		{"token as the path", func(*setup) string { return giteaToken }, []string{"gitea.token_path is not the path", "Save the token"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newSetup(t)
			got := s.gitea(200, `{"runners":[]}`, "token_path: "+tt.path(s))
			o := s.run()
			o.only("Gitea")
			if tt.parts == nil {
				o.expect(OK, "Gitea")
			} else if o.expect(Problem, "Gitea", tt.parts...); len(*got) != 0 {
				t.Errorf("Expected no request, got %v", *got)
			}
			if strings.Contains(o.text, giteaToken) {
				t.Errorf("Expected no token in:\n%s", o.text)
			}
		})
	}
}

// Without a github section, nothing is asked about GitHub.
func TestGitea_Only(t *testing.T) {
	s := newSetup(t)
	s.gitea(200, `{"runners":[]}`, "token: "+giteaToken)
	s.write(s.config, "backends:\n"+s.backends+"pools:\n"+s.pools+s.rest, 0o600)
	o := s.check()
	o.only()
	o.expect(OK, "Gitea")
	if got := s.github.requests(); len(got) != 0 || len(o.find("GitHub App"))+len(o.find("scale sets")) != 0 {
		t.Errorf("Expected nothing about GitHub, got %v and:\n%s", got, o.text)
	}
}
