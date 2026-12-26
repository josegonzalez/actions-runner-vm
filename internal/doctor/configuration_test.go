package doctor

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io/fs"
	"math/big"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/hide"
)

// certificate returns a certificate and its key in PEM format.
func certificate(t *testing.T) (cert, key string) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "arvm"}, NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, private.Public(), private)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
}

func TestConfiguration_Problems(t *testing.T) {
	inUse, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inUse.Close() })
	firecracker := "  - {name: local, type: firecracker, settings: {kernel: /k}}\n"

	for _, tt := range []struct {
		name   string
		change func(s *setup)
		want   []string // Parts of the problem, or none if there is none
	}{
		{"unknown backend", func(s *setup) {
			s.pools = "  - {name: p1, backend: other, labels: [linux], instance: {image: x}}\n"
		}, []string{`pool "p1" references unknown backend: "other"`}},
		{"unknown settings", func(s *setup) { s.rest = "nope: 1\nnothing: 2\n" }, []string{"2 problems: ", "nope", "; "}},
		{"missing user data", func(s *setup) {
			s.pools = "  - {name: p1, backend: local, labels: [linux], instance: {image: x, user_data: /missing.yaml}}\n"
		}, []string{"instance.user_data of pool p1", "/missing.yaml"}},
		{"missing setup script", func(s *setup) {
			s.pools = "  - {name: p1, backend: local, labels: [linux], instance: {image: x, setup_script: /missing.sh}}\n"
		}, []string{"instance.setup_script of pool p1", "/missing.sh"}},
		{"two Firecracker backends", func(s *setup) {
			s.backends = firecracker + "  - {name: second, type: firecracker, settings: {kernel: /k}}\n"
		}, []string{"only one firecracker backend"}},
		{"Firecracker without a kernel", func(s *setup) { s.backends = "  - {name: local, type: firecracker}\n" }, []string{"settings.kernel"}},
		{"Firecracker with a wrong subnet", func(s *setup) {
			s.backends = "  - {name: local, type: firecracker, settings: {kernel: /k, subnet: x}}\n"
		}, []string{"invalid firecracker subnet"}},
		{"Orbstack with a wrong setting", func(s *setup) {
			s.backends = "  - {name: local, type: orbstack, settings: {isolated: 'false', isolate_network: 'true'}}\n"
		}, []string{"isolate_network"}},
		{"missing certificate", func(s *setup) {
			s.rest = "api: {tls: {enabled: true, cert_file: /missing.crt, key_file: /missing.key}}\n"
		}, []string{"api.tls.cert_file", "/missing.crt"}},
		{"credential", func(s *setup) {
			s.rest = "api: {tls: {enabled: true, cert_file: /run/credentials/arvm.service/crt, key_file: /k}}\n"
		}, []string{"api.tls.cert_file", "systemd.md#run-a-command-that-needs-the-key"}},
		{"key of another certificate", func(s *setup) {
			cert, _ := certificate(t)
			_, key := certificate(t)
			s.rest = "api: {tls: {enabled: true, cert_file: " + s.write(filepath.Join(s.home, "c"), cert, 0o600) +
				", key_file: " + s.write(filepath.Join(s.home, "k"), key, 0o600) + "}}\n"
		}, []string{"private key does not match"}},
		{"working certificate", func(s *setup) {
			cert, key := certificate(t)
			s.rest = "api: {listen: '127.0.0.1:0', tls: {enabled: true, cert_file: " + s.write(filepath.Join(s.home, "c"), cert, 0o600) +
				", key_file: " + s.write(filepath.Join(s.home, "k"), key, 0o600) + "}}\n"
		}, nil},
		{"port in use", func(s *setup) { s.rest = "api: {listen: '" + inUse.Addr().String() + "'}\n" }, nil},
		{"every address", func(s *setup) { s.rest = "api: {listen: ':0', auth: {mode: required}}\n" }, nil},
		{"no port", func(s *setup) { s.rest = "api: {listen: '127.0.0.1'}\n" }, []string{"api.listen is not an address with a known port"}},
		{"unknown port", func(s *setup) { s.rest = "api: {listen: '127.0.0.1:no-such-port'}\n" }, []string{"api.listen is not an address with a known port"}},
		{"address of another machine", func(s *setup) { s.rest = "api: {listen: '192.0.2.1:8443'}\n" }, []string{"cannot listen on 192.0.2.1:8443: "}},
		{"wrong API address", func(s *setup) { s.github.URL = "github.example.com" }, []string{"github.api_url"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newSetup(t)
			tt.change(s)
			o := s.run()
			if tt.want == nil {
				o.only()
				if o.problems != 0 {
					t.Errorf("Expected no problem, got %d", o.problems)
				}
				return
			}
			o.expect(Problem, "configuration", tt.want...)
			if o.problems != 1 {
				t.Errorf("Expected one problem, got:\n%s", o.text)
			}
			for _, l := range o.lines[1:] {
				if l.status != "skipped" {
					t.Errorf("Expected all other checks to be skipped, got %+v", l)
				}
			}
			if len(o.lines) != 10 {
				t.Errorf("Expected 10 lines, got:\n%s", o.text)
			}
			if got := s.github.requests(); len(got) != 0 {
				t.Errorf("Expected no request, got %v", got)
			}
		})
	}
}

