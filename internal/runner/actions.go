package runner

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const (
	// actionsPath is the directory with the copied actions in an instance, and
	// actionsVariable tells GitHub's runner to look there.
	actionsPath     = "/opt/arvm/actions"
	actionsVariable = "ACTIONS_RUNNER_ACTION_ARCHIVE_CACHE"

	// actionInterval is the time between lookups of an action. After a failure, it is
	// downloadRetry, and doubles with each further one up to maxActionRetry.
	actionInterval = 24 * time.Hour
	maxActionRetry = 6 * time.Hour
	// actionCopyLimit limits copying the actions into an instance.
	actionCopyLimit = time.Minute
	// maxAction limits an archive, maxUnpacked what is in it, and maxRefs a list of tags
	// and branches.
	maxAction   = 200 << 20
	maxUnpacked = 4 << 30
	maxRefs     = 64 << 20
)

var (
	commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	// actionFile matches the files that arvm makes in its directory, also incomplete ones.
	actionFile = regexp.MustCompile(`^[A-Za-z0-9._-]+_[0-9a-f]{40}\.tar\.gz(\.[0-9]+\.part)?$`)
	// archivePath matches the path of an archive, with the repository as GitHub spells it.
	archivePath = regexp.MustCompile(`^/([A-Za-z0-9_-]+)/([A-Za-z0-9._-]+)/tar\.gz/([0-9a-f]{40})$`)
)

// copyActionsScript unpacks the tar archive that it reads from stdin. The files only get
// their final place if all arrived, and else are deleted.
const copyActionsScript = `#!/bin/bash
set -e
DIR=` + actionsPath + `
trap 'rm -rf "$DIR.part"' EXIT
mkdir -p "${DIR%/*}"
chmod 0755 "${DIR%/*}"
rm -rf "$DIR" "$DIR.part"
mkdir "$DIR.part"
chmod 0755 "$DIR.part"
tar -xpf - --no-same-owner -C "$DIR.part"
mv "$DIR.part" "$DIR"
`

// actionCache keeps the archives of public actions on arvm's host. Only arvm fills it.
// GitHub has no checksums for them, so arvm remembers those of its downloads, and
// downloads all of them again after a restart.
type actionCache struct {
	fetcher

	mu      sync.Mutex
	entries []*cachedAction
	sums    map[string]string // Checksums by the name of the file
}

type cachedAction struct {
	config.CachedAction
	commit, file string // Of the last download, or empty
	next         time.Time
	failures     int // Since the last success
}

// newActionCache returns nil if there is nothing to keep, or no data directory for it.
func newActionCache(dataDir string, actions []config.CachedAction) *actionCache {
	if dataDir == "" || len(actions) == 0 {
		return nil
	}
	c := &actionCache{
		fetcher: newFetcher(filepath.Join(dataDir, "actions"), func(to *url.URL) bool {
			return to.Host == "github.com" || to.Host == "codeload.github.com"
		}),
		sums: make(map[string]string),
	}
	for _, a := range actions {
		c.entries = append(c.entries, &cachedAction{CachedAction: a})
	}
	return c
}

// prepareActions deletes the files of an earlier start. Without a directory that arvm can
// use, it keeps no actions. No runner may be created yet.
func (m *Manager) prepareActions() {
	if m.actions == nil {
		return
	}
	if err := m.actions.prepare(); err != nil {
		m.log.Warn().Err(err).Msg("Cannot keep the actions of global.cached_actions, so jobs download them")
		m.actions = nil
	}
}

func (c *actionCache) prepare() error {
	// arvm does not create its data directory for this
	if err := os.Mkdir(c.dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if info, err := os.Lstat(c.dir); err != nil {
		return err
	} else if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", c.dir)
	}
	probe, err := os.CreateTemp(c.dir, "probe.*"+partSuffix)
	if err != nil {
		return err
	}
	_ = probe.Close()
	if err := os.Remove(probe.Name()); err != nil {
		return err
	}
	return c.clean()
}

// clean deletes the files that no entry needs. Other files are not arvm's.
func (c *actionCache) clean() error {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var failed error
	for _, entry := range entries {
		name := entry.Name()
		if _, needed := c.sums[name]; needed || !actionFile.MatchString(name) || !entry.Type().IsRegular() {
			continue
		}
		failed = errors.Join(failed, os.Remove(filepath.Join(c.dir, name)))
	}
	return failed
}

