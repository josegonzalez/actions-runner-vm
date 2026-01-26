package version

import (
	"strings"
	"testing"
)

func TestInfo(t *testing.T) {
	info := Info()

	if info == "" {
		t.Error("Expected non-empty version info")
	}

	if !strings.Contains(info, "arvm") {
		t.Error("Expected info to contain 'arvm'")
	}

	if !strings.Contains(info, Version) {
		t.Errorf("Expected info to contain version %s", Version)
	}

	if !strings.Contains(info, Commit) {
		t.Errorf("Expected info to contain commit %s", Commit)
	}

	if !strings.Contains(info, "go") {
		t.Error("Expected info to contain Go version")
	}
}

func TestShort(t *testing.T) {
	short := Short()

	if short != Version {
		t.Errorf("Expected %s, got %s", Version, short)
	}
}

func TestDefaultValues(t *testing.T) {
	// These are the default values set when not built with ldflags
	if Version == "" {
		t.Error("Version should have default value")
	}

	if Commit == "" {
		t.Error("Commit should have default value")
	}

	if BuildDate == "" {
		t.Error("BuildDate should have default value")
	}
}
