package server

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

func TestNew_ServerID(t *testing.T) {
	valid := newTestServer(t, "")
	valid.shutdown()

	// start returns the ID of a server and the one that it stored
	var log bytes.Buffer
	start := func(path string) (id string, stored bool) {
		t.Helper()
		log.Reset()
		cfg := *valid.cfg
		cfg.Database.Path = path
		srv, err := New(&cfg, logging.NewWithOutput("warn", &log))
		if err != nil {
			t.Fatal(err)
		}
		defer srv.shutdown()
		_, stored, err = srv.store.GetSetting(store.SettingServerID)
		if err != nil {
			t.Fatal(err)
		}
		if got := reflect.ValueOf(srv.runnerMgr).Elem().FieldByName("serverID").String(); got != srv.serverID {
			t.Errorf("Expected the runner manager to have the ID %q, got %q", srv.serverID, got)
		}
		return srv.serverID, stored
	}
	root := t.TempDir()
	one, two, link := filepath.Join(root, "one"), filepath.Join(root, "two"), filepath.Join(root, "link")
	for _, dir := range []string{one, two} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(one, link); err != nil {
		t.Fatal(err)
	}

	t.Chdir(one)
	first, stored := start("state.db")
	if first == "" || !stored {
		t.Fatalf("Expected a stored ID, got %q and %t", first, stored)
	}
	if again, _ := start("state.db"); again != first {
		t.Errorf("Expected the ID %s to stay, got %s", first, again)
	}
	if linked, _ := start(filepath.Join(link, "state.db")); linked != first {
		t.Errorf("Expected the ID %s through a link, got %s", first, linked)
	}
	data, err := os.ReadFile("state.db")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(two, "state.db"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(two)
	if copied, _ := start("state.db"); copied == first || copied == "" {
		t.Errorf("Expected another ID than %s for a copy, got %q", first, copied)
	}

	const warning = "This server has no ID"
	if id, stored := start(":memory:"); id != "" || stored || !strings.Contains(log.String(), warning) {
		t.Errorf("Expected a warning and no ID in memory, got %q, %t and %s", id, stored, log.String())
	}
	saved := hostname
	defer func() { hostname = saved }()
	for name, replaced := range map[string]func() (string, error){
		"error": func() (string, error) { return "host", errors.New("failed") },
		"empty": func() (string, error) { return "", nil },
	} {
		hostname = replaced
		if id, stored := start(filepath.Join(root, name+".db")); id != "" || stored || !strings.Contains(log.String(), warning) {
			t.Errorf("%s: expected a warning and no ID, got %q, %t and %s", name, id, stored, log.String())
		}
	}
}

func TestServerID_ClosedDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := store.New(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if id, err := serverID(s, path, logging.New("fatal")); err == nil || id != "" {
		t.Errorf("Expected an error, got %q", id)
	}
}