func TestConfiguration_NotReadable(t *testing.T) {
	notRoot(t)
	s := newSetup(t)
	s.run()
	s.chmod(s.config, 0)
	s.opts.Euid = func() int { return 54321 }
	s.opts.Owner = func(string, fs.FileInfo) (int, fs.FileMode) { return 0, 0o755 }
	s.opts.Lookup = func(name string) (*user.User, error) {
		if name != "arvm" {
			t.Errorf("Expected the user of the service, got %s", name)
		}
		return &user.User{Uid: strconv.Itoa(os.Geteuid())}, nil
	}
	_, sudo := testUser()
	s.check().expect(Problem, "configuration", "permission denied", sudo+" /opt/arvm doctor --config "+s.config)
	s.opts.Lookup = func(string) (*user.User, error) { return nil, user.UnknownUserError("arvm") }
	if fix := s.check().expect(Problem, "configuration", "Run this as the user of the server").fix; strings.Contains(fix, "sudo") {
		t.Errorf("Expected no command for a user that does not exist, got %s", fix)
	}
	s.config = filepath.Join(s.home, "missing.yaml")
	s.check().expect(Problem, "configuration", fs.ErrNotExist.Error()[:4], "--config")
}

// What was set by mistake can be anything, such as the contents of the file.
func TestConfiguration_ValuesAreNotPrinted(t *testing.T) {
	cert, _ := certificate(t)
	settings := map[string]func(s *setup, value string){
		"instance.user_data of pool p1": func(s *setup, value string) {
			s.pools = "  - {name: p1, backend: local, labels: [linux], instance: {image: x, user_data: " + value + "}}\n"
		},
		"instance.setup_script of pool p1": func(s *setup, value string) {
			s.pools = "  - {name: p1, backend: local, labels: [linux], instance: {image: x, setup_script: " + value + "}}\n"
		},
		"api.listen": func(s *setup, value string) { s.rest = "api: {listen: " + value + "}\n" },
		"api.tls.cert_file": func(s *setup, value string) {
			s.rest = "api: {tls: {enabled: true, cert_file: " + value + ", key_file: /k}}\n"
		},
		"api.tls.key_file": func(s *setup, value string) {
			s.rest = "api: {tls: {enabled: true, cert_file: " + s.write(filepath.Join(s.home, "c"), cert, 0o600) + ", key_file: " + value + "}}\n"
		},
		"github.private_key_path": func(s *setup, value string) { s.app = "  private_key_path: " + value + "\n" },
		"gitea.token_path":        func(s *setup, value string) { s.gitea(200, `{"runners":[]}`, "token_path: "+value) },
	}
	for name, value := range map[string]string{
		"password":               "hunter2",
		"GitHub token":           "ghp_" + strings.Repeat("a1", 18),
		"token":                  "token hunter2",
		"Gitea token":            giteaToken,
		"upper-case Gitea token": strings.ToUpper(giteaToken),
		"contents":               "#cloud-config\npassword: hunter2\n",
		"one line":               "password: hunter2",
		"comment":                "#hunter2",
		"private key":            testKey(),
		"command":                "docker pull node/x",
		"Base64":                 "q83vEjRWeJ/+q83vEjRWeA==",
		"long":                   "hunter2" + strings.Repeat("a", 500),
		"password in an address": "https://bob:hunter2@host/x",
		"missing relative path":  "conf/missing",
	} {
		t.Run(name, func(t *testing.T) {
			for setting, change := range settings {
				s := newSetup(t)
				change(s, strconv.Quote(value))
				o := s.run()
				if o.problems != 1 || !strings.Contains(o.text, setting+" ") {
					t.Errorf("Expected a problem with %s, got:\n%s", setting, o.text)
				}
				for line := range strings.Lines(value) {
					if strings.Contains(o.text, strings.TrimSpace(line)) {
						t.Errorf("Expected no value of %s, got:\n%s", setting, o.text)
					}
				}
			}
		})
	}
	for setting, change := range settings {
		if setting == "api.listen" {
			continue
		}
		for _, value := range []string{"/missing/file", "./missing", "../missing", "~/missing"} {
			s := newSetup(t)
			change(s, strconv.Quote(value))
			if o := s.run(); o.problems != 1 || !strings.Contains(o.text, value) || !strings.Contains(o.text, setting) {
				t.Errorf("Expected a problem with %s and %s, got:\n%s", setting, value, o.text)
			}
		}
	}
}

