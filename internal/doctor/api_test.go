package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/backend"
)

func TestAPIAccess(t *testing.T) {
	const remote = "  - {name: local, type: docker, remote: 'ssh://pi@pi1'}\n"
	for _, tt := range []struct {
		name, goos, mode, backends string
		want                       Status // Empty if there is no line
		parts                      []string
	}{
		{"not set", "darwin", "", dockerBackend, OK, []string{"requests need a token, since jobs of local can reach the API", "arvm token create"}},
		{"optional", "darwin", "optional", dockerBackend, Warning, []string{"jobs of local", "api.auth.mode is optional", "Set api.auth.mode to required", "/opt/arvm token create --name admin --scope admin --config "}},
		{"none", "darwin", "none", dockerBackend, Warning, []string{"api.auth.mode is none"}},
		{"required", "darwin", "required", dockerBackend, "", nil},
		{"another machine", "darwin", "", remote, "", nil},
		{"linux", "linux", "optional", dockerBackend, "", nil},
	} {
		s := newSetup(t)
		s.opts.GOOS = tt.goos
		s.opts.Machine = &backend.Machine{Hostname: "mac"}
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

// The command creates a token for the database of the server.
func TestAPIAccess_Command(t *testing.T) {
	s := newSetup(t)
	s.opts.GOOS = "darwin"
	s.config = filepath.Join(s.home, "my files", "config.yaml")
	s.rest = "api: {listen: '127.0.0.1:0', auth: {mode: none}}\n"
	fix := s.run().expect(Warning, "API access").fix
	if want := "--config '" + s.config + "'"; !strings.HasSuffix(fix, want) {
		t.Errorf("Expected %s at the end of %s", want, fix)
	}
	if _, err := os.Stat(filepath.Join(s.home, ".local")); !os.IsNotExist(err) {
		t.Errorf("Expected nothing to be created, got %v", err)
	}
}
