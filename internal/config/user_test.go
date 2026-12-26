package config

import (
	"strings"
	"testing"
)

func TestInstanceUser(t *testing.T) {
	const max = "abcdefghijklmnopqrstuvwxyz012345"
	for value, want := range map[string]string{
		"": DefaultUser, ", user: ": DefaultUser, ", user: ''": DefaultUser, ", user: root": RootUser,
		", user: _a-1": "_a-1", ", user: " + max: max,
	} {
		content := strings.Replace(parseSample, "{image: ubuntu}", "{image: ubuntu"+value+"}", 1)
		cfg := mustParse(t, content, "yaml")
		if err := cfg.Validate(); err != nil {
			t.Errorf("%q: %v", value, err)
		}
		if got := cfg.Pools[0].Instance.User; got != want {
			t.Errorf("%q: expected the user %q, got %q", value, want, got)
		}
	}
	for _, value := range []string{"Runner", "1a", "-a", "a b", "a;id", "a\n", "a.b", max + "6"} {
		cfg := mustParse(t, parseSample, "yaml")
		cfg.Pools[0].Instance.User = value
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), `"linux"`) || !strings.Contains(err.Error(), "instance.user") {
			t.Errorf("%q: expected an error that names the pool, got %v", value, err)
		}
	}
}