// The words before a path must not make it look like a secret.
func TestConfiguration_UsualPathsArePrinted(t *testing.T) {
	notRoot(t)
	for setting, name := range map[string]string{
		"gitea.token_path": "gitea-token", "github.private_key_path": "github-app.pem", "api.tls.cert_file": "server.crt",
		"api.tls.key_file": "server.key", "instance.user_data": "gitea-token.yaml", "instance.setup_script": "setup.sh",
	} {
		for _, exists := range []bool{false, true} {
			s := newSetup(t)
			path := "/etc/arvm-missing/" + name
			if exists {
				path = s.write(filepath.Join(s.home, name), "", 0)
			}
			switch setting {
			case "gitea.token_path":
				s.gitea(200, "", "token_path: "+path)
			case "github.private_key_path":
				s.app = "  private_key_path: " + path + "\n"
			case "api.tls.cert_file":
				s.rest = "api: {tls: {enabled: true, cert_file: " + path + ", key_file: " + path + "}}\n"
			case "api.tls.key_file":
				cert, _ := certificate(t)
				s.rest = "api: {tls: {enabled: true, cert_file: " + s.write(filepath.Join(s.home, "c"), cert, 0o600) + ", key_file: " + path + "}}\n"
			default:
				s.pools = "  - {name: p1, backend: local, labels: [linux], instance: {image: x, " + strings.TrimPrefix(setting, "instance.") + ": " + path + "}}\n"
			}
			o := s.run()
			i := slices.IndexFunc(o.lines, func(l line) bool { return l.status == "problem" })
			if o.problems != 1 || i < 0 || !strings.Contains(o.lines[i].text, setting) || !strings.Contains(o.lines[i].text, path) {
				t.Errorf("Expected a problem with %s and %s, got:\n%s", setting, path, o.text)
			}
		}
	}
}

