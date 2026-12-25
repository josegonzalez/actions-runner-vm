package logging

import (
	"bytes"
	"errors"
	"log"
	"testing"
)

func TestFilterStandardLogger(t *testing.T) {
	usual, flags := log.Writer(), log.Flags()
	defer func() {
		log.SetOutput(usual)
		log.SetFlags(flags)
	}()
	var out bytes.Buffer
	log.SetOutput(&out)
	log.SetFlags(0)
	FilterStandardLogger()
	log.Printf("before: Unsolicited response received on idle HTTP channel starting with %q; err=%v", "secret", nil)
	log.Print("another message\nwith two lines")
	if want := "before: Unsolicited response received on idle HTTP channel\nanother message\nwith two lines\n"; out.String() != want {
		t.Errorf("Expected %q, got %q", want, out.String())
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken") }

func TestFilterStandardLogger_Error(t *testing.T) {
	if n, err := (standardFilter{brokenWriter{}}).Write([]byte("text")); n != 0 || err == nil {
		t.Errorf("Expected the error of the output, got %d, %v", n, err)
	}
}
