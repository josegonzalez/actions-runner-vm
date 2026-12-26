package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/api/dnstest"
)

func TestAPIAccess(t *testing.T) {
	const remote = "  - {name: local, type: docker, remote: 'ssh://pi@pi1'}\n"
	const isolated = "  - {name: local, type: orbstack}\n"
	for _, tt := range []struct {
		name, goos, mode, backends string
		want                       Status // Empty if there is no line
		parts                      []string
	}{
		{"not set", "darwin", "", dockerBackend, OK, []string{"requests need a token, since jobs of local may be able to reach the API", "/opt/arvm token create --name admin --scope admin --config "}},
		{"optional", "darwin", "optional", dockerBackend, Warning, []string{"jobs of local", "api.auth.mode is optional", "Set api.auth.mode to required", "/opt/arvm token create --name admin --scope admin --config "}},
		{"none", "darwin", "none", dockerBackend, Warning, []string{"api.auth.mode is none"}},
		{"required", "darwin", "required", dockerBackend, "", nil},
		{"another machine", "darwin", "", remote, OK, []string{"jobs of local may"}},
		{"another machine, optional", "darwin", "optional", remote, Warning, []string{"jobs of local may"}},
		{"isolated", "darwin", "", isolated, "", nil},
		{"isolated, none", "darwin", "none", isolated, "", nil},
		{"linux", "linux", "optional", dockerBackend, "", nil},
	} {
		s := newSetup(t)
		s.opts.GOOS = tt.goos
		s.backends = tt.backends
		s.rest = "api: {listen: '127.0.0.1:0', auth: {mode: '" + tt.mode + "'}}\n"
		o := s.run()
		if tt.want != "" {
			o.expect(tt.want, "API access", tt.parts...)
		} else if found := o.find("API access"); len(found) != 0 {
			t.Errorf("%s: expected no line, got %+v", tt.name, found)
		}
	}
}

func TestAPIAccess_Network(t *testing.T) {
	const network = "others on the network, and jobs, may be able to use the API at "
	for _, tt := range []struct {
		goos, listen, mode string
		warns              bool
	}{
		{"linux", "127.0.0.1:0", "optional", false},
		{"linux", "localhost:0", "none", false},
		{"linux", ":0", "", true},
		{"linux", "0.0.0.0:0", "optional", true},
		{"linux", "0.0.0.0:0", "none", true},
		{"linux", "0.0.0.0:0", "required", false},
		{"darwin", "0.0.0.0:0", "", false}, // The default is required
		{"darwin", "0.0.0.0:0", "optional", true},
	} {
		s := newSetup(t)
		s.opts.GOOS = tt.goos
		s.rest = "api: {listen: '" + tt.listen + "', auth: {mode: '" + tt.mode + "'}}\n"
		o := s.run()
		if got := strings.Contains(o.text, network+tt.listen+" without a token, since api.auth.mode is "); got != tt.warns {
			t.Errorf("Expected a warning for %+v: %t, got:\n%s", tt, tt.warns, o.text)
		}
		if o.problems != 0 {
			t.Errorf("Expected no problem for %+v, got:\n%s", tt, o.text)
		}
		// The warning about jobs on a Mac does not replace it
		if tt.goos == "darwin" && tt.warns && len(o.find("API access")) != 2 {
			t.Errorf("Expected two lines, got:\n%s", o.text)
		}
	}
}

// The server can use another address of a name after its next start.
func TestAPIAccess_Name(t *testing.T) {
	dnstest.Use(t, map[string][]string{"local.test": {"127.0.0.1", "::1"}, "mixed.test": {"127.0.0.1", "2001:db8::1"}})
	for _, tt := range []struct {
		goos, listen, mode string
		warns              bool
	}{
		{"linux", "local.test:0", "none", false},
		{"linux", "mixed.test:0", "none", true},
		{"linux", "mixed.test:0", "", true},
		{"linux", "mixed.test:0", "required", false},
		{"darwin", "mixed.test:0", "", false}, // The default is required
	} {
		s := newSetup(t)
		s.opts.GOOS = tt.goos
		s.rest = "api: {listen: '" + tt.listen + "', auth: {mode: '" + tt.mode + "'}}\n"
		o := s.run()
		if got := strings.Contains(o.text, "the name in api.listen, "+tt.listen+", also has an address"); got != tt.warns || o.problems != 0 {
			t.Errorf("Expected a warning for %+v: %t, got:\n%s", tt, tt.warns, o.text)
		}
		if tt.warns && !strings.Contains(o.text, "Use localhost or an IP address in api.listen, or set api.auth.mode to required") {
			t.Errorf("Expected what to do, got:\n%s", o.text)
		}
	}
}

// The command creates a token for the database of the server.
func TestAPIAccess_Command(t *testing.T) {
	s := newSetup(t)
	s.opts.GOOS = "darwin"
	s.config = filepath.Join(s.home, "my files", "config.yaml")
	dir := t.TempDir()
	t.Chdir(dir)
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	command := "/opt/arvm token create --name admin --scope admin --config '" + s.config + "'"
	for mode, status := range map[string]Status{"none": Warning, "": OK} {
		s.rest = "api: {listen: '127.0.0.1:0', auth: {mode: '" + mode + "'}}\n"
		for database, want := range map[string]string{
			"":         ": " + command,
			"sub/a.db": ": cd " + dir + " && " + command,
		} {
			s.global = "global: {data_dir: " + s.home + "}\ndatabase: {path: '" + database + "'}\n"
			l := s.run().expect(status, "API access")
			if text := l.text + l.fix; !strings.HasSuffix(text, want) {
				t.Errorf("Expected %q at the end of %s", want, text)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(s.home, ".local")); !os.IsNotExist(err) {
		t.Errorf("Expected nothing to be created, got %v", err)
	}

	// The command is whole, also if the line gets long
	s.rest = "api: {listen: '127.0.0.1:0'}\n"
	long := filepath.Join(strings.Repeat("a", 100), strings.Repeat("b", 100), strings.Repeat("c", 100))
	s.config = filepath.Join(s.home, long, "config.yaml")
	dir = filepath.Join(dir, long)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	s.global = "global: {data_dir: " + s.home + "}\ndatabase: {path: a.db}\n"
	command = "cd " + dir + " && /opt/arvm token create --name admin --scope admin --config " + s.config
	if l := s.run().expect(OK, "API access"); !strings.HasSuffix(l.text, ": "+command) {
		t.Errorf("Expected %s at the end of %s", command, l.text)
	}

	// Such a path cannot be printed as it is
	s.config = filepath.Join(s.home, "a\nb", "config.yaml")
	if l := s.run().expect(OK, "API access"); !strings.HasSuffix(l.text, ", in the directory where it is started: arvm token create --scope admin") {
		t.Errorf("Expected a short command, got %s", l.text)
	}
}
