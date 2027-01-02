package orbstack

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFreeDisk(t *testing.T) {
	failure := errors.New("failure")
	for _, tt := range []struct {
		name      string
		data      bool   // Whether Orbstack's data directory exists
		failsIn   string // data or home
		wantDir   string // data or home
		wantFree  uint64
		wantError bool
	}{
		{name: "data directory", data: true, wantDir: "data", wantFree: 1},
		{name: "no data directory", wantDir: "home", wantFree: 2},
		{name: "data directory cannot be read", data: true, failsIn: "data", wantDir: "home", wantFree: 2},
		{name: "home cannot be read", failsIn: "home", wantDir: "home", wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			data := filepath.Join(home, dataDir)
			if tt.data {
				if err := os.MkdirAll(data, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			dirs := map[string]string{"data": data, "home": home}
			free := func(dir string) (uint64, error) {
				switch dir {
				case dirs[tt.failsIn]:
					return 0, failure
				case data:
					return 1, nil
				case home:
					return 2, nil
				}
				t.Fatalf("Unexpected directory %s", dir)
				return 0, nil
			}

			n, dir, err := FreeDisk(home, free)
			if dir != dirs[tt.wantDir] || n != tt.wantFree || (err != nil) != tt.wantError {
				t.Errorf("Expected %d in %s with error %v, got %d in %s with %v", tt.wantFree, dirs[tt.wantDir], tt.wantError, n, dir, err)
			}
		})
	}
}

// A file where the data directory should be is not it.
func TestFreeDisk_DataIsAFile(t *testing.T) {
	home := t.TempDir()
	data := filepath.Join(home, dataDir)
	if err := os.MkdirAll(filepath.Dir(data), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(data, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, dir, err := FreeDisk(home, func(string) (uint64, error) { return 1, nil })
	if dir != home || err != nil {
		t.Errorf("Expected %s, got %s and %v", home, dir, err)
	}
}
