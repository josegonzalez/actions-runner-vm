package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/cli"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// ErrNotFound means that a runner neither exists nor has logs.
var ErrNotFound = errors.New("runner not found")

// Log levels say where an entry comes from. store.LogLevelRunner is another.
const (
	logLevelSetup   = "setup"
	logLevelError   = "error"
	logLevelConsole = "console"
	// logLevelInstance has what the kernel or Docker says about the instance, and
	// logLevelDiag the own logs of a runner that was lost.
	logLevelInstance = "instance"
	logLevelDiag     = "diag"
	// logLevelLimit says that arvm stopped the job. jobWasStopped looks for it.
	logLevelLimit = "limit"
)

// maxLogBytes limits the size of each log entry. The end is kept.
const maxLogBytes = 256 << 10

// readLogScript prints a part of a file: first the position at which it starts,
// on a line of its own, and then the content. Its arguments are the file, the
// position to start at, and the most bytes to print. When there are more, it
// starts later.
const readLogScript = `[ -f "$1" ] || { echo "$2"; exit 0; }
size=$(wc -c <"$1") || exit 1
start=$2
if [ $((size - start)) -gt "$3" ]; then start=$((size - $3)); fi
echo "$start"
if [ "$size" -gt "$start" ]; then tail -c "+$((start + 1))" "$1" | head -c "$((size - start))"; fi
`

// output is a part of what the runner printed. Cleaning it does not
// change its length, so positions in the text match those in the instance.
type output struct {
	start int64 // Position of the text
	text  string
}

// from returns the part of the output after a position, and whether output
// between that position and the text is missing.
func (o output) from(position int64) (text string, cut bool) {
	if position <= o.start {
		return o.text, position < o.start
	}
	return o.text[min(position-o.start, int64(len(o.text))):], false
}

func (o output) end() int64 { return o.start + int64(len(o.text)) }

// hasOutput reports whether a runner may have been started in its instance.
func hasOutput(r *store.Runner) bool {
	return r != nil && r.InstanceID.String != "" && r.GitHubRunnerID.Valid
}

// readOutput reads the output of the Actions runner from its instance, starting
// at a position. Jobs can change the instance, so neither the answer nor that
// there is one can be trusted.
func (m *Manager) readOutput(ctx context.Context, r *store.Runner, position int64) (output, error) {
	// Deleting the runner forgets its JIT config
	secrets := m.secrets(r.ID)

	b, err := m.backends.Get(r.BackendType)
	if err != nil {
		return output{}, err
	}
	result, err := bounded(ctx, m.logTimeout, func(ctx context.Context) (*types.ExecResult, error) {
		return b.Exec(ctx, r.InstanceID.String, []string{
			"sh", "-c", readLogScript, "logs", runnerLogPath, strconv.FormatInt(position, 10), strconv.Itoa(maxLogBytes),
		}, nil)
	})
	if err != nil {
		return output{}, err
	}
	if result.ExitCode != 0 {
		return output{}, fmt.Errorf("exit code %d: %s", result.ExitCode, cleanOutput(result.Stderr, secrets...))
	}

	header, text, _ := strings.Cut(result.Stdout, "\n")
	start, err := strconv.ParseInt(header, 10, 64)
	if err != nil || start < position || start > 1<<50 || len(text) > maxLogBytes {
		return output{}, errors.New("unexpected answer from the instance")
	}

	return newOutput(text, start, position, secrets), nil
}

// newOutput returns text from an instance that begins at start, although it was
// wanted from position. It is safe to store and to print.
func newOutput(text string, start, position int64, secrets []string) output {
	o := output{start: start, text: cleanOutput(text, secrets...)}
	if start > position {
		// Starts within a line
		o.text = dropPartialLine(o.text)
		o.start += int64(len(text) - len(o.text))
	}
	return o
}

// saveConsole stores the console log of an instance, if its backend has one and
// it was not stored before.
func (m *Manager) saveConsole(ctx context.Context, r *store.Runner) {
	if r.InstanceID.String == "" {
		return
	}
	logs, err := m.store.ListRunnerLogs(r.ID, 0)
	if err != nil || slices.ContainsFunc(logs, func(l store.RunnerLog) bool { return l.Level == logLevelConsole }) {
		return
	}
	b, err := m.backends.Get(r.BackendType)
	if err != nil {
		return
	}
	text, err := bounded(ctx, m.logTimeout, func(ctx context.Context) (string, error) {
		logs, err := b.GetLogs(ctx, r.InstanceID.String, time.Time{})
		if err != nil {
			return "", err
		}
		defer logs.Close()

		// Backends that run a command already return only the end
		if file, ok := logs.(io.Seeker); ok {
			size, err := file.Seek(0, io.SeekEnd)
			if err != nil {
				return "", err
			}
			if _, err := file.Seek(max(0, size-cli.MaxOutput), io.SeekStart); err != nil {
				return "", err
			}
		}
		data, err := io.ReadAll(io.LimitReader(logs, cli.MaxOutput))
		return string(data), err
	})
	if err != nil {
		m.log.Warn().Err(err).Str("runner", r.ID).Msg("Failed to read the console log")
		return
	}
	m.addLog(r.ID, logLevelConsole, text)
}