// actionLoop downloads the actions, and looks for new commits.
func (m *Manager) actionLoop(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-m.stopCh:
			cancel()
		case <-ctx.Done():
		}
	}()

	timer := time.NewTimer(0)
	defer timer.Stop()
	warned := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if local, unknown := m.hasLocalActions(ctx); !local {
			if !unknown && !warned {
				warned = true
				m.log.Warn().Msg("global.cached_actions has no effect, since no pool for GitHub has a backend on this host")
			}
			timer.Reset(downloadRetry)
			continue
		}
		timer.Reset(m.updateActions(ctx))
	}
}

// hasLocalActions reports whether a pool can use the actions, or whether that is unknown
// since a backend does not work.
func (m *Manager) hasLocalActions(ctx context.Context) (local, unknown bool) {
	for _, p := range m.poolMgr.Snapshot() {
		if p.Config.Provider == config.ProviderGitea {
			continue
		}
		b, err := m.backends.Get(p.Config.Backend)
		if err != nil {
			unknown = true
		} else if onThisHost(ctx, b) {
			return true, false
		}
	}
	return false, unknown || ctx.Err() != nil
}

// onThisHost reports whether the instances of a backend run on arvm's host.
func onThisHost(ctx context.Context, b types.Backend) bool {
	local, ok := b.(types.LocalInstances)
	return ok && local.OnThisHost(ctx)
}

