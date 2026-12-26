package notify

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// notifyTest has a notifier whose messages are kept, and the states that it finds.
type notifyTest struct {
	*testing.T
	n      *Notifier
	s      *store.Store
	log    bytes.Buffer
	states map[string]Status
	sent   []string // The lines after the first of each message
	err    error    // Of each request
	tries  int
}

func testNotify(t *testing.T, f func(nt *notifyTest)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		s, err := store.New(filepath.Join(t.TempDir(), "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		nt := &notifyTest{T: t, s: s, states: map[string]Status{}}
		nt.restart()
		f(nt)
	})
}

func (nt *notifyTest) restart() {
	nt.n = New("http://unused", nt.statuses, nt.s, logging.NewWithOutput("info", &nt.log))
	nt.n.send = func(_ context.Context, text string) error {
		nt.tries++
		if nt.err != nil {
			return nt.err
		}
		_, lines, _ := strings.Cut(text, ":\n")
		nt.sent = append(nt.sent, lines)
		return nil
	}
	nt.n.load()
}

func (nt *notifyTest) statuses(time.Time) []Status {
	var statuses []Status
	for _, key := range slices.Sorted(func(yield func(string) bool) {
		for key := range nt.states {
			if !yield(key) {
				return
			}
		}
	}) {
		s := nt.states[key]
		s.Key, s.Begins, s.Ends = key, key+" fails", key+" works"
		statuses = append(statuses, s)
	}
	return statuses
}

func (nt *notifyTest) set(key string, state State) { nt.states[key] = Status{State: state} }

// run checks every minute for some time.
func (nt *notifyTest) run(d time.Duration) {
	for end := time.Now().Add(d); time.Now().Before(end); {
		time.Sleep(interval)
		nt.n.check(nt.Context())
	}
}

func (nt *notifyTest) want(sent ...string) {
	nt.Helper()
	if !slices.Equal(nt.sent, sent) {
		nt.Errorf("Expected the messages %q, got %q", sent, nt.sent)
	}
	nt.sent = nil
}

func TestCheck_BeginningAndEnd(t *testing.T) {
	testNotify(t, func(nt *notifyTest) {
		nt.set("a", Works)
		nt.set("b", Unknown)
		nt.run(time.Hour)
		nt.want()
		nt.set("a", Fails)
		nt.set("b", Fails)
		nt.run(24 * time.Hour)
		nt.want("- a fails\n- b fails")
		nt.set("a", Works)
		nt.run(time.Minute)
		nt.set("b", Unknown)
		nt.run(time.Minute)
		nt.set("b", Works)
		nt.run(time.Hour)
		nt.want("- a works", "- b works")
	})
}

// A problem that comes and goes is reported once an hour, and its end only after that.
func TestCheck_Flapping(t *testing.T) {
	testNotify(t, func(nt *notifyTest) {
		nt.set("a", Fails)
		nt.run(5 * time.Minute)
		nt.set("a", Works)
		nt.run(5 * time.Minute)
		nt.want("- a fails", "- a works")
		nt.set("a", Fails)
		nt.run(50 * time.Minute)
		nt.want()
		nt.run(2 * time.Minute)
		nt.want("- a fails")
		nt.set("a", Works)
		nt.run(time.Minute)
		nt.want("- a works")
		nt.set("a", Fails)
		nt.run(5 * time.Minute)
		nt.set("a", Works)
		nt.run(5 * time.Minute)
		nt.want()
	})
}

func TestCheck_Dropped(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(nt *notifyTest)
		after  time.Duration
		want   []string // Once it works
	}{
		"disabled":                {func(nt *notifyTest) { nt.set("a", Ignored) }, time.Minute, nil},
		"not configured any more": {func(nt *notifyTest) { delete(nt.states, "a") }, time.Minute, nil},
		"quiet for a while":       {func(nt *notifyTest) { nt.set("a", Unknown) }, 2 * time.Hour, []string{"- a works"}},
		"quiet for long":          {func(nt *notifyTest) { nt.set("a", Unknown) }, 3*time.Hour + time.Minute, nil},
		"quiet for long before": {func(nt *notifyTest) {
			nt.states["a"] = Status{State: Unknown, Quiet: time.Now().Add(-3 * time.Hour)}
		}, time.Minute, nil},
		"quiet across restarts": {func(nt *notifyTest) {
			nt.set("a", Unknown)
			nt.run(2 * time.Hour)
			nt.restart()
		}, time.Hour + time.Minute, nil},
	} {
		t.Run(name, func(t *testing.T) {
			testNotify(t, func(nt *notifyTest) {
				nt.set("a", Fails)
				nt.run(time.Minute)
				nt.want("- a fails")
				tt.change(nt)
				nt.run(tt.after)
				nt.want()
				nt.set("a", Works)
				nt.run(time.Minute)
				nt.want(tt.want...)
			})
		})
	}
}

