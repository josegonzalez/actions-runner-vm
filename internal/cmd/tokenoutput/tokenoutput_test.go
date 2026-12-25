package tokenoutput

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestPrepare(t *testing.T) {
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = null.Close() }()
	file, err := os.Create(filepath.Join(t.TempDir(), "token"))
	if err != nil {
		t.Fatal(err)
	}
	if err := Prepare(null); err == nil {
		t.Error("Expected an error for the null device")
	}
	if err := errors.Join(Prepare(file), Prepare(&bytes.Buffer{})); err != nil {
		t.Errorf("Expected no error for a file and a buffer, got %v", err)
	}
	_ = file.Close()
	if err := Prepare(file); err == nil {
		t.Error("Expected an error for a closed file")
	}
}

func TestWrite(t *testing.T) {
	end := time.Date(2026, 1, 2, 3, 4, 5, 6, time.FixedZone("", 3600))
	const save = "Save this token - it will not be shown again.\n"
	for _, tt := range []struct {
		secret string
		end    time.Time
		want   string
	}{
		{"arvm_x", time.Time{}, "Token ID: t1\nToken: arvm_x\n" + save},
		{"arvm_x", end, "Token ID: t1\nToken: arvm_x\nExpires: 2026-01-02T02:04:05Z\n" + save},
		{"", end, "Token ID: t1\n"},
	} {
		var out bytes.Buffer
		if err := Write(&out, "t1", tt.secret, tt.end); err != nil || out.String() != tt.want {
			t.Errorf("Expected %q, got %q and %v", tt.want, out.String(), err)
		}
	}
}

type fullDisk struct{}

func (fullDisk) Write([]byte) (int, error) { return 0, syscall.ENOSPC }

func TestWrite_Error(t *testing.T) {
	err := Write(fullDisk{}, "t1", "arvm_x", time.Time{})
	if !errors.Is(err, syscall.ENOSPC) || !strings.Contains(err.Error(), "revoke it by its ID t1 ") || strings.Contains(err.Error(), "arvm_x") {
		t.Errorf("Expected the ID and to revoke it, but not the token, got %v", err)
	}
}