// addLog stores the end of a text in the logs of a runner.
func (m *Manager) addLog(runnerID, level, text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	text = cleanOutput(text, m.secrets(runnerID)...)
	size := len(text)
	if size > maxLogBytes {
		text = dropPartialLine(text[size-maxLogBytes:])
	}
	if err := m.store.AddRunnerLog(runnerID, level, text, int64(size-len(text))); err != nil {
		m.log.Error().Err(err).Str("runner", runnerID).Msg("Failed to store runner log")
	}
}

// secrets returns the JIT config of a runner and its secret parts, if arvm was not
// restarted since.
func (m *Manager) secrets(runnerID string) []string {
	if v, ok := m.jitConfigs.Load(runnerID); ok {
		return v.(func() []string)()
	}
	return nil
}

// GetLogs returns the logs of a runner, or ErrNotFound. It reads the output of
// the Actions runner from the instance unless it has been saved.
func (m *Manager) GetLogs(ctx context.Context, id string) (string, error) {
	// Load the runner first. If it is gone by then, all its logs are stored.
	r, err := m.store.GetRunner(id)
	if err != nil {
		return "", err
	}
	logs, err := m.store.ListRunnerLogs(id, 0)
	if err != nil {
		return "", err
	}
	if r == nil && len(logs) == 0 {
		return "", ErrNotFound
	}

	live := ""
	if hasOutput(r) && !hasSavedOutput(logs) {
		o, readErr := m.readOutput(ctx, r, 0)
		if readErr != nil {
			// The instance may have been deleted since, after saving the output
			if logs, err = m.store.ListRunnerLogs(id, 0); err != nil {
				return "", err
			}
			if !hasSavedOutput(logs) {
				live = formatLines("[error] ", "failed to read the runner's output from its instance: "+readErr.Error(), false)
			}
		} else {
			live = formatOutput(o, 0)
		}
	}

	var text strings.Builder
	for _, l := range logs {
		text.WriteString(formatLog(l, 0))
	}
	text.WriteString(live)
	return text.String(), nil
}

// FollowLogs passes the logs of a runner to emit, first what exists and then
// what is added, until the runner is gone or ctx ends. The first call is made
// right away, possibly with an empty text. It returns ErrNotFound without
// calling emit if there is nothing to follow.
func (m *Manager) FollowLogs(ctx context.Context, id string, emit func(text string) error) error {
	var (
		lastID   int64 // Last log entry that was passed on
		position int64 // End of the runner's output that was passed on
		saved    bool  // The output is stored, so it is not read anymore
	)
	for first := true; ; first = false {
		// Load the runner first. If it is gone by then, all its logs are stored.
		r, err := m.store.GetRunner(id)
		if err != nil {
			return err
		}
		logs, err := m.store.ListRunnerLogs(id, lastID)
		if err != nil {
			return err
		}
		if first && r == nil && len(logs) == 0 {
			return ErrNotFound
		}

		var text strings.Builder
		for _, l := range logs {
			lastID = l.ID
			text.WriteString(formatLog(l, position))
			if l.Level == store.LogLevelRunner {
				saved = true
				position = max(position, savedOutput(l).end())
			}
		}
		if first || text.Len() > 0 {
			if err := emit(text.String()); err != nil {
				return err
			}
		}
		if r == nil {
			return nil
		}

		if hasOutput(r) && !saved {
			o, err := m.readOutput(ctx, r, position)
			if err != nil {
				m.log.Debug().Err(err).Str("runner", id).Msg("Failed to read the runner's output")
			}
			// Keep an incomplete line for the next time
			o.text = o.text[:strings.LastIndexByte(o.text, '\n')+1]
			if err == nil && o.text != "" {
				if err := emit(formatOutput(o, position)); err != nil {
					return err
				}
				position = o.end()
			}
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(m.followEvery):
		}
	}
}

func hasSavedOutput(logs []store.RunnerLog) bool {
	for _, l := range logs {
		if l.Level == store.LogLevelRunner {
			return true
		}
	}
	return false
}

func savedOutput(l store.RunnerLog) output {
	return output{start: l.Skipped, text: l.Message}
}

// formatLog formats a stored entry. Output of the Actions runner before
// position is left out.
func formatLog(l store.RunnerLog, position int64) string {
	if l.Level == store.LogLevelRunner {
		return formatOutput(savedOutput(l), position)
	}
	prefix := fmt.Sprintf("[%s] [%s] ", l.Timestamp.UTC().Format(time.RFC3339), l.Level)
	return formatLines(prefix, l.Message, l.Skipped > 0)
}

// formatOutput formats the output of the Actions runner after a position. The
// runner adds the time to its own messages.
func formatOutput(o output, position int64) string {
	text, cut := o.from(position)
	return formatLines("["+store.LogLevelRunner+"] ", text, cut)
}