// The beginning is reported again after exactly an hour, but not before.
func TestCheck_RepeatTime(t *testing.T) {
	testNotify(t, func(nt *notifyTest) {
		nt.set("a", Fails)
		nt.run(time.Minute)
		nt.set("a", Works)
		nt.run(time.Minute)
		nt.set("a", Fails)
		nt.run(58 * time.Minute)
		nt.want("- a fails", "- a works")
		nt.run(time.Minute)
		nt.want("- a fails")
	})
}

// News after a restart counts, although the problem was quiet for some time before.
func TestCheck_NewsAfterRestart(t *testing.T) {
	testNotify(t, func(nt *notifyTest) {
		nt.set("a", Fails)
		nt.run(time.Minute)
		nt.set("a", Unknown)
		nt.run(2 * time.Hour)
		nt.restart()
		nt.states["a"] = Status{State: Unknown, Quiet: time.Now()}
		nt.run(2 * time.Hour)
		nt.set("a", Works)
		nt.run(time.Minute)
		nt.want("- a fails", "- a works")
	})
}

// The time without news begins again after each failure, and does not depend on a clock
// that was wrong.
func TestCheck_QuietBeginsAgain(t *testing.T) {
	testNotify(t, func(nt *notifyTest) {
		nt.set("a", Fails)
		nt.run(time.Minute)
		for range 3 {
			nt.set("a", Unknown)
			nt.run(2 * time.Hour)
			nt.set("a", Fails)
			nt.run(time.Minute)
		}
		nt.set("a", Works)
		nt.run(time.Minute)
		nt.want("- a fails", "- a works")

		if err := nt.s.SetSetting(store.SettingReportedProblems, `{"b":{"reported":true,"quiet":"2999-01-01T00:00:00Z"}}`); err != nil {
			nt.Fatal(err)
		}
		nt.restart()
		nt.states = map[string]Status{"b": {State: Unknown}}
		nt.run(quietLimit + 2*time.Minute)
		nt.set("b", Works)
		nt.run(time.Minute)
		nt.want()
	})
}

// A restart neither repeats a message nor loses the end.
func TestCheck_Restart(t *testing.T) {
	testNotify(t, func(nt *notifyTest) {
		nt.set("a", Fails)
		nt.run(time.Minute)
		nt.want("- a fails")
		nt.restart()
		nt.run(2 * time.Hour)
		nt.want()
		nt.set("a", Works)
		nt.restart()
		nt.run(time.Minute)
		nt.want("- a works")
		nt.restart()
		nt.run(time.Minute)
		nt.want()
		if text, _, err := nt.s.GetSetting(store.SettingReportedProblems); err != nil || text != "{}" {
			nt.Errorf("Expected nothing to be left, got %q, %v", text, err)
		}

		nt.set("a", Fails)
		nt.run(2 * time.Minute)
		if err := Forget(nt.s); err != nil {
			nt.Fatal(err)
		}
		nt.restart()
		nt.run(time.Minute)
		nt.want("- a fails", "- a fails")
	})
}

func TestLoad_Unusable(t *testing.T) {
	for _, text := range []string{"", "null", "[1]", `{"a":3}`, `{"a":{"reported":true,"begun":"yesterday"}}`, `{"other":{"new":1}}`, `{"a":{"begun":"2999-01-01T00:00:00Z"}}`} {
		testNotify(t, func(nt *notifyTest) {
			if err := nt.s.SetSetting(store.SettingReportedProblems, text); err != nil {
				nt.Fatal(err)
			}
			nt.restart()
			nt.set("a", Fails)
			nt.run(5 * time.Minute)
			nt.want("- a fails")
		})
	}
}

