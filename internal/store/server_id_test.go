package store

import (
	"path/filepath"
	"testing"
)

func TestServerID(t *testing.T) {
	s, err := New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// ensure checks that ServerID finds want and stores nothing, and returns the ID that
	// EnsureServerID gives.
	ensure := func(host, file, want string) string {
		t.Helper()
		before, _, err := s.GetSetting(SettingServerID)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := s.ServerID(host, file); err != nil || got != want {
			t.Errorf("Expected the ID %q, got %q and %v", want, got, err)
		}
		if after, _, err := s.GetSetting(SettingServerID); err != nil || after != before {
			t.Errorf("Expected reading to keep %q, got %q and %v", before, after, err)
		}
		id, err := s.EnsureServerID(host, file)
		if err != nil {
			t.Fatal(err)
		}
		if !serverIDPattern.MatchString(id) {
			t.Errorf("Expected 16 hex digits, got %q", id)
		}
		if again, err := s.ServerID(host, file); err != nil || again != id {
			t.Errorf("Expected %q to be stored, got %q and %v", id, again, err)
		}
		return id
	}

	first := ensure("host", "/a/state.db", "")
	if got := ensure("host", "/a/state.db", first); got != first {
		t.Errorf("Expected %s to stay, got %s", first, got)
	}
	last := first
	for _, other := range [][2]string{{"other", "/a/state.db"}, {"other", "/b/state.db"}} {
		got := ensure(other[0], other[1], "")
		if got == last {
			t.Errorf("Expected a new ID for %v", other)
		}
		last = got
	}

	// JSON would replace bytes that are not valid UTF-8
	odd := ensure("h\xff", "/\xff/state.db", "")
	if got := ensure("h\xff", "/\xff/state.db", odd); got != odd {
		t.Errorf("Expected %s to stay, got %s", odd, got)
	}
	ensure("h\xfe", "/\xff/state.db", "")

	for _, value := range []string{
		"x",
		`{"id":"","host":"\"h\"","file":"\"f\""}`,
		`{"id":"abc","host":"\"h\"","file":"\"f\""}`,
		`{"id":"AAAAAAAAAAAAAAAA","host":"\"h\"","file":"\"f\""}`,
	} {
		if err := s.SetSetting(SettingServerID, value); err != nil {
			t.Fatal(err)
		}
		ensure("h", "f", "")
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ServerID("h", "f"); err == nil {
		t.Error("Expected an error from a closed database")
	}
	if _, err := s.EnsureServerID("h", "f"); err == nil {
		t.Error("Expected an error from a closed database")
	}
}
