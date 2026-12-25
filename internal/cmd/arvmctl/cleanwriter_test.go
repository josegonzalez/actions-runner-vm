package arvmctl

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

// cleanTests have the same results as the server's own cleaning of logs.
var cleanTests = []struct {
	name string
	text string
	want string
}{
	{"plain", "[runner] hello\n\tworld\n", "[runner] hello\n\tworld\n"},
	{"escape sequence", "\x1b[31mred\x07", "?[31mred?"},
	{"carriage return", "50%\r100%\r\n", "50% 100% \n"},
	{"delete and C1", "a\u007fb\u009b31m", "a?b??31m"},
	{"direction", "\u202egpj.exe\u2069", "???gpj.exe???"},
	{"other languages and emoji", "é 日本語 👩\u200d💻 😀", "é 日本語 👩\u200d💻 😀"},
	{"replacement character", "\ufffd", "\ufffd"},
	{"invalid", "a\x9b\xffb", "a??b"},
	{"broken off by another character", "\xe2\x80\nb", "??\nb"},
	{"incomplete at the end", "a\xf0\x9f\x98", "a???"},
}

func TestCleanWriter(t *testing.T) {
	for _, tt := range cleanTests {
		t.Run(tt.name, func(t *testing.T) {
			// In every size of reads, so that every character is split everywhere.
			for size := 1; size <= len(tt.text); size++ {
				var out strings.Builder
				w := &cleanWriter{w: &out}
				for text := tt.text; text != ""; {
					n := min(size, len(text))
					if got, err := w.Write([]byte(text[:n])); got != n || err != nil {
						t.Fatalf("Unexpected result %d, %v", got, err)
					}
					text = text[n:]
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				if out.String() != tt.want {
					t.Errorf("Reads of %d: expected %q, got %q", size, tt.want, out.String())
				}
			}
		})
	}
}

// Only the bytes of an incomplete character are held back.
func TestCleanWriter_HoldsBackOnlyIncompleteCharacters(t *testing.T) {
	var out strings.Builder
	w := &cleanWriter{w: &out}
	for _, step := range []struct{ write, want string }{
		{"no line break", "no line break"},
		{" é\xe6\x97", "no line break é"},
		{"\xa5!", "no line break é日!"},
	} {
		if _, err := w.Write([]byte(step.write)); err != nil || out.String() != step.want {
			t.Fatalf("Expected %q, got %q, %v", step.want, out.String(), err)
		}
	}
}

func TestCleanWriter_Error(t *testing.T) {
	r, in := io.Pipe()
	want := errors.New("closed")
	_ = r.CloseWithError(want)
	w := &cleanWriter{w: in}
	if _, err := w.Write([]byte("a")); !errors.Is(err, want) {
		t.Errorf("Expected the error of the writer, got %v", err)
	}
}

func TestRunnerLogs_Clean(t *testing.T) {
	for _, follow := range []bool{false, true} {
		for _, tt := range cleanTests {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, tt.text)
			}))
			oldURL := serverURL
			serverURL, runnerLogsFollow = server.URL, follow
			var out strings.Builder
			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())
			cmd.SetOut(&out)
			err := runRunnerLogs(cmd, []string{"r1"})
			serverURL, runnerLogsFollow = oldURL, false
			server.Close()
			if err != nil || out.String() != tt.want {
				t.Errorf("follow=%v, %s: expected %q, got %q, %v", follow, tt.name, tt.want, out.String(), err)
			}
		}
	}
}

func TestRunnerLogs_FollowShowsTextAtOnce(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The rest of the last character never comes.
		io.WriteString(w, "no line break\u202e\xe2\x80")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	oldURL := serverURL
	serverURL, runnerLogsFollow = server.URL, true
	defer func() { serverURL, runnerLogsFollow = oldURL, false }()

	// The server only ends the stream when the client leaves.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, in := io.Pipe()
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	cmd.SetOut(in)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = in.CloseWithError(runRunnerLogs(cmd, []string{"r1"}))
	}()
	timer := time.AfterFunc(10*time.Second, func() { _ = r.CloseWithError(errors.New("timeout")) })
	defer timer.Stop()
	got := make([]byte, len("no line break???"))
	if _, err := io.ReadFull(r, got); err != nil || string(got) != "no line break???" {
		t.Errorf("Expected the text before the stream ends, got %q, %v", got, err)
	}
	_ = r.Close()
	cancel()
	<-done
}
