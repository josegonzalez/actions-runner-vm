package runner

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/diskspace"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const (
	// downloadRetry is the time after a failed download in which instances download the
	// runner themselves.
	downloadRetry = 5 * time.Minute
	// downloadLimit limits a download, and downloadStall the time in which nothing arrives.
	// A download goes on for the next runner if it takes longer than a runner may wait.
	downloadLimit = 45 * time.Minute
	downloadStall = time.Minute
	// maxDownload is far more than any runner has.
	maxDownload = 1 << 30
	// downloadReserve is what must stay free on the disk, which can also have the database.
	downloadReserve = 1 << 30
	// partSuffix ends the names of files that are being downloaded.
	partSuffix = ".part"

	// These are the last argument of an install script. With askStep, it prints
	// downloadAnswer and the architecture instead of downloading the runner. With
	// inputStep, it reads the runner from its input. It exits with notStored if it could not
	// write that to its disk, and with notReceived if the checksum is wrong.
	askStep        = "ask"
	inputStep      = "input"
	downloadAnswer = "download "
	notStored      = 74
	notReceived    = 75
)

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// downloads keeps runners on arvm's host, so that not every instance downloads one. Users
// of the host may change the files, so each instance checks what it receives.
type downloads struct {
	fetcher

	mu    sync.Mutex
	files map[string]*download // By name
}

type download struct {
	sum      string        // Of the file, once that was downloaded or checked, or empty
	running  chan struct{} // Closed at the end of a download, or nil
	failedAt time.Time
	warned   bool // About failures since the last success
}

// fetcher downloads files into a directory.
type fetcher struct {
	dir    string
	client *http.Client
	free   func(dir string) (uint64, error)
}

// newFetcher returns a fetcher that follows a redirect if allowed says so.
func newFetcher(dir string, allowed func(to *url.URL) bool) fetcher {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true // The checksum is that of the file on the server
	return fetcher{
		dir: dir,
		client: &http.Client{Transport: transport, CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if r.URL.Scheme != "https" || len(via) >= 10 || !allowed(r.URL) {
				return errors.New("unexpected redirect")
			}
			return nil
		}},
		free: diskspace.Free,
	}
}

// newDownloads returns nil without a data directory. Nothing is kept then.
func newDownloads(dataDir string) *downloads {
	if dataDir == "" {
		return nil
	}
	return &downloads{
		fetcher: newFetcher(filepath.Join(dataDir, "runners"), func(*url.URL) bool { return true }),
		files:   make(map[string]*download),
	}
}

// file returns the name that arvm gives to a build.
func (sw software) file(arch string) string { return path.Base(sw.url(arch)) }

// cleanDownloads deletes the runners of other versions, and what is left of downloads
// that were interrupted. Without a data directory, nothing is kept. No runner may be
// created yet.
func (m *Manager) cleanDownloads() {
	if m.downloads == nil {
		return
	}
	if _, err := os.Stat(filepath.Dir(m.downloads.dir)); errors.Is(err, fs.ErrNotExist) {
		// The database can be elsewhere
		m.log.Info().Str("data_dir", filepath.Dir(m.downloads.dir)).Msg("The data directory does not exist, so every instance downloads the runner")
		m.downloads = nil
		return
	}
	entries, err := os.ReadDir(m.downloads.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		m.log.Warn().Err(err).Msg("Failed to look for downloaded runners that are not needed anymore")
		return
	}
	var keep []string
	for _, provider := range []string{config.ProviderGitHub, config.ProviderGitea} {
		sw := m.software(provider)
		for _, arch := range sw.archs {
			keep = append(keep, sw.file(arch))
		}
	}
	for _, entry := range entries {
		name := entry.Name()
		// Other files are not arvm's
		ours := strings.HasPrefix(name, "actions-runner-linux-") || strings.HasPrefix(name, "gitea-runner-")
		if !ours || slices.Contains(keep, name) || !entry.Type().IsRegular() {
			continue
		}
		if err := os.Remove(filepath.Join(m.downloads.dir, name)); err != nil {
			m.log.Warn().Err(err).Msg("Failed to delete a downloaded runner that is not needed anymore")
		}
	}
}