// Files that can be read, but have something else in them.
func TestConfiguration_WrongCertificate(t *testing.T) {
	good, key := certificate(t)
	for name, contents := range map[string][2]string{"certificate": {"hunter2", key}, "key": {good, "hunter2"}} {
		s := newSetup(t)
		certFile := s.write(filepath.Join(s.home, "server.crt"), contents[0], 0o600)
		keyFile := s.write(filepath.Join(s.home, "server.key"), contents[1], 0o600)
		s.rest = "api: {tls: {enabled: true, cert_file: " + certFile + ", key_file: " + keyFile + "}}\n"
		o := s.run()
		o.expect(Problem, "configuration", "api.tls.cert_file ("+certFile+")", "api.tls.key_file ("+keyFile+")")
		if strings.Contains(o.text, "hunter2") {
			t.Errorf("%s: expected no contents, got:\n%s", name, o.text)
		}
	}
}

func TestConfiguration_FilesOfPools(t *testing.T) {
	for _, setting := range []string{"user_data", "setup_script"} {
		s := newSetup(t)
		t.Chdir(s.home)
		pipe := filepath.Join(s.home, "pipe")
		if err := syscall.Mkfifo(pipe, 0o600); err != nil {
			t.Fatal(err)
		}
		for value, printed := range map[string]bool{
			giteaToken: false, "hunter2": false, "docker pull node:24": false, "/missing.sh": true, pipe: true,
		} {
			s.pools = "  - {name: p1, backend: local, labels: [linux], instance: {image: x, " + setting + ": '" + value + "'}}\n"
			o := s.run()
			l := o.expect(Problem, "configuration", "instance."+setting+" of pool p1", "Correct the path or the file")
			if strings.Contains(o.text, value) != printed || strings.Contains(l.text, "is not the path of a file") == printed {
				t.Errorf("Expected %q to be printed: %t, got:\n%s", value, printed, o.text)
			}
		}
	}
}

// Values that are not a path are hidden everywhere.
func TestAddConfigSecrets(t *testing.T) {
	d := &doctor{Options: Options{Printable: func(s string) string { return s }}}
	cfg := &config.Config{Pools: []config.PoolConfig{
		{Instance: config.InstanceConfig{UserData: "password: user-data", SetupScript: "#!/bin/sh\necho setup-script\n"}},
		{Instance: config.InstanceConfig{UserData: giteaToken, SetupScript: "/etc/arvm/setup.sh"}},
	}}
	d.addConfigSecrets(cfg)
	for text, want := range map[string]string{
		"a password: user-data b": "a " + hide.Hidden + " b",
		"a echo setup-script b":   "a " + hide.Hidden + " b",
		"a " + giteaToken + " b":  "a " + hide.Hidden + " b",
		"open /etc/arvm/setup.sh": "open /etc/arvm/setup.sh",
	} {
		if got := d.clean(text); got != want {
			t.Errorf("Expected %q, got %q", want, got)
		}
	}
}

// Such a value can be a password that was set by mistake.
func TestConfiguration_ListenIsNoAddress(t *testing.T) {
	for _, value := range []string{"hunter2", "admin:hunter2", "a:hunter2:80", "hunter2:99999", "'[hunter2:80'"} {
		s := newSetup(t)
		s.rest = "api: {listen: " + value + "}\n"
		o := s.run()
		o.expect(Problem, "configuration", "api.listen is not an address with a known port")
		if strings.Contains(o.text, "hunter2") {
			t.Errorf("Expected no value in:\n%s", o.text)
		}
	}
}

func TestConfiguration_KeptMachines(t *testing.T) {
	s := newSetup(t)
	s.pools = "  - {name: p1, backend: local, labels: [linux], max_runners: 1, keep_failed: 30m, instance: {image: x}}\n"
	o := s.run()
	o.only("configuration")
	found := o.find("configuration")
	if len(found) != 2 || found[0].status != "ok" || found[1].status != "warning" ||
		!strings.Contains(found[1].text, `pool "p1" runs no jobs`) || !strings.Contains(found[1].fix, "#keep-the-machine-of-a-failed-job") {
		t.Errorf("Expected a line and a warning, got:\n%s", o.text)
	}
	if o.problems != 0 {
		t.Errorf("Expected no problem, got %d", o.problems)
	}
}