// formatLines puts a prefix before every line, so that the content of one entry
// cannot pass for another.
func formatLines(prefix, text string, cut bool) string {
	var b strings.Builder
	if cut {
		b.WriteString(prefix + "(earlier output was cut)\n")
	}
	for line := range strings.Lines(text) {
		b.WriteString(prefix)
		b.WriteString(strings.TrimSuffix(line, "\n"))
		b.WriteByte('\n')
	}
	return b.String()
}

// joinOutput joins two outputs, each starting on its own line.
func joinOutput(a, b string) string {
	if a != "" && b != "" && !strings.HasSuffix(a, "\n") {
		a += "\n"
	}
	return a + b
}

// dropPartialLine removes the rest of a line whose start was cut. It could be
// the end of a JIT config, which cleanOutput cannot recognize.
func dropPartialLine(text string) string {
	_, rest, _ := strings.Cut(text, "\n")
	return rest
}

// jitConfigRe matches an encoded JIT config, for when arvm was restarted and no
// longer knows it. It is the base64 form of a JSON object whose keys are the
// names of hidden files, so it starts with {".
var jitConfigRe = regexp.MustCompile(`eyIu[A-Za-z0-9+/_-]{20,}={0,2}`)

// giteaTokenRe matches the token in a .runner file, for the same reason. Bare tokens
// look like commit hashes, so only the whole field counts. The end may be missing if
// it was still being written. The quotes can be escaped, as in a printed string.
var giteaTokenRe = regexp.MustCompile(`\\*"token\\*"\s*:\s*\\*"([0-9A-Fa-f]{40,}|[0-9A-Fa-f]+$)`)

// minLongBase64 is the length from which a base64 text counts as a secret. Paths,
// commit hashes and other identifiers are shorter.
const minLongBase64 = 200

// longBase64Ranges returns the start and end of each long base64 text, which can be
// a part of a JIT config without its start. Lines of one character, such as dashes,
// and long hexadecimal numbers do not count.
func longBase64Ranges(text string) [][2]int {
	var ranges [][2]int
	for start := 0; start < len(text); start++ {
		var upper, lower, digit bool
		end := start
	scan:
		for ; end < len(text); end++ {
			switch c := text[end]; {
			case 'A' <= c && c <= 'Z':
				upper = true
			case 'a' <= c && c <= 'z':
				lower = true
			case '0' <= c && c <= '9':
				digit = true
			case !strings.ContainsRune("+/-_", rune(c)):
				break scan
			}
		}
		if end-start >= minLongBase64 && upper && lower && digit {
			ranges = append(ranges, [2]int{start, end})
		}
		start = end
	}
	return ranges
}

// secretRanges returns the start and end of each secret in a text, which can overlap.
// All are looked up in the original text, so that one cannot hide another.
func secretRanges(text string, secrets []string) [][2]int {
	ranges := longBase64Ranges(text)
	for _, match := range jitConfigRe.FindAllStringIndex(text, -1) {
		ranges = append(ranges, [2]int{match[0], match[1]})
	}
	for _, match := range giteaTokenRe.FindAllStringSubmatchIndex(text, -1) {
		ranges = append(ranges, [2]int{match[2], match[3]})
	}
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		for start := 0; ; {
			i := strings.Index(text[start:], secret)
			if i < 0 {
				break
			}
			start += i + len(secret)
			ranges = append(ranges, [2]int{start - len(secret), start})
		}
		// The end may be missing if it was still being written
		for n := min(len(secret)-1, len(text)); n >= 8; n-- {
			if strings.HasSuffix(text, secret[:n]) {
				ranges = append(ranges, [2]int{len(text) - n, len(text)})
				break
			}
		}
	}
	return ranges
}

// cleanOutput makes text from an instance safe to store and to print in a
// terminal. It hides the secrets, and replaces invalid UTF-8 and control
// characters, which include escape sequences. The length and the lines stay the
// same.
func cleanOutput(text string, secrets ...string) string {
	return cleanRanges(text, secretRanges(text, secrets))
}

// cleanRanges is cleanOutput for secrets of which the start and the end are known.
func cleanRanges(text string, secrets [][2]int) string {
	data := []byte(text)
	for _, r := range secrets {
		for i := r[0]; i < r[1]; i++ {
			if data[i] != '\n' {
				data[i] = '*'
			}
		}
	}

	clean := make([]byte, 0, len(data))
	for len(data) > 0 {
		r, size := utf8.DecodeRune(data)
		switch {
		case r == '\n' || r == '\t':
			clean = append(clean, data[0])
		case r == '\r':
			clean = append(clean, ' ')
		case r == utf8.RuneError && size == 1, unicode.IsControl(r), unicode.Is(unicode.Bidi_Control, r):
			clean = append(clean, "????"[:size]...)
		default:
			clean = append(clean, data[:size]...)
		}
		data = data[size:]
	}
	return string(clean)
}

// bounded runs f with a timeout. It also returns in time if f does not, such as
// when an instance hangs.
func bounded[T any](ctx context.Context, timeout time.Duration, f func(ctx context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		value, err := f(ctx)
		done <- result{value, err}
	}()

	select {
	case r := <-done:
		return r.value, r.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}
