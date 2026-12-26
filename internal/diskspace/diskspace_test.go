package diskspace

import "testing"

func TestFreeSpace(t *testing.T) {
	if free, err := Free(t.TempDir()); err != nil || free == 0 {
		t.Errorf("Expected free space, got %d, %v", free, err)
	}
}