// installFromHost installs a runner that arvm keeps on this host. It returns false if the
// instance has to download the runner itself. args are those of the install script up to
// the checksums.
func (m *Manager) installFromHost(ctx context.Context, b types.Backend, instanceID string, sw software, args [4]string, logOutput func(output string)) (bool, error) {
	local, ok := b.(types.LocalInstances)
	if m.downloads == nil || sw.checked && args[3] == "" || !ok || !local.OnThisHost(ctx) {
		return false, ctx.Err()
	}
	result, err := m.runScript(ctx, b, instanceID, "install script", installCommand(sw, args, askStep), nil, logOutput)
	if err != nil {
		return false, err
	}
	lines := strings.Split(strings.TrimSpace(result.Stdout), "\n")
	arch, missing := strings.CutPrefix(lines[len(lines)-1], downloadAnswer)
	if !missing {
		logOutput(joinOutput(result.Stdout, result.Stderr))
		return true, nil
	}
	if !slices.Contains(sw.archs, arch) {
		return false, nil
	}
	sum := ""
	if sw.checked {
		_, sum, _ = strings.Cut(" "+args[3]+" ", " "+arch+":")
		sum, _, _ = strings.Cut(sum, " ")
		if !sha256Pattern.MatchString(sum) {
			return false, nil
		}
	}
	sum, err = m.hostFile(ctx, sw, arch, sum)
	if err != nil || sum == "" {
		return false, err
	}
	path := filepath.Join(m.downloads.dir, sw.file(arch))
	file, err := openDownload(path)
	if err != nil {
		m.dropDownload(sw.file(arch), err)
		return false, nil
	}
	defer func() { _ = file.Close() }()
	// With an empty input, the install script could wait forever. The reader keeps what it
	// has read, so the input is also not empty if the file is emptied from now on.
	input := bufio.NewReader(file)
	if _, err := input.Peek(1); err != nil {
		if errors.Is(err, io.EOF) {
			err = errors.New("it is empty")
		}
		m.dropDownload(sw.file(arch), err)
		return false, nil
	}
	args[3] = arch + ":" + sum
	result, err = m.runScript(ctx, b, instanceID, "install script", installCommand(sw, args, inputStep), input, logOutput)
	if err != nil {
		if result == nil || result.ExitCode != notReceived && result.ExitCode != notStored {
			return false, err
		}
		if result.ExitCode == notReceived {
			got, err := hashFile(path)
			if err == nil && got != sum {
				err = fmt.Errorf("it has a wrong checksum: expected %s, got %s", sum, got)
			}
			if err != nil {
				m.dropDownload(sw.file(arch), err)
				return false, nil
			}
		}
		m.log.Warn().Str("file", sw.file(arch)).Str("instance", instanceID).Str("reason", shorten(cleanOutput(err.Error()))).
			Msg("The runner did not arrive in an instance as it is on this host, so that instance downloads it")
		return false, nil
	}
	logOutput(joinOutput(result.Stdout, result.Stderr))
	return true, nil
}

// dropDownload is for a file on this host that is not as it should be. Its checksum is
// compared again before it is used the next time.
func (m *Manager) dropDownload(name string, reason error) {
	d := m.downloads
	d.mu.Lock()
	defer d.mu.Unlock()
	if f := d.files[name]; f != nil && f.running == nil {
		f.sum, f.failedAt = "", m.now()
	}
	m.log.Warn().Str("file", name).Err(reason).
		Msg("The downloaded runner on this host cannot be used, so instances download it for some minutes")
}

// hostFile returns the checksum of a build that is on this host, and downloads the build
// before if it is missing. Without a checksum, instances have to download it. want is the
// checksum that the file must have, or empty if the server of the file says it. All
// runners that need the file wait for one download, which does not end with the first of
// them. The caller is tracked by the wait group.
func (m *Manager) hostFile(ctx context.Context, sw software, arch, want string) (string, error) {
	d := m.downloads
	name := sw.file(arch)
	d.mu.Lock()
	f := d.files[name]
	if f == nil {
		f = &download{}
		d.files[name] = f
	}
	if f.sum == "" && f.running == nil && (f.failedAt.IsZero() || m.now().Sub(f.failedAt) >= downloadRetry) {
		f.running = make(chan struct{})
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			started := m.now()
			sum, loaded, err := d.get(m.ctx, sw.url(arch), name, want)
			d.mu.Lock()
			defer d.mu.Unlock()
			switch {
			case m.ctx.Err() != nil:
			case err != nil && !f.warned:
				f.warned = true
				m.log.Warn().Str("file", name).Str("reason", shorten(cleanOutput(err.Error()))).
					Msg("Failed to download the runner on this host, so instances download it until that works")
			case loaded:
				m.log.Info().Str("file", name).Dur("duration", m.now().Sub(started)).Msg("Downloaded the runner")
			}
			if err != nil {
				f.failedAt = m.now()
			} else {
				f.warned = false
			}
			f.sum = sum
			close(f.running)
			f.running = nil
		}()
	}
	running := f.running
	d.mu.Unlock()

	if running != nil {
		select {
		case <-running:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return f.sum, nil
}

// get returns the checksum of a file after it has checked it, and whether it had to
// download the file.
func (d *downloads) get(ctx context.Context, url, name, want string) (sum string, loaded bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, downloadLimit)
	defer cancel()
	if want == "" {
		if want, err = d.sum(ctx, url); err != nil {
			return "", false, fmt.Errorf("failed to get the checksum: %w", err)
		}
	}
	// arvm does not create its data directory for this
	if err := os.Mkdir(d.dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", false, err
	}
	file := filepath.Join(d.dir, name)
	if got, err := hashFile(file); err == nil && got == want {
		return want, false, nil
	}
	if err := d.load(ctx, url, file, want); err != nil {
		return "", false, err
	}
	return want, true, nil
}

// openDownload opens a file, but nothing else that someone put there, such as a link or a
// pipe.
func openDownload(path string) (*os.File, error) {
	return openRegular(path, syscall.O_NOFOLLOW)
}

