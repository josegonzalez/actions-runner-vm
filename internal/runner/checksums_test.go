package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func TestInstallScript_Checksum(t *testing.T) {
	sum := func(content string) string {
		s := sha256.Sum256([]byte(content))
		return hex.EncodeToString(s[:])
	}
	right, wrong := sum("an archive\n"), sum("something else\n")
	const message = "the download of the Actions runner has a wrong checksum: expected "
	for _, tt := range []struct {
		name, sums, uname, stderr string // stderr is the start of what is printed there
		downloads                 int
	}{
		{"right", "arm64:" + wrong + " x64:" + right, "x86_64", "", 1},
		{"right for arm64", "arm64:" + right + " x64:" + wrong, "aarch64", "", 1},
		{"wrong", "arm64:" + right + " x64:" + wrong, "x86_64", message + wrong + ", got " + right, 1},
		{"contradiction", "x64:" + right + "," + wrong, "x86_64", message, 1},
		{"not known", "arm64:" + wrong + " x64:", "x86_64", "", 1},
		{"last one not known", "x64: arm64:" + wrong, "x86_64", "", 1},
		{"none known", "", "armv7l", "", 1},
		{"no build", "arm64:" + right + " x64:" + right, "armv7l", "GitHub has no build of Actions runner 9.9.9 for armv7l\n", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			it := newInstallTest(t)
			dir := filepath.Join(it.home, "actions-runner")
			writeRunner(t, dir, "echo 9.9.8")
			writeScript(t, filepath.Join(dir, "bin/old"), "")
			sha256sum, err := exec.LookPath("sha256sum")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(sha256sum, filepath.Join(it.bin, "sha256sum")); err != nil {
				t.Fatal(err)
			}
			it.command(t, "uname", "echo "+tt.uname)
			it.command(t, "curl", `echo "$PWD $*" >>"`+filepath.Dir(it.bin)+`/downloads"; echo an archive >"$3"`)
			it.command(t, "tar", `[ -s "$2" ] && cp -R "`+it.download+`/." .`)
			downloads, _, stderr, err := it.run(t, "", "", tt.sums)
			if (err != nil) != (tt.stderr != "") || !strings.HasPrefix(stderr, tt.stderr) || tt.stderr == "" && stderr != "" {
				t.Errorf("Expected %q on stderr, got %q, %v", tt.stderr, stderr, err)
			}
			if wanted := strings.Contains(tt.name, "known"); it.unchecked != wanted {
				t.Errorf("Expected the script to say that nothing was checked: %v", wanted)
			}
			if len(downloads) != tt.downloads {
				t.Errorf("Expected %d downloads, got %v", tt.downloads, downloads)
			}
			for _, download := range downloads {
				if !strings.HasSuffix(download, " --proto =https") {
					t.Errorf("Expected only HTTPS, got %s", download)
				}
			}
			// Nothing changes before the check
			if exists(t, filepath.Join(dir, "bin/old")) != (tt.stderr != "") {
				t.Errorf("Expected the old runner to stay only after an error")
			}
			if left, err := filepath.Glob(filepath.Join(dir, "*.tar.gz")); err != nil || len(left) != 0 {
				t.Errorf("Expected no archive, got %v, %v", left, err)
			}
		})
	}
}

// A failure at any step must not leave the archive.
func TestInstallScript_DeletesArchive(t *testing.T) {
	for name, command := range map[string]string{"curl": `echo part >"$3"; exit 18`, "tar": "exit 2"} {
		it := newInstallTest(t)
		it.command(t, "curl", `echo an archive >"$3"`)
		it.command(t, name, command)
		if _, _, _, err := it.run(t); err == nil {
			t.Errorf("Expected an error if %s fails", name)
		}
		if left, err := os.ReadDir(filepath.Join(it.root, "actions-runner")); err != nil || len(left) != 0 {
			t.Errorf("Expected nothing after %s failed, got %v, %v", name, left, err)
		}
	}
}