// updateActions updates the entries that are due, and returns the time until the next one.
func (m *Manager) updateActions(ctx context.Context) time.Duration {
	c := m.actions
	for _, a := range c.entries {
		c.mu.Lock()
		due := !m.now().Before(a.next)
		c.mu.Unlock()
		if !due {
			continue
		}
		loaded, err := c.update(ctx, a)
		if ctx.Err() != nil {
			return actionInterval
		}
		c.mu.Lock()
		if err != nil {
			if a.failures == 0 {
				m.log.Warn().Str("action", a.String()).Str("reason", shorten(cleanOutput(err.Error()))).
					Msg("Failed to update an action of global.cached_actions, so jobs may download it until that works")
			}
			a.next = m.now().Add(actionRetry(a.failures))
			a.failures++
		} else {
			if loaded {
				m.log.Info().Str("action", a.String()).Str("commit", a.commit).Msg("Downloaded an action")
			}
			a.next, a.failures = m.now().Add(actionInterval), 0
		}
		c.mu.Unlock()
	}
	if err := c.clean(); err != nil {
		m.log.Warn().Err(err).Msg("Failed to delete actions that are not needed anymore")
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	// A copy can find a changed file at any time, which is then due after downloadRetry
	wait := downloadRetry
	for _, a := range c.entries {
		wait = min(wait, a.next.Sub(m.now()))
	}
	return max(wait, time.Second)
}

// actionRetry returns the time until the next attempt after a number of earlier failures.
func actionRetry(failures int) time.Duration {
	wait := downloadRetry
	for range failures {
		if wait *= 2; wait >= maxActionRetry {
			return maxActionRetry
		}
	}
	return wait
}

// update finds the commit of an action and downloads it if it is a new one. It is only
// called by one goroutine. An error leaves the last file in place.
func (c *actionCache) update(ctx context.Context, a *cachedAction) (loaded bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, downloadLimit)
	defer cancel()
	commit := strings.ToLower(a.Reference)
	if !commitPattern.MatchString(commit) {
		if commit, err = c.findCommit(ctx, a.CachedAction); err != nil {
			return false, err
		}
	}

	// Tags such as v5 and v5.0.1 can have the same commit
	c.mu.Lock()
	for _, other := range c.entries {
		if other.file != "" && other.commit == commit && strings.EqualFold(other.Repository, a.Repository) {
			c.use(a, commit, other.file, c.sums[other.file])
			c.mu.Unlock()
			return false, nil
		}
	}
	c.mu.Unlock()

	file, sum, err := c.load(ctx, a.Repository, commit)
	if err != nil {
		return false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.use(a, commit, file, sum)
	return true, nil
}

// use gives an entry a file, and forgets files that no entry has anymore. The caller
// holds the mutex.
func (c *actionCache) use(a *cachedAction, commit, file, sum string) {
	a.commit, a.file = commit, file
	c.sums[file] = sum
	for name := range c.sums {
		if !slices.ContainsFunc(c.entries, func(e *cachedAction) bool { return e.file == name }) {
			delete(c.sums, name)
		}
	}
}

// findCommit looks a tag or branch up as git does, which needs no token and does not count
// as a request to GitHub's API.
func (c *actionCache) findCommit(ctx context.Context, a config.CachedAction) (string, error) {
	resp, err := c.request(ctx, "https://github.com/"+a.Repository+"/info/refs?service=git-upload-pack")
	if err != nil {
		return "", missing(err, "the repository does not exist or is private")
	}
	defer func() { _ = resp.Body.Close() }()
	refs, err := readRefs(io.LimitReader(resp.Body, maxRefs), "refs/tags/"+a.Reference, "refs/tags/"+a.Reference+"^{}", "refs/heads/"+a.Reference)
	if err != nil {
		return "", fmt.Errorf("failed to read the tags and branches: %w", err)
	}
	tag, branch := refs[0], refs[2]
	if refs[1] != "" { // What an annotated tag points to
		tag = refs[1]
	}
	switch {
	case tag == "" && branch == "":
		return "", errors.New("the repository has no such tag or branch")
	case tag != "" && branch != "" && tag != branch:
		return "", fmt.Errorf("the repository has a tag and a branch with this name. List the commit instead, which is %s for the tag and %s for the branch", tag, branch)
	case tag != "":
		return tag, nil
	}
	return branch, nil
}

// missing explains an answer that a repository is not there.
func missing(err error, text string) error {
	if answer, ok := errors.AsType[statusError](err); ok && (answer.status == http.StatusUnauthorized || answer.status == http.StatusNotFound) {
		return fmt.Errorf("%s: %w", text, err)
	}
	return err
}

// readRefs returns the commits of the names in the answer of a git server, which has lines
// that start with their length. Those of missing names are empty.
func readRefs(r io.Reader, names ...string) ([]string, error) {
	commits := make([]string, len(names))
	reader := bufio.NewReader(r)
	header := make([]byte, 4)
	for sections := 0; sections < 2; { // The first one only names the service
		if _, err := io.ReadFull(reader, header); err != nil {
			return nil, fmt.Errorf("the list is incomplete: %w", err)
		}
		size, err := strconv.ParseUint(string(header), 16, 16)
		if err != nil || size > 0 && size < 4 {
			return nil, errors.New("the answer is not a list of tags and branches")
		}
		if size == 0 {
			sections++
			continue
		}
		line := make([]byte, size-4)
		if _, err := io.ReadFull(reader, line); err != nil {
			return nil, fmt.Errorf("the list is incomplete: %w", err)
		}
		text, _, _ := strings.Cut(strings.TrimSuffix(string(line), "\n"), "\x00")
		commit, name, _ := strings.Cut(text, " ")
		if i := slices.Index(names, name); i >= 0 && commitPattern.MatchString(commit) {
			commits[i] = commit
		}
	}
	return commits, nil
}

// load downloads the archive of a commit. The name of the file has the repository as
// GitHub spells it, since the runner looks for that.
func (c *actionCache) load(ctx context.Context, repository, commit string) (file, sum string, err error) {
	resp, err := c.request(ctx, "https://github.com/"+repository+"/archive/"+commit+".tar.gz")
	if err != nil {
		return "", "", missing(err, "the repository or commit does not exist, or the repository is private")
	}
	at := resp.Request.URL
	parts := archivePath.FindStringSubmatch(at.Path)
	if at.Host != "codeload.github.com" || parts == nil || parts[3] != commit {
		_ = resp.Body.Close()
		return "", "", fmt.Errorf("GitHub led to an unexpected address on %s", at.Host)
	}
	if found := parts[1] + "/" + parts[2]; !strings.EqualFold(found, repository) {
		_ = resp.Body.Close()
		return "", "", fmt.Errorf("the repository is %s now. List it with that name", found)
	}
	file = parts[1] + "_" + parts[2] + "_" + commit + ".tar.gz"
	sum, err = c.save(resp, filepath.Join(c.dir, file), maxAction, func(part *os.File, _ string) error {
		if err := checkArchive(part, commit); err != nil {
			return fmt.Errorf("the download is not a complete archive of the commit: %w", err)
		}
		return nil
	})
	return file, sum, err
}

// checkArchive reads a whole archive. A damaged one, or one without exactly one directory
// at the top, would make each job fail that uses it.
func checkArchive(file *os.File, commit string) error {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	unzipped, err := gzip.NewReader(bufio.NewReader(file))
	if err != nil {
		return err
	}
	limited := io.LimitReader(unzipped, maxUnpacked)
	archive := tar.NewReader(limited)
	top := ""
	for {
		header, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if header.Typeflag == tar.TypeXGlobalHeader {
			// git writes the commit here
			if got := header.PAXRecords["comment"]; got != "" && got != commit {
				return errors.New("it is for another commit")
			}
			continue
		}
		dir, _, ok := strings.Cut(header.Name, "/")
		if !ok || dir == "" || dir == "." || dir == ".." || top != "" && dir != top {
			return errors.New("it does not have exactly one directory at the top")
		}
		top = dir
	}
	if top == "" {
		return errors.New("it is empty")
	}
	_, err = io.Copy(io.Discard, limited) // The checksum is at the end
	return err
}

// errChanged means that something other than arvm wrote to a file.
var errChanged = errors.New("it is not as it was downloaded")

// openAction is a file to copy.
type openAction struct {
	name, sum string
	file      *os.File
	size      int64
}

// copyActions copies the actions into an instance and reports whether that worked. If not,
// the job downloads them, so it only logs why.
func (m *Manager) copyActions(ctx context.Context, b types.Backend, instanceID, id string, p config.PoolConfig) bool {
	if _, own := p.Instance.Env[actionsVariable]; m.actions == nil || own || p.Provider == config.ProviderGitea || !onThisHost(ctx, b) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, actionCopyLimit)
	defer cancel()
	files := m.openActions()
	defer func() {
		for _, f := range files {
			_ = f.file.Close()
		}
	}()
	if len(files) == 0 {
		return false
	}

	reader, writer := io.Pipe()
	sent := make(chan error, 1)
	go func() {
		err := writeActions(writer, files)
		_ = writer.CloseWithError(err)
		sent <- err
	}()
	result, err := b.Exec(ctx, instanceID, []string{"bash", "-c", copyActionsScript}, reader)
	_ = reader.Close() // The script may have ended early
	sendErr := <-sent
	switch {
	case err != nil:
	case result.ExitCode != 0:
		err = fmt.Errorf("exit code %d: %s", result.ExitCode, result.Stderr)
	default:
		err = sendErr
	}
	if err != nil {
		m.log.Warn().Str("runner", id).Str("reason", shorten(cleanOutput(err.Error()))).
			Msg("Failed to copy the actions of global.cached_actions, so the job downloads them")
		return false
	}
	return true
}

