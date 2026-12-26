// Package notify sends messages about problems that need a person to a webhook.
package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

const (
	// interval is the time between two checks, and so between two messages.
	interval = time.Minute
	// repeatAfter is how long the same problem is not reported again after its beginning
	// was, so that one that comes and goes does not flood the channel.
	repeatAfter = time.Hour
	// quietLimit is after which time without any news a problem is no longer reported. It is
	// longer than it can take to set up a runner.
	quietLimit = 3 * time.Hour

	// Discord refuses messages of more than 2000 characters.
	maxLines, maxLength = 10, 1900
	maxName             = 50
)

// State is what is known about something that can have a problem.
type State int

const (
	Unknown State = iota // For example since arvm has just started
	Works
	Fails
	Ignored // Nobody wants to know, for example since the pool is disabled
)

// Status is the state of something that can have a problem.
type Status struct {
	Key    string // Names it across restarts
	State  State
	Begins string    // The line about the beginning of the problem
	Ends   string    // The line about its end
	Quiet  time.Time // When there was the last news, for Unknown. It can be zero
}

// entry is what is stored about a problem.
type entry struct {
	Reported bool      `json:"reported"` // Its beginning was, but not its end
	Begun    time.Time `json:"begun"`    // When its beginning was reported last
	Quiet    time.Time `json:"quiet"`    // Since when nothing is known about it, or zero
}

// Notifier reports the beginning and the end of problems.
type Notifier struct {
	send     func(ctx context.Context, text string) error
	statuses func(now time.Time) []Status
	store    *store.Store
	log      *logging.Logger

	entries map[string]entry
	failing bool // The last message could not be sent
}

// New creates a notifier for the webhook at an address. statuses returns the state of
// everything that can have a problem, in the order of the lines. What it leaves out does
// not exist any more.
func New(address string, statuses func(now time.Time) []Status, s *store.Store, log *logging.Logger) *Notifier {
	return &Notifier{
		send:     func(ctx context.Context, text string) error { return Send(ctx, address, text) },
		statuses: statuses,
		store:    s,
		log:      log,
	}
}

// Forget deletes what was reported, for a server without a webhook.
func Forget(s *store.Store) error { return s.DeleteSetting(store.SettingReportedProblems) }

// Run checks for problems until ctx is done.
func (n *Notifier) Run(ctx context.Context) {
	n.load()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n.check(ctx)
		}
	}
}

// load reads what was reported before a restart. Without it, a problem is reported again.
func (n *Notifier) load() {
	n.entries = map[string]entry{}
	text, found, err := n.store.GetSetting(store.SettingReportedProblems)
	if err != nil {
		n.log.Error().Err(err).Msg("Failed to load which problems were reported")
	} else if found {
		entries := map[string]entry{}
		if json.Unmarshal([]byte(text), &entries) != nil || entries == nil {
			n.log.Warn().Msg("Cannot read which problems were reported, so they may be reported again")
			return
		}
		n.entries = entries
	}
}

// check sends at most one message, about all that has changed. If that fails, the next
// check compares again, so a problem that is over by then is not reported.
func (n *Notifier) check(ctx context.Context) {
	now, before := time.Now(), n.entries
	n.entries = map[string]entry{}
	reported := map[string]entry{} // How the entries are once the message was sent
	var lines []string
	for _, s := range n.statuses(now) {
		e := before[s.Key]
		if e.Begun.After(now) {
			e.Begun = time.Time{} // The clock was changed
		}
		after, line := e.next(s, now)
		if line != "" {
			lines = append(lines, line)
			reported[s.Key] = after
			after = e
		}
		if after.Reported || now.Sub(after.Begun) < repeatAfter {
			n.entries[s.Key] = after
		}
	}

	if len(lines) == 0 {
		n.failing = false
	} else if err := n.send(ctx, Message(lines)); err != nil && ctx.Err() != nil {
		return // arvm stops, so the next start sends it
	} else if err != nil {
		if !n.failing {
			n.log.Warn().Str("reason", err.Error()).Msg("Failed to send a message to the webhook, trying again every minute while there is something to report")
		}
		n.failing = true
	} else {
		n.log.Info().Int("changes", len(lines)).Msg("Sent a message to the webhook")
		n.failing = false
		maps.Copy(n.entries, reported)
	}
	if !maps.Equal(before, n.entries) {
		n.save()
	}
}

// next returns the entry of a problem after a check, and a line if there is something to
// report.
func (e entry) next(s Status, now time.Time) (after entry, line string) {
	switch after = e; s.State {
	case Fails:
		after.Quiet = time.Time{}
		if !e.Reported && now.Sub(e.Begun) >= repeatAfter {
			return entry{Reported: true, Begun: now.Round(0)}, s.Begins
		}
	case Works:
		after.Reported, after.Quiet = false, time.Time{}
		if e.Reported {
			return after, s.Ends
		}
	case Ignored:
		after.Reported, after.Quiet = false, time.Time{}
	case Unknown:
		if !e.Reported {
			break
		}
		if e.Quiet.IsZero() || e.Quiet.After(now) {
			after.Quiet = now.Round(0)
		}
		if !s.Quiet.IsZero() { // Also if there was news since after.Quiet
			after.Quiet = s.Quiet.Round(0)
		}
		if now.Sub(after.Quiet) >= quietLimit {
			after.Reported, after.Quiet = false, time.Time{}
		}
	}
	return after, ""
}

func (n *Notifier) save() {
	text, err := json.Marshal(n.entries)
	if err == nil {
		err = n.store.SetSetting(store.SettingReportedProblems, string(text))
	}
	if err != nil {
		n.log.Error().Err(err).Msg("Failed to save which problems were reported, so they may be reported again after a restart")
	}
}

// escape replaces what has a meaning in Slack's format.
var escape = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// Message returns a text with the name of this host and some lines, of which it leaves
// out the last ones if there are too many.
func Message(lines []string) string {
	host, err := os.Hostname()
	if err != nil {
		host = "an unknown host"
	}
	return message(host, lines)
}

func message(host string, lines []string) string {
	text := "arvm on " + escape.Replace(Name(host)) + ":"
	for i, line := range lines {
		line = "\n- " + escape.Replace(line)
		if i == maxLines || len(text)+len(line) > maxLength {
			return text + fmt.Sprintf("\n- and %d more", len(lines)-i)
		}
		text += line
	}
	return text
}

// Name returns a name for a message: in one line, and without the end of a long one.
func Name(name string) string {
	runes := []rune(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, name))
	if len(runes) > maxName {
		return string(runes[:maxName-3]) + "..."
	}
	return string(runes)
}
