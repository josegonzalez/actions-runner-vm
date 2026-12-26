package arvm

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// serveProcess is arvm serve in a process of its own, so that signals only reach it.
type serveProcess struct {
	cmd    *exec.Cmd
	config string
	out    string
	ended  chan error
}

// startServe starts arvm serve with /dev/null as its input, and waits until it runs. With
// before, a shell runs that first. variables are added to its environment.
func startServe(t *testing.T, before string, variables ...string) *serveProcess {
	t.Helper()
	dir := t.TempDir()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	github := httptest.NewServer(nil)
	github.Close() // Nothing must reach the real one
	block := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	text := strings.Replace(doctorConfig, "/missing.pem", writeFile(t, string(block), dir, "key.pem")+"\n  api_url: "+github.URL, 1) +
		"global: {data_dir: '" + dir + "'}\n"
	writeFile(t, "#!/bin/sh\necho '{\"sysbox-runc\":{}}'\n", dir, "docker")
	if err := os.Chmod(filepath.Join(dir, "docker"), 0o700); err != nil {
		t.Fatal(err)
	}

	p := &serveProcess{config: writeFile(t, text, dir, "config.yaml"), out: filepath.Join(dir, "out"), ended: make(chan error, 1)}
	out, err := os.Create(p.out)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()
	p.cmd = exec.Command("/bin/sh", "-c", before+` exec "$0" "$@"`, os.Args[0], "-test.run=^TestServe_Process$")
	p.cmd.Env = append(os.Environ(), append(variables, "ARVM_TEST_SERVE="+p.config, "PATH="+dir)...)
	p.cmd.Stdout, p.cmd.Stderr = out, out
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.ended <- p.cmd.Wait() }()
	t.Cleanup(func() { _ = p.cmd.Process.Kill() })
	p.waitFor(t, "Server started")
	return p
}

func (p *serveProcess) log(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(p.out)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (p *serveProcess) waitFor(t *testing.T, text string) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !strings.Contains(p.log(t), text); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("Expected %q in:\n%s", text, p.log(t))
		}
	}
}

func (p *serveProcess) signal(t *testing.T, sig syscall.Signal) {
	t.Helper()
	if err := p.cmd.Process.Signal(sig); err != nil {
		t.Fatalf("%v, the log is:\n%s", err, p.log(t))
	}
}

// waitForEnd expects the normal end of arvm.
func (p *serveProcess) waitForEnd(t *testing.T) {
	t.Helper()
	select {
	case err := <-p.ended:
		if err != nil || !strings.Contains(p.log(t), "Server stopped") {
			t.Errorf("Expected a normal end, got %v and:\n%s", err, p.log(t))
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("Expected arvm to end, the log is:\n%s", p.log(t))
	}
}

// TestServe_Process is arvm serve if startServe runs it.
func TestServe_Process(t *testing.T) {
	path := os.Getenv("ARVM_TEST_SERVE")
	if path == "" {
		t.Skip("Only for the other tests")
	}
	if os.Getenv("ARVM_TEST_TERMINAL") != "" {
		stdinIsTerminal = func() bool { return true }
	}
	rootCmd.SetArgs([]string{"serve", "--config", path})
	if err := Execute(); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestServe_Reload(t *testing.T) {
	p := startServe(t, "")
	text, err := os.ReadFile(p.config)
	if err != nil {
		t.Fatal(err)
	}
	write := func(old, changed string) {
		t.Helper()
		data := bytes.Replace(text, []byte(old), []byte(changed), 1)
		if err := os.WriteFile(p.config, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p.signal(t, syscall.SIGHUP)
	p.waitFor(t, "nothing changed")
	write("name: p1,", "name: p1, max_runners: 4,")
	p.signal(t, syscall.SIGHUP)
	p.waitFor(t, "pools[p1].max_runners")
	write("image: x", "image: y")
	p.signal(t, syscall.SIGHUP)
	p.waitFor(t, "pools[p1].instance.image")
	write("name: p1,", "name: p1, min_runners: 11,")
	p.signal(t, syscall.SIGHUP)
	p.waitFor(t, "invalid config: ")
	if err := os.Remove(p.config); err != nil {
		t.Fatal(err)
	}
	p.signal(t, syscall.SIGHUP)
	p.waitFor(t, "failed to load config: ")
	if err := syscall.Mkfifo(p.config, 0o600); err != nil {
		t.Fatal(err)
	}
	p.signal(t, syscall.SIGHUP)
	p.waitFor(t, "is not a regular file")
	p.signal(t, syscall.SIGTERM)
	p.waitForEnd(t)
}

// SIGHUP means that the terminal was closed if there is one.
func TestServe_HangupInTerminal(t *testing.T) {
	p := startServe(t, "", "ARVM_TEST_TERMINAL=1")
	p.signal(t, syscall.SIGHUP)
	p.waitForEnd(t)
}

// As with nohup, also in a terminal.
func TestServe_HangupIgnored(t *testing.T) {
	for _, variable := range []string{"ARVM_TEST_TERMINAL=", "ARVM_TEST_TERMINAL=1"} {
		p := startServe(t, `trap "" HUP;`, variable)
		p.signal(t, syscall.SIGHUP)
		time.Sleep(200 * time.Millisecond)
		p.signal(t, syscall.SIGTERM)
		p.waitForEnd(t)
		if text := p.log(t); strings.Contains(text, "eload") || !strings.Contains(text, "terminated") {
			t.Errorf("Expected the signal to stay ignored, got:\n%s", text)
		}
	}
}