func TestCredentialFix(t *testing.T) {
	const guide = "systemd.md#run-a-command-that-needs-the-key"
	for _, tt := range []struct {
		path string
		err  error
		want bool
	}{
		{"/run/credentials/arvm.service/config.yaml", fs.ErrPermission, true},
		{"/run/credentials/arvm.service/config.yaml", fs.ErrNotExist, true},
		{"/run/credentials/../../etc/arvm/config.yaml", fs.ErrPermission, false},
		{"/etc/arvm/config.yaml", fs.ErrPermission, false},
	} {
		err := fmt.Errorf("failed to read config file: %w", &fs.PathError{Op: "open", Path: tt.path, Err: tt.err})
		if got := credentialFix(err); strings.Contains(got, guide) != tt.want || !tt.want && got != "" {
			t.Errorf("Expected advice for %s (%v): %v, got %q", tt.path, tt.err, tt.want, got)
		}
		// The check of the configuration gives it instead of another user or --config
		d := &doctor{Options: Options{Load: func() (*config.Config, string, error) { return nil, tt.path, err }}}
		d.setDefaults()
		if results := d.configuration(t.Context()); len(results) != 1 || strings.Contains(results[0].Fix, guide) != tt.want {
			t.Errorf("Expected advice for %s (%v): %v, got %+v", tt.path, tt.err, tt.want, results)
		}
	}
	// The same for the files of settings
	path := "/run/credentials/arvm.service/key"
	d := &doctor{Options: Options{}}
	d.setDefaults()
	for _, setting := range []string{"github.private_key_path", "gitea.token_path"} {
		result := d.unreadable(setting, path, fmt.Errorf("failed to read: %w", &fs.PathError{Op: "open", Path: path, Err: fs.ErrPermission}))
		if !strings.Contains(result.Text, setting+": "+path) || !strings.Contains(result.Fix, guide) {
			t.Errorf("Expected advice for %s, got %+v", setting, result)
		}
	}
	if got := credentialFix(fs.ErrPermission); got != "" {
		t.Errorf("Expected no advice for an error without a path, got %q", got)
	}
}

// The address of the webhook is a secret, also in what a tool prints.
func TestConfiguration_Webhook(t *testing.T) {
	const address = "https://hooks.example.com/services/T000/XXXX"
	s := newSetup(t)
	s.rest += "notifications: {webhook_url: '" + address + "'}\n"
	s.tool("docker", "echo 'cannot reach "+address+"' >&2; exit 1")
	if o := s.run(); strings.Contains(o.text, "XXXX") || !strings.Contains(o.text, "cannot reach") {
		t.Errorf("Expected the error without the address, got:\n%s", o.text)
	}
}

func TestConfiguration_WebhookWithoutTLS(t *testing.T) {
	for address, warned := range map[string]bool{
		"http://hooks.example.com/XXXX":  true,
		"http://localhost:8080/XXXX":     false,
		"https://hooks.example.com/XXXX": false,
	} {
		s := newSetup(t)
		s.rest += "notifications: {webhook_url: '" + address + "'}\n"
		o := s.run()
		found := o.find("configuration")
		if want := map[bool]int{false: 1, true: 2}[warned]; len(found) != want || strings.Contains(o.text, "XXXX") {
			t.Fatalf("Expected %d lines without the address, got:\n%s", want, o.text)
		}
		if warned && (found[1].status != "warning" || !strings.Contains(found[1].text, "http://") || !strings.Contains(found[1].fix, "notifications.md")) {
			t.Errorf("Expected a warning, got:\n%s", o.text)
		}
	}
}