// openActions opens the files that are as they were downloaded. The others are downloaded
// again later.
func (m *Manager) openActions() []openAction {
	c := m.actions
	c.mu.Lock()
	sums := maps.Clone(c.sums)
	c.mu.Unlock()
	var files []openAction
	for _, name := range slices.Sorted(maps.Keys(sums)) {
		f, err := openUnchanged(filepath.Join(c.dir, name), sums[name])
		if err != nil {
			if c.drop(name, m.now()) {
				m.log.Warn().Str("file", name).Str("reason", err.Error()).
					Msg("A file of global.cached_actions changed, so arvm downloads it again in some minutes")
			}
			continue
		}
		f.name = name
		files = append(files, f)
	}
	return files
}

func openUnchanged(path, sum string) (openAction, error) {
	file, err := openDownload(path)
	if err != nil {
		return openAction{}, err
	}
	hash := sha256.New()
	size, err := io.Copy(hash, file)
	if err == nil && hex.EncodeToString(hash.Sum(nil)) != sum {
		err = errChanged
	}
	if err == nil {
		_, err = file.Seek(0, io.SeekStart)
	}
	if err != nil {
		_ = file.Close()
		return openAction{}, err
	}
	return openAction{sum: sum, file: file, size: size}, nil
}

// drop forgets a file, and reports whether an entry still had it.
func (c *actionCache) drop(name string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.sums, name)
	found := false
	for _, a := range c.entries {
		if a.file == name {
			a.commit, a.file, a.next = "", "", now.Add(downloadRetry)
			found = true
		}
	}
	return found
}

// writeActions writes a tar archive with the files where GitHub's runner looks for them.
func writeActions(w io.Writer, files []openAction) error {
	archive := tar.NewWriter(w)
	last := ""
	for _, f := range files {
		split := len(f.name) - len("_.tar.gz") - 40
		dir, name := f.name[:split], f.name[split+1:]
		if dir != last {
			if err := archive.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: dir + "/", Mode: 0o755}); err != nil {
				return err
			}
			last = dir
		}
		if err := archive.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: dir + "/" + name, Mode: 0o644, Size: f.size}); err != nil {
			return err
		}
		hash := sha256.New()
		if _, err := io.CopyN(io.MultiWriter(archive, hash), f.file, f.size); err != nil {
			return err
		}
		if hex.EncodeToString(hash.Sum(nil)) != f.sum {
			return errChanged // Without the end of the archive
		}
	}
	return archive.Close()
}