func TestCheck_SendingFails(t *testing.T) {
	warnings := func(nt *notifyTest) int { return strings.Count(nt.log.String(), "Failed to send") }
	testNotify(t, func(nt *notifyTest) {
		nt.err = errors.New("the answer had status 500")
		nt.set("a", Fails)
		nt.run(2 * time.Minute)
		nt.err = nil
		nt.run(5 * time.Minute)
		nt.want("- a fails")
		if nt.tries != 3 || warnings(nt) != 1 || !strings.Contains(nt.log.String(), "status 500") {
			nt.Errorf("Expected 3 tries and one warning, got %d and\n%s", nt.tries, &nt.log)
		}

		// The end is not sent, and then the last message is true again
		nt.err = errors.New("again")
		nt.set("a", Works)
		nt.run(time.Minute)
		nt.err = nil
		nt.set("a", Fails)
		nt.run(2 * time.Hour)
		nt.want()
		if nt.tries != 4 || warnings(nt) != 2 {
			nt.Errorf("Expected one more try and warning, got %d and\n%s", nt.tries, &nt.log)
		}

		// The beginning is not sent, and then it is over
		nt.set("b", Fails)
		nt.err = errors.New("again")
		nt.run(time.Minute)
		nt.err = nil
		nt.set("b", Works)
		nt.run(time.Minute)
		nt.want()
		if nt.tries != 5 {
			nt.Errorf("Expected no further request, got %d", nt.tries)
		}

		// Nothing was left to report in between, so the next failure is a new one
		nt.set("c", Fails)
		nt.err = errors.New("again")
		nt.run(time.Minute)
		if warnings(nt) != 4 {
			nt.Errorf("Expected another warning, got\n%s", &nt.log)
		}
	})
}

// What is dropped without a message does not depend on one about something else.
func TestCheck_DroppedWhileSendingFails(t *testing.T) {
	testNotify(t, func(nt *notifyTest) {
		nt.set("a", Fails)
		nt.run(time.Minute)
		nt.set("a", Ignored)
		nt.set("b", Fails)
		nt.err = errors.New("again")
		nt.run(time.Minute)
		nt.err = nil
		nt.set("a", Works)
		nt.run(time.Minute)
		nt.want("- a fails", "- b fails")
	})
}

func TestRun_Stops(t *testing.T) {
	testNotify(t, func(nt *notifyTest) {
		nt.set("a", Fails)
		ctx, cancel := context.WithCancel(nt.Context())
		nt.n.send = func(ctx context.Context, _ string) error { <-ctx.Done(); return ctx.Err() }
		done := make(chan struct{})
		go func() { nt.n.Run(ctx); close(done) }()
		time.Sleep(interval + time.Second)
		cancel()
		<-done
		if _, found, err := nt.s.GetSetting(store.SettingReportedProblems); err != nil || found || strings.Contains(nt.log.String(), "Failed") {
			nt.Errorf("Expected that nothing is stored or logged, got %v, %v and %s", found, err, &nt.log)
		}
	})
}

func TestMessage(t *testing.T) {
	if got := message("a<b&c", []string{"x > y"}); got != "arvm on a&lt;b&amp;c:\n- x &gt; y" {
		t.Errorf("Unexpected message %q", got)
	}
	line := func(i int) string {
		return fmt.Sprintf("Pool %048d%d: runners fail to start (3 times in a row). See: arvmctl runner logs 7eff97b0-3c55-4f0e-9d0c-5a1f3c7b2e10", 0, i%10)
	}
	var lines []string
	for i := range 25 {
		lines = append(lines, line(i))
	}
	got := strings.Split(message("host", lines), "\n")
	if len(got) != 12 || got[10] != "- "+line(9) || got[11] != "- and 15 more" {
		t.Errorf("Expected 10 lines and the number of the others, got %q", got)
	}
	if got := message("host", []string{strings.Repeat("&", 200), strings.Repeat("&", 200), "z"}); len(got) > 2000 || !strings.HasSuffix(got, "\n- and 2 more") {
		t.Errorf("Expected a short message, got %d: %q", len(got), got)
	}
	if got := message("host", lines[:10]); strings.Contains(got, "more") || len(got) > 2000 {
		t.Errorf("Expected all lines, got %q", got)
	}
}

func TestName(t *testing.T) {
	for name, want := range map[string]string{
		"linux": "linux", "a\nb\x1b": "a b ", strings.Repeat("ä", 50): strings.Repeat("ä", 50), strings.Repeat("ä", 51): strings.Repeat("ä", 47) + "...",
	} {
		if got := Name(name); got != want {
			t.Errorf("%q: expected %q, got %q", name, want, got)
		}
	}
}