func hashFile(path string) (string, error) {
	f, err := openDownload(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	return hashReader(f)
}

func hashReader(r io.Reader) (string, error) {
	hash := sha256.New()
	if _, err := io.Copy(hash, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// sum returns the checksum that the server has next to a file.
func (d *downloads) sum(ctx context.Context, url string) (string, error) {
	resp, err := d.request(ctx, url+".sha256")
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
	if err != nil {
		return "", err
	}
	sum, _, _ := strings.Cut(strings.TrimSpace(string(data)), " ")
	if !sha256Pattern.MatchString(sum) {
		return "", errors.New("the server did not answer with a checksum")
	}
	return sum, nil
}

// load downloads a file that must have a checksum.
func (d *downloads) load(ctx context.Context, url, file, want string) error {
	resp, err := d.request(ctx, url)
	if err != nil {
		return err
	}
	_, err = d.save(resp, file, maxDownload, func(_ *os.File, sum string) error {
		if sum != want {
			return fmt.Errorf("the download has a wrong checksum: expected %s, got %s for %s", want, sum, url)
		}
		return nil
	})
	return err
}

// save writes an answer of at most limit bytes to a temporary name, and only renames it
// if it is complete and check accepts it. It returns the checksum.
func (d *fetcher) save(resp *http.Response, file string, limit int64, check func(part *os.File, sum string) error) (sum string, err error) {
	defer func() { _ = resp.Body.Close() }()
	size := resp.ContentLength
	if size < 0 || size > limit {
		size = limit
	}
	free, err := d.free(d.dir)
	if err != nil {
		return "", fmt.Errorf("failed to read the free disk space: %w", err)
	}
	if need := uint64(size) + downloadReserve; free < need {
		return "", fmt.Errorf("only %d MB are free in %s, and arvm needs %d MB for this", free>>20, d.dir, need>>20)
	}

	part, err := os.CreateTemp(d.dir, filepath.Base(file)+".*"+partSuffix) // Only for this user
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			_ = part.Close()
			_ = os.Remove(part.Name())
		}
	}()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(part, hash), io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return "", fmt.Errorf("failed to download %s from %s: %w", filepath.Base(file), resp.Request.URL.Host, err)
	}
	if n > limit {
		return "", fmt.Errorf("%s is larger than %d MB", filepath.Base(file), limit>>20)
	}
	sum = hex.EncodeToString(hash.Sum(nil))
	if err := check(part, sum); err != nil {
		return "", err
	}
	if err := part.Close(); err != nil {
		return "", err
	}
	return sum, os.Rename(part.Name(), file)
}

// statusError is an answer other than 200.
type statusError struct {
	host   string
	status int
}

func (e statusError) Error() string {
	return fmt.Sprintf("%s answered with status %d", e.host, e.status)
}

// request returns the answer to a request. Reading its body fails if nothing arrives for
// a while.
func (d *fetcher) request(ctx context.Context, url string) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	timer := time.AfterFunc(downloadStall, func() {
		cancel(fmt.Errorf("nothing arrived for %s", downloadStall))
	})
	body := &stallReader{ctx: ctx, timer: timer, cancel: func() { timer.Stop(); cancel(nil) }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		body.cancel()
		return nil, err
	}
	client := *d.client
	client.Transport = checkedRedirects{client.Transport}
	resp, err := client.Do(req)
	if err != nil {
		err = body.reason(withoutAddress(err))
		body.cancel()
		return nil, err
	}
	body.body = resp.Body
	resp.Body = body
	if resp.StatusCode != http.StatusOK {
		_ = body.Close()
		return nil, statusError{resp.Request.URL.Host, resp.StatusCode}
	}
	return resp, nil
}

// withoutAddress leaves only the host of the address in an error of http.Client. A
// redirect can lead to an address with a signature or a password.
func withoutAddress(err error) error {
	failed, ok := errors.AsType[*url.Error](err)
	if !ok {
		return err
	}
	host := "the server"
	if at, parseErr := url.Parse(failed.URL); parseErr == nil {
		host = at.Host
	}
	return fmt.Errorf("the request to %s failed: %w", host, failed.Err)
}

// checkedRedirects refuses redirects to an invalid address, which http.Client would print.
type checkedRedirects struct{ next http.RoundTripper }

func (t checkedRedirects) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(r)
	if err != nil {
		return resp, err
	}
	if _, err := r.URL.Parse(resp.Header.Get("Location")); err != nil {
		_ = resp.Body.Close()
		return nil, errors.New("unexpected redirect to an invalid address")
	}
	return resp, nil
}

type stallReader struct {
	ctx    context.Context
	body   io.ReadCloser
	timer  *time.Timer
	cancel func()
}

func (r *stallReader) reason(err error) error {
	if r.ctx.Err() != nil {
		return context.Cause(r.ctx)
	}
	return err
}

func (r *stallReader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	if n > 0 {
		r.timer.Reset(downloadStall)
	}
	if err != nil && err != io.EOF {
		err = r.reason(err)
	}
	return n, err
}

func (r *stallReader) Close() error {
	r.cancel()
	return r.body.Close()
}
