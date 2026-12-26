package shell

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCreateToken(t *testing.T) {
	t.Chdir(t.TempDir())
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	const admin = "/arvm token create --name admin --scope admin"
	for _, tt := range []struct{ config, database, want string }{
		{"/c.yaml", "/state.db", admin + " --config /c.yaml"},
		{"c.yaml", "/state.db", admin + " --config " + filepath.Join(dir, "c.yaml")},
		{"/c.yaml", "data/state.db", "cd " + dir + " && " + admin + " --config /c.yaml"},
		{"", "/state.db", admin},
	} {
		in, words := CreateToken("/arvm", tt.config, tt.database)
		if got := In(in, Join(words...)); got != tt.want {
			t.Errorf("Expected %q, got %q", tt.want, got)
		}
	}

	// Without its directory, a command would use another database
	getwd = func() (string, error) { return "", os.ErrPermission }
	t.Cleanup(func() { getwd = os.Getwd })
	if _, words := CreateToken("/arvm", "/c.yaml", "/state.db"); len(words) == 0 {
		t.Error("Expected a command that does not need the directory")
	}
	for config, database := range map[string]string{"c.yaml": "/state.db", "/c.yaml": "data/state.db"} {
		if in, words := CreateToken("/arvm", config, database); In(in, Join(words...)) != "" {
			t.Errorf("Expected no command for %s and %s, got %q in %q", config, database, words, in)
		}
	}
}

func TestJoin(t *testing.T) {
	if got, want := Join("a", "b c", "it's", "", "~", "/x.yaml"), `a 'b c' 'it'\''s' '' '~' /x.yaml`; got != want {
		t.Errorf("Expected %s, got %s", want, got)
	}
}
