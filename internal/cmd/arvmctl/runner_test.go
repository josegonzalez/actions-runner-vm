package arvmctl

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

func TestRunnerLogsFollowEndsWithInterrupt(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "hello\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()

	oldURL := serverURL
	serverURL, runnerLogsFollow = server.URL, true
	defer func() { serverURL, runnerLogsFollow = oldURL, false }()

	out, in := io.Pipe()
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(in)
	done := make(chan error, 1)
	go func() { done <- runRunnerLogs(cmd, []string{"r1"}) }()

	line := make([]byte, 6)
	if _, err := io.ReadFull(out, line); err != nil || string(line) != "hello\n" {
		t.Fatalf("Unexpected output: %q, %v", line, err)
	}
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Expected no error after Ctrl-C, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Expected Ctrl-C to end following")
	}
}

func TestRunnerDelete(t *testing.T) {
	status := http.StatusNoContent
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
	}))
	defer server.Close()
	oldURL := serverURL
	serverURL = server.URL
	defer func() { serverURL = oldURL }()
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())

	for code, want := range map[int]string{
		http.StatusNoContent: "Runner r1 deleted\n",
		http.StatusAccepted:  "Runner r1 is being deleted\n",
	} {
		status = code
		out, in, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		oldStdout := os.Stdout
		os.Stdout = in
		err = runRunnerDelete(cmd, []string{"r1"})
		os.Stdout = oldStdout
		_ = in.Close()
		got, readErr := io.ReadAll(out)
		if err != nil || readErr != nil || string(got) != want {
			t.Errorf("Expected %q, got %q, %v, %v", want, got, err, readErr)
		}
	}
}