// The image is wrong, which should not take a download to find out.
func TestInstallScript_NoSHA256Sum(t *testing.T) {
	it := newInstallTest(t)
	downloads, _, stderr, err := it.run(t, "", "", "x64:"+strings.Repeat("a", 64))
	if err == nil || len(downloads) != 0 || !strings.HasPrefix(stderr, "sha256sum is missing in this image") {
		t.Errorf("Expected an error before the download, got %q, %v after %v", stderr, err, downloads)
	}
	// Without a checksum, nothing needs it
	if _, _, _, err := it.run(t); err != nil || !it.unchecked {
		t.Errorf("Expected a runner that was not checked, got %v, %v", it.unchecked, err)
	}
}

// Something that is already there, such as a link, must not get the download.
func TestInstallScript_OldArchive(t *testing.T) {
	it := newInstallTest(t)
	target := filepath.Join(it.root, "target")
	if err := os.Mkdir(filepath.Join(it.root, "actions-runner"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(it.root, "actions-runner/actions-runner-linux-x64-9.9.9.tar.gz")); err != nil {
		t.Fatal(err)
	}
	it.command(t, "curl", `echo an archive >"$3"`)
	if _, _, stderr, err := it.run(t); err != nil || exists(t, target) {
		t.Errorf("Expected a new file for the download, got %q, %v", stderr, err)
	}
}

// lookup is a manager whose lookups of checksums get answers in turn.
type lookup struct {
	m     *Manager
	logs  *syncBuffer
	count atomic.Int32
}

func newLookup(ask func(ctx context.Context, n int32) (map[string]string, error)) *lookup {
	l := &lookup{logs: &syncBuffer{}}
	l.m = &Manager{ctx: context.Background(), runnerVersion: "9.9.9", now: time.Now, log: logging.NewWithOutput("info", l.logs)}
	l.m.lookUpChecksums = func(ctx context.Context, version string) (map[string]string, error) {
		if version != "9.9.9" {
			return nil, errors.New("wrong version")
		}
		return ask(ctx, l.count.Add(1))
	}
	return l
}

func (l *lookup) want(t *testing.T, want string, count, warnings int) {
	t.Helper()
	got, err := l.m.runnerChecksums(t.Context())
	if err != nil || got != want {
		t.Errorf("Expected %q, got %q, %v", want, got, err)
	}
	if n := int(l.count.Load()); n != count {
		t.Errorf("Expected %d lookups, got %d", count, n)
	}
	if n := strings.Count(l.logs.String(), "a download of it is not checked"); n != warnings {
		t.Errorf("Expected %d warnings, got:\n%s", warnings, l.logs.String())
	}
}

func TestRunnerChecksums_Retry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLookup(func(_ context.Context, n int32) (map[string]string, error) {
			if n < 3 {
				return nil, errors.New("GitHub answered with status 403")
			}
			return map[string]string{"x64": "a", "arm64": "b"}, nil
		})
		l.want(t, "", 1, 1)
		time.Sleep(checksumRetry - time.Second)
		l.want(t, "", 1, 1)
		time.Sleep(time.Second)
		l.want(t, "", 2, 1)
		time.Sleep(checksumRetry)
		l.want(t, "arm64:b x64:a", 3, 1)
		time.Sleep(24 * time.Hour)
		l.want(t, "arm64:b x64:a", 3, 1)
		if !strings.Contains(l.logs.String(), "status 403") || strings.Count(l.logs.String(), "is known now") != 1 {
			t.Errorf("Expected the reason and that it is over in the log, got:\n%s", l.logs.String())
		}
	})
}

// Without its own limit, runners would wait for minutes behind some firewalls.
func TestRunnerChecksums_Limit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLookup(func(ctx context.Context, _ int32) (map[string]string, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		start := time.Now()
		l.want(t, "", 1, 1)
		wantTook(t, start, 10*time.Second)
	})
}

