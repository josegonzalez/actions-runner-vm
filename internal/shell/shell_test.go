package shell

import "testing"

func TestJoin(t *testing.T) {
	if got, want := Join("a", "b c", "it's", "", "~", "/x.yaml"), `a 'b c' 'it'\''s' '' '~' /x.yaml`; got != want {
		t.Errorf("Expected %s, got %s", want, got)
	}
}