// The lookup ends with the server, which says nothing about GitHub.
func TestRunnerChecksums_Stop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLookup(func(ctx context.Context, _ int32) (map[string]string, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		var stop context.CancelFunc
		l.m.ctx, stop = context.WithCancel(t.Context())
		time.AfterFunc(time.Second, stop)
		l.want(t, "", 1, 0)
		if l.logs.String() != "" {
			t.Errorf("Expected no message, got:\n%s", l.logs.String())
		}
	})
}

// An empty answer must not look like checksums, and another reason is said too.
func TestRunnerChecksums_Empty(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLookup(func(_ context.Context, n int32) (map[string]string, error) {
			if n == 1 {
				return map[string]string{}, nil
			}
			return map[string]string{"x64": ""}, nil
		})
		l.want(t, "", 1, 1)
		time.Sleep(checksumRetry)
		l.want(t, "x64:", 2, 2)
		l.want(t, "x64:", 2, 2)
		if logs := l.logs.String(); !strings.Contains(logs, "GitHub named no builds") || !strings.Contains(logs, "GitHub does not say it") {
			t.Errorf("Expected both reasons, got:\n%s", logs)
		}
	})
}

func TestRunnerChecksums_NotListed(t *testing.T) {
	l := newLookup(func(context.Context, int32) (map[string]string, error) {
		return map[string]string{"x64": "a", "arm64": ""}, nil
	})
	l.want(t, "arm64: x64:a", 1, 1)
	l.want(t, "arm64: x64:a", 1, 1)
}

// Several runners share a lookup, which does not end with the first one.
func TestRunnerChecksums_Shared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLookup(func(ctx context.Context, _ int32) (map[string]string, error) {
			select {
			case <-time.After(checksumLimit / 2):
				return map[string]string{"x64": "a"}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		first, cancel := context.WithCancel(t.Context())
		ended := make(chan error, 1)
		go func() {
			_, err := l.m.runnerChecksums(first)
			ended <- err
		}()
		synctest.Wait()
		var others sync.WaitGroup
		for range 5 {
			others.Go(func() { l.want(t, "x64:a", 1, 0) })
		}
		synctest.Wait()
		cancel()
		if err := <-ended; !errors.Is(err, context.Canceled) {
			t.Errorf("Expected the first runner to stop waiting, got %v", err)
		}
		others.Wait()
		if l.logs.String() != "" {
			t.Errorf("Expected no message without a failure, got:\n%s", l.logs.String())
		}
	})
}

// The script gets the checksums after the user, also if that is root.
func TestInstallRunner_Checksums(t *testing.T) {
	for _, tt := range []struct {
		user   string
		strict bool
		want   string
	}{
		{"runner", false, "9.9.9,,runner,x64:a"},
		{"runner", true, "9.9.9,strict,runner,x64:a"},
		{config.RootUser, false, "9.9.9,,,x64:a"},
		{config.RootUser, true, "9.9.9,strict,,x64:a"},
	} {
		for _, provider := range []string{config.ProviderGitHub, config.ProviderGitea} {
			l := newLookup(func(context.Context, int32) (map[string]string, error) { return map[string]string{"x64": "a"}, nil })
			l.m.giteaRunnerVersion = "9.9.9"
			b := &installBackend{}
			if err := l.m.installRunner(t.Context(), b, "i", l.m.software(provider), tt.user, "", false, tt.strict, func(string) {}); err != nil {
				t.Fatal(err)
			}
			want := tt.want
			if provider == config.ProviderGitea {
				// It gets its checksum itself
				want = strings.TrimSuffix(want, ",x64:a")
				if tt.user == config.RootUser {
					want = strings.TrimRight(want, ",")
				}
			}
			if got := strings.Join(b.args, ","); got != want || (l.count.Load() == 0) != (provider == config.ProviderGitea) {
				t.Errorf("Expected %s for %s, got %s after %d lookups", want, provider, got, l.count.Load())
			}
		}
	}
}

// installBackend keeps the arguments of the last script.
type installBackend struct {
	types.Backend
	args []string
}

func (b *installBackend) Exec(_ context.Context, _ string, cmd []string, _ io.Reader) (*types.ExecResult, error) {
	b.args = cmd[4:]
	return &types.ExecResult{}, nil
}
