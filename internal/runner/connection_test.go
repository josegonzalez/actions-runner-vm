package runner

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/github"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics/metricstest"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const notConnectedError = "the runner did not connect to GitHub within 2m0s"

// connectionTest is a manager with its usual limits, but time only passes while all
// goroutines wait.
type connectionTest struct{ *tracked }

func testConnection(t *testing.T, f func(t *testing.T, ct *connectionTest)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		tt := newTracked(t)
		tt.m.connectInterval = 5 * time.Second
		// With several connections, SQLite waits for a busy database in fake time. If
		// that is while the mutex is held, others wait for the mutex, and time stops.
		tt.s.DB().SetMaxOpenConns(1)
		f(t, &connectionTest{tt})
	})
}

// connections makes GitHub answer whether runners are connected, the last answer
// again and again. An empty one is an error.
func (ct *connectionTest) connections(answers ...types.Connection) {
	var n atomic.Int64
	ct.gh.onConnection = func(context.Context, string) (types.Connection, error) {
		answer := answers[min(int(n.Add(1)), len(answers))-1]
		if answer == "" {
			return "", errGitHub
		}
		return answer, nil
	}
}

// asked returns how often GitHub was asked whether a runner is connected.
func (ct *connectionTest) asked() int {
	n := 0
	for _, call := range ct.b.calls.get() {
		if strings.HasPrefix(call, "connection ") {
			n++
		}
	}
	return n
}

func (ct *connectionTest) wantAsked(want int) {
	ct.Helper()
	if got := ct.asked(); got != want {
		ct.Errorf("Expected %d requests about connections, got %d", want, got)
	}
}

// pass lets time pass until everything waits again.
func pass(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func (ct *connectionTest) provisioned() float64 {
	return metricstest.Gather(ct.T, ct.m.metrics)[`arvm_runner_provisioning_duration_seconds_count{backend="test-backend",pool="test-pool"}`]
}

func TestConnection_Online(t *testing.T) {
	testConnection(t, func(t *testing.T, ct *connectionTest) {
		ct.connections("offline", "offline", "online")
		ct.m.poolMgr.ProvisionFailed("test-pool", "r1")
		id := ct.start()
		pass(9 * time.Second)
		ct.want(id, StateRegistering, true)
		if !ct.m.poolMgr.BackingOff("test-pool") || ct.provisioned() != 0 {
			t.Error("Expected the runner not to count as set up yet")
		}
		pass(5 * time.Second)
		ct.want(id, StateRegistering, true)
		pass(2 * time.Second)
		ct.want(id, StateIdle, true)
		ct.wantAsked(3)
		ct.wantCalls("remove", 0)
		// Waiting for the connection is not part of the time
		sum := metricstest.Gather(t, ct.m.metrics)[`arvm_runner_provisioning_duration_seconds_sum{backend="test-backend",pool="test-pool"}`]
		if ct.provisioned() != 1 || sum > 1 {
			t.Errorf("Expected one runner without the wait, got %v and %v seconds", ct.provisioned(), sum)
		}
	})
}

// A usual runner costs one request.
func TestConnection_OneRequest(t *testing.T) {
	testConnection(t, func(t *testing.T, ct *connectionTest) {
		id := ct.start()
		ct.m.wg.Wait()
		ct.want(id, StateIdle, true)
		ct.wantAsked(1)
	})
}

// A runner that does not connect is asked about less often, and once at the limit.
func TestConnection_RequestTimes(t *testing.T) {
	for took, want := range map[time.Duration][]int{
		0:           {5, 10, 15, 20, 25, 30, 45, 60, 75, 90, 105, 120},
		time.Second: {5, 11, 17, 23, 29, 45, 61, 77, 93, 109, 120},
	} {
		t.Run(took.String(), func(t *testing.T) {
			testConnection(t, func(t *testing.T, ct *connectionTest) {
				start := time.Now()
				asked := make(chan int, 100)
				ct.gh.onConnection = func(context.Context, string) (types.Connection, error) {
					at := time.Since(start)
					asked <- int(at.Seconds())
					time.Sleep(took)
					if at < 2*time.Minute {
						return types.ConnectionOffline, nil
					}
					return types.ConnectionOnline, nil
				}
				id := ct.start()
				ct.m.wg.Wait()
				ct.want(id, StateIdle, true)
				ct.wantCalls("remove", 0)
				close(asked)
				var times []int
				for at := range asked {
					times = append(times, at)
				}
				if !slices.Equal(times, want) {
					t.Errorf("Expected requests after %v seconds, got %v", want, times)
				}
			})
		})
	}
}

// arvm stops during the last question, which then has no answer.
func TestConnection_ContextEndsAtLimit(t *testing.T) {
	testConnection(t, func(t *testing.T, ct *connectionTest) {
		ct.gh.onConnection = func(ctx context.Context, _ string) (types.Connection, error) {
			if ct.asked() < 12 {
				return types.ConnectionOffline, nil
			}
			<-ctx.Done()
			return "", ctx.Err()
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		id, err := ct.m.CreateRunner(ctx, "test-pool", fakeJIT)
		if err != nil {
			t.Fatal(err)
		}
		pass(121 * time.Second)
		ct.wantAsked(12)
		cancel()
		ct.m.wg.Wait()
		ct.want(id, StateRegistering, true)
	})
}

// The job starts after GitHub answered, but before the runner is marked as idle.
func TestConnection_JobStartsDuringRequest(t *testing.T) {
	testConnection(t, func(t *testing.T, ct *connectionTest) {
		ct.gh.onConnection = func(_ context.Context, name string) (types.Connection, error) {
			r, err := ct.s.GetRunnerByName(name)
			if err != nil || r == nil {
				t.Errorf("Expected a runner, got %v", err)
				return "", err
			}
			ct.jobStarted(r.ID)
			return types.ConnectionOnline, nil
		}
		id := ct.start()
		ct.m.wg.Wait()
		ct.want(id, StateBusy, true)
		ct.wantAsked(1)
		ct.wantFailures(0)
		if ct.provisioned() != 1 {
			t.Error("Expected the runner to count as set up")
		}
	})
}

func TestConnection_JobStarts(t *testing.T) {
	testConnection(t, func(t *testing.T, ct *connectionTest) {
		ct.connections("offline")
		id := ct.start()
		pass(time.Minute)
		ct.jobStarted(id)
		pass(5 * time.Minute)
		ct.want(id, StateBusy, true)
		ct.wantCalls("remove", 0)
		ct.wantFailures(0)
		if ct.provisioned() != 1 || len(ct.m.settingUp) > 0 {
			t.Errorf("Expected the wait to end, got %v and %v", ct.provisioned(), ct.m.settingUp)
		}
		if got := ct.asked(); got > 12 {
			t.Errorf("Expected no requests after the job started, got %d", got)
		}
	})
}

func TestConnection_WaitTakesNoPlace(t *testing.T) {
	testConnection(t, func(t *testing.T, ct *connectionTest) {
		ct.m.provisionSem = make(chan struct{}, 1)
		ct.connections("offline")
		first, second := ct.start(), ct.start()
		pass(time.Second)
		ct.want(first, StateRegistering, true)
		ct.want(second, StateRegistering, true)
		ct.m.wg.Wait()
	})
}

func TestConnection_NeverOnline(t *testing.T) {
	for _, a := range answers {
		t.Run(a.name, func(t *testing.T) {
			testConnection(t, func(t *testing.T, ct *connectionTest) {
				ct.b.instance.Append("runner says no\n")
				ct.connections("offline")
				ct.answer(a.answer, a.err)
				id := ct.start()
				pass(119 * time.Second)
				ct.want(id, StateRegistering, true)
				ct.wantCalls("remove", 0)
				pass(2 * time.Second)
				ct.want(id, a.state, a.instance)
				ct.wantCalls("remove", 1)
				ct.wantFailures(a.failures)
				if works := a.state == StateIdle; (ct.provisioned() == 1) != works {
					t.Errorf("Expected the runner to count as set up: %v, got %v", works, ct.provisioned())
				}
				if a.state != StateFailed {
					return
				}
				ct.wantMessage(id, notConnectedError)
				if a.err != nil {
					// The instance is deleted once GitHub answers
					ct.wantCalls("delete", 0)
					ct.answer(types.RemovalDone, nil)
					pass(6 * time.Minute)
					ct.check()
					ct.want(id, StateFailed, false)
				}
				calls := slices.DeleteFunc(ct.b.calls.get(), func(c string) bool { return c != "remove" && c != "delete" })
				if n := len(calls); n < 2 || !slices.Equal(calls[n-2:], []string{"remove", "delete"}) {
					t.Errorf("Expected the registration to be removed before the instance, got %v", calls)
				}
				if logs := getLogs(t, ct.m, id); !strings.Contains(logs, "runner says no") {
					t.Errorf("Expected the runner's output in its logs, got %q", logs)
				}
			})
		})
	}
}

func TestConnection_JobStartsDuringRemoval(t *testing.T) {
	testConnection(t, func(t *testing.T, ct *connectionTest) {
		ct.connections("offline")
		release := make(chan struct{})
		ct.gh.onRemove = func(context.Context, string) (types.Removal, error) {
			<-release
			return types.RemovalHasJob, nil
		}
		id := ct.start()
		pass(3 * time.Minute)
		ct.wantCalls("remove", 1)
		ct.jobStarted(id)
		close(release)
		ct.m.wg.Wait()
		ct.want(id, StateBusy, true)
		ct.wantFailures(0)
	})
}

// The limit ends while something else already asks GitHub to remove the runner.
func TestConnection_LimitDuringRemoval(t *testing.T) {
	for _, first := range []error{nil, errGitHub} {
		t.Run(fmt.Sprintf("first error=%v", first), func(t *testing.T) {
			testConnection(t, func(t *testing.T, ct *connectionTest) {
				ct.connections("offline")
				release := make(chan struct{})
				ct.gh.onRemove = func(context.Context, string) (types.Removal, error) {
					if ct.b.calls.count("remove") > 1 {
						return types.RemovalDone, nil
					}
					<-release
					if first != nil {
						return "", first
					}
					return types.RemovalDone, nil
				}
				id := ct.start()
				pass(time.Minute)
				other := make(chan struct{})
				go func() {
					defer close(other)
					registering := func(r *store.Runner) bool { return r.State == string(StateRegistering) }
					_, _ = ct.m.removeUnlessBusy(context.Background(), id, false, registering, func(r *store.Runner, answer types.Removal, _ error) {
						if answer == types.RemovalDone {
							if _, err := ct.m.terminate(r, true); err != nil {
								t.Error(err)
							}
						}
					})
				}()
				pass(2 * time.Minute)
				ct.wantCalls("remove", 1)
				ct.want(id, StateRegistering, true)
				close(release)
				<-other
				ct.m.wg.Wait()
				if first == nil {
					ct.wantGone(id)
					ct.wantCalls("remove", 1)
					ct.wantFailures(0)
					return
				}
				ct.wantCalls("remove", 2)
				ct.want(id, StateFailed, false)
				ct.wantFailures(1)
			})
		})
	}
}

// Without a clear answer, the runner is kept.
func TestConnection_NoAnswer(t *testing.T) {
	for name, answer := range map[string]func(ctx context.Context, n int) (types.Connection, error){
		"error":         func(context.Context, int) (types.Connection, error) { return "", errGitHub },
		"never answers": func(ctx context.Context, _ int) (types.Connection, error) { <-ctx.Done(); return "", ctx.Err() },
		"unknown":       func(context.Context, int) (types.Connection, error) { return types.ConnectionUnknown, nil },
		"last answer is an error": func(_ context.Context, n int) (types.Connection, error) {
			if n < 12 {
				return types.ConnectionOffline, nil
			}
			return "", errGitHub
		},
	} {
		t.Run(name, func(t *testing.T) {
			testConnection(t, func(t *testing.T, ct *connectionTest) {
				ct.gh.onConnection = func(ctx context.Context, _ string) (types.Connection, error) { return answer(ctx, ct.asked()) }
				id := ct.start()
				pass(119 * time.Second)
				ct.want(id, StateRegistering, true)
				pass(12 * time.Second)
				ct.want(id, StateIdle, true)
				ct.wantCalls("remove", 0)
				ct.wantFailures(0)
				if ct.provisioned() != 1 {
					t.Error("Expected the runner to count as set up")
				}
				// Each request has 10 seconds
				if want := map[bool]int{true: 6, false: 12}[name == "never answers"]; ct.asked() < want {
					t.Errorf("Expected at least %d requests, got %d", want, ct.asked())
				}
			})
		})
	}
}

func TestConnection_WaitEndsWithoutResult(t *testing.T) {
	for _, tc := range []struct {
		name  string
		end   func(ct *connectionTest, id string, stop context.CancelFunc)
		gone  bool
		works float64
	}{
		{"job is over", func(ct *connectionTest, id string, _ context.CancelFunc) {
			event := types.JobEvent{RequestID: 5, RunnerName: ct.m.Get(id).Name, Result: "succeeded"}
			if err := errors.Join(ct.m.JobStarted(event), ct.m.JobCompleted(context.Background(), event)); err != nil {
				ct.Error(err)
			}
		}, true, 1},
		{"deleted", func(ct *connectionTest, id string, _ context.CancelFunc) {
			if err := ct.m.Delete(context.Background(), id); err != nil {
				ct.Error(err)
			}
		}, true, 0},
		{"context ends", func(_ *connectionTest, _ string, stop context.CancelFunc) { stop() }, false, 0},
		{"context ends without an answer", func(_ *connectionTest, _ string, stop context.CancelFunc) { stop() }, false, 0},
		{"manager stops", func(ct *connectionTest, _ string, _ context.CancelFunc) { close(ct.m.stopCh) }, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testConnection(t, func(t *testing.T, ct *connectionTest) {
				if strings.HasSuffix(tc.name, "without an answer") {
					ct.connections("unknown")
				} else {
					ct.connections("offline")
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				id, err := ct.m.CreateRunner(ctx, "test-pool", fakeJIT)
				if err != nil {
					t.Fatal(err)
				}
				pass(time.Minute)
				tc.end(ct, id, cancel)
				if tc.gone {
					time.Sleep(15 * time.Second) // Until the next question
				}
				synctest.Wait()
				if len(ct.m.settingUp) > 0 {
					t.Error("Expected the wait to end")
				}
				ct.m.wg.Wait()
				if tc.gone {
					ct.wantGone(id)
				} else {
					ct.want(id, StateRegistering, true)
					ct.wantCalls("remove", 0)
				}
				ct.wantFailures(0)
				if got := ct.provisioned(); got != tc.works {
					t.Errorf("Expected %v runners to count as set up, got %v", tc.works, got)
				}
			})
		})
	}
}

func TestConnection_Backoff(t *testing.T) {
	testConnection(t, func(t *testing.T, ct *connectionTest) {
		ct.connections("offline")
		ct.answer(types.RemovalDone, nil)
		for _, want := range []time.Duration{10 * time.Second, 20 * time.Second} {
			ct.start()
			ct.m.wg.Wait()
			pass(want - time.Second)
			if !ct.m.poolMgr.BackingOff("test-pool") {
				t.Errorf("Expected a delay of %s", want)
			}
			pass(2 * time.Second)
			if ct.m.poolMgr.BackingOff("test-pool") {
				t.Errorf("Expected a delay of only %s", want)
			}
		}
		if failures := metricstest.Gather(t, ct.m.metrics)[provisioningFailures]; failures != 2 || ct.provisioned() != 0 {
			t.Errorf("Expected 2 failures and no runner, got %v and %v", failures, ct.provisioned())
		}
	})
}

// idle stores a runner that has been idle for an hour, and that GitHub knows.
func (ct *connectionTest) idle(id string) {
	ct.Helper()
	ct.add(id, StateIdle, true, time.Hour)
	ct.gh.known[id] = true
}

func TestIdleOffline_Replaced(t *testing.T) {
	testConnection(t, func(t *testing.T, ct *connectionTest) {
		ct.idle("r1")
		disp := dispatcher.New(10, ct.m, ct.m.poolMgr, ct.m.log)
		converge := func(want int) {
			t.Helper()
			if err := disp.Converge(t.Context(), ct.m.poolMgr.Groups()[0], dispatcher.Demand{Assigned: 1}, fakeJIT); err != nil {
				t.Fatal(err)
			}
			if runners, err := ct.s.ListRunners("", ""); err != nil || len(runners) != want {
				t.Errorf("Expected %d runners, got %d, %v", want, len(runners), err)
			}
		}
		ct.gh.onConnection = func(_ context.Context, name string) (types.Connection, error) {
			if name == "r1" {
				return types.ConnectionOffline, nil
			}
			return types.ConnectionOnline, nil
		}
		ct.check()
		ct.want("r1", StateIdle, true)
		ct.wantCalls("remove", 0)
		converge(1) // It still counts as one that can take the job
		ct.check()
		ct.wantGone("r1")
		calls := slices.DeleteFunc(ct.b.calls.get(), func(c string) bool { return c != "remove" && c != "delete" })
		if want := []string{"remove", "delete"}; !slices.Equal(calls, want) {
			t.Errorf("Expected %v, got %v", want, calls)
		}
		converge(1)
		ct.m.wg.Wait()

		var warnings []string
		for line := range strings.Lines(ct.log.String()) {
			if strings.Contains(line, `"level":"warn"`) {
				warnings = append(warnings, line)
			}
		}
		if len(warnings) != 1 || !strings.Contains(warnings[0], `"runner":"r1"`) || !strings.Contains(warnings[0], `"pool":"test-pool"`) {
			t.Errorf("Expected one warning with the pool, got %v", warnings)
		}
	})
}

func TestIdleOffline_Kept(t *testing.T) {
	for _, tc := range []struct {
		name    string
		age     time.Duration
		answers []types.Connection
	}{
		{"online in between", time.Hour, []types.Connection{"offline", "online", "offline"}},
		{"online before", time.Hour, []types.Connection{"online", "offline"}},
		{"error in between", time.Hour, []types.Connection{"offline", "", "offline"}},
		{"busy or unclear", time.Hour, []types.Connection{"unknown", "unknown", "unknown"}},
		{"idle for a minute", time.Minute, []types.Connection{"offline", "offline", "offline"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testConnection(t, func(t *testing.T, ct *connectionTest) {
				ct.add("r1", StateIdle, true, tc.age)
				ct.gh.known["r1"] = true
				ct.connections(tc.answers...)
				for range tc.answers {
					ct.check()
				}
				ct.want("r1", StateIdle, true)
				ct.wantCalls("remove", 0)
			})
		})
	}
}

func TestIdleOffline_RemovalRefused(t *testing.T) {
	for name, answer := range map[string]func(ctx context.Context) (types.Removal, error){
		"has a job":     func(context.Context) (types.Removal, error) { return types.RemovalHasJob, nil },
		"unknown":       func(context.Context) (types.Removal, error) { return types.RemovalUnknown, nil },
		"500":           func(context.Context) (types.Removal, error) { return "", errGitHub },
		"never answers": func(ctx context.Context) (types.Removal, error) { <-ctx.Done(); return "", ctx.Err() },
	} {
		t.Run(name, func(t *testing.T) {
			testConnection(t, func(t *testing.T, ct *connectionTest) {
				ct.idle("r1")
				ct.connections("offline")
				ct.gh.onRemove = func(ctx context.Context, _ string) (types.Removal, error) { return answer(ctx) }
				start := time.Now()
				ct.check()
				ct.check()
				ct.want("r1", StateIdle, true)
				ct.wantCalls("remove", 1)
				ct.wantCalls("delete", 0)
				if took := time.Since(start); took > 30*time.Second {
					t.Errorf("Expected the check to end after 30 seconds, took %s", took)
				}
			})
		})
	}
}

func TestIdleOffline_ChangesDuringRequest(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		t.Run(fmt.Sprintf("deleted=%v", deleted), func(t *testing.T) {
			testConnection(t, func(t *testing.T, ct *connectionTest) {
				ct.idle("r1")
				ct.gh.onConnection = func(context.Context, string) (types.Connection, error) {
					switch {
					case ct.asked() < 2:
					case deleted:
						if err := ct.m.Delete(context.Background(), "r1"); err != nil {
							t.Error(err)
						}
					default:
						ct.jobStarted("r1")
					}
					return types.ConnectionOffline, nil
				}
				ct.check()
				ct.check()
				if deleted {
					ct.wantGone("r1")
					ct.wantCalls("delete", 1)
				} else {
					ct.want("r1", StateBusy, true)
					ct.wantCalls("remove", 0)
				}
				if strings.Contains(ct.log.String(), `"level":"error"`) || len(ct.m.notConnected) > 0 {
					t.Errorf("Expected no error and nothing in memory, got %v and %s", ct.m.notConnected, ct.log.String())
				}
			})
		})
	}
}

func TestIdleOffline_DuringOtherRemoval(t *testing.T) {
	testConnection(t, func(t *testing.T, ct *connectionTest) {
		ct.idle("r1")
		ct.connections("offline")
		release := make(chan struct{})
		ct.gh.onRemove = func(context.Context, string) (types.Removal, error) {
			<-release
			return types.RemovalHasJob, nil
		}
		other := make(chan struct{})
		go func() {
			defer close(other)
			_, _ = ct.m.removeUnlessBusy(context.Background(), "r1", false, isIdle, ct.m.idleAnswer)
		}()
		synctest.Wait()
		start := time.Now()
		ct.check()
		ct.check()
		if took := time.Since(start); took > 0 {
			t.Errorf("Expected the check not to wait for the other request, took %s", took)
		}
		ct.wantCalls("remove", 1)
		close(release)
		<-other
		ct.want("r1", StateIdle, true)
	})
}

func TestIdleOffline_AsksInTurn(t *testing.T) {
	testConnection(t, func(t *testing.T, ct *connectionTest) {
		for i := range 25 {
			ct.idle(fmt.Sprintf("r%02d", i))
		}
		ct.check()
		ct.wantAsked(20)
		ct.check()
		ct.wantAsked(40)
		for i := range 25 {
			if ct.b.calls.count(fmt.Sprintf("connection r%02d", i)) == 0 {
				t.Errorf("Expected a request about r%02d", i)
			}
		}
	})
}

func TestIdleOffline_Outage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first func(ctx context.Context) error
		want  int
	}{
		{"never answers", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }, 1},
		{"unreachable", func(context.Context) error { return errUnreachable }, 1},
		{"500", func(context.Context) error { return errGitHub }, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testConnection(t, func(t *testing.T, ct *connectionTest) {
				for _, id := range []string{"r1", "r2", "r3"} {
					ct.idle(id)
				}
				ct.gh.onConnection = func(ctx context.Context, _ string) (types.Connection, error) {
					if ct.asked() == 1 {
						return "", tc.first(ctx)
					}
					return types.ConnectionOnline, nil
				}
				start := time.Now()
				if err := ct.m.Start(t.Context()); err != nil {
					t.Fatal(err)
				}
				pass(59 * time.Second)
				ct.wantAsked(tc.want)
				ct.wantCalls("exists r3", 1)
				pass(12 * time.Second) // The first check can take 10 seconds
				ct.wantCalls("exists r3", 2)
				ct.wantAsked(tc.want + 3)
				ct.m.Stop()
				if took := time.Since(start); took > 72*time.Second {
					t.Errorf("Expected the check to end, took %s", took)
				}
			})
		})
	}
}

// A runner that GitHub can never remove does not keep an idle one from being replaced.
// During an outage, that only takes one more request in each round.
func TestIdleOffline_StuckRemoval(t *testing.T) {
	testConnection(t, func(t *testing.T, ct *connectionTest) {
		ct.add("a", StateTerminating, true, time.Hour)
		ct.idle("r1")
		ct.idle("r2")
		ct.gh.onRemove = func(_ context.Context, name string) (types.Removal, error) {
			if name == "a" {
				return "", context.DeadlineExceeded
			}
			return types.RemovalDone, nil
		}
		ct.gh.onConnection = func(context.Context, string) (types.Connection, error) { return "", errUnreachable }
		for i := range 3 {
			ct.check()
			ct.wantAsked(i + 1)
		}
		ct.gh.onExists = func(context.Context, string) (bool, error) { return false, errUnreachable }
		ct.check()
		ct.wantAsked(3)
		ct.gh.onExists = nil
		ct.connections("offline")
		for range 30 {
			ct.check()
		}
		ct.wantGone("r1")
		ct.wantGone("r2")
		ct.want("a", StateTerminating, true)
	})
}

// All requests need a token, so one invalid answer is enough for a round.
func TestIdleOffline_NoToken(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for _, answer := range []string{`null`, `{}`, `{"token":"","expires_at":"2100-01-01T00:00:00Z"}`, `<html>`} {
		t.Run(answer, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if !strings.HasSuffix(r.URL.Path, "/access_tokens") {
					t.Errorf("Expected no request without a token, got %s", r.URL.Path)
				}
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, answer)
			}))
			defer srv.Close()
			c, err := github.NewClient(config.GitHubConfig{
				AppID: 1, InstallationID: 2, APIURL: srv.URL + "/api/v3",
				PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
				Scope:      config.ScopeConfig{Type: "organization", Name: "o"},
			}, metrics.New(), logging.New("error"))
			if err != nil {
				t.Fatal(err)
			}

			ct := &connectionTest{newTracked(t)}
			for i := range 20 {
				ct.idle(fmt.Sprintf("r%02d", i))
			}
			ct.gh.onConnection = func(ctx context.Context, name string) (types.Connection, error) {
				return c.RunnerConnection(ctx, name, 42)
			}
			for round := range 2 {
				ct.check()
				if got := int(requests.Load()); got != round+1 {
					t.Errorf("Expected one request in each round, got %d after %d", got, round+1)
				}
				if got := strings.Count(ct.log.String(), `"level":"warn"`); got != round+1 {
					t.Errorf("Expected one warning in each round, got %d after %d", got, round+1)
				}
			}
			for i := range 20 {
				ct.want(fmt.Sprintf("r%02d", i), StateIdle, true)
			}
			ct.wantCalls("remove", 0)
		})
	}
}

// A provider that answers slowly does not hold up the other checks for long.
func TestIdleOffline_RoundLimit(t *testing.T) {
	testConnection(t, func(t *testing.T, ct *connectionTest) {
		for i := range 10 {
			ct.idle(fmt.Sprintf("r%02d", i))
		}
		ct.gh.onConnection = func(ctx context.Context, _ string) (types.Connection, error) {
			select {
			case <-time.After(9 * time.Second):
				return types.ConnectionOnline, nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		start := time.Now()
		ct.check()
		if took := time.Since(start); took != 30*time.Second {
			t.Errorf("Expected the check to end after 30 seconds, took %s", took)
		}
		ct.wantAsked(4)
	})
}

// Runners of Gitea have checks of their own.
func TestConnection_NotForGitea(t *testing.T) {
	gt := newGiteaTest(t)
	id := gt.startGitea(context.Background())
	gt.m.wg.Wait()
	gt.want(id, StateIdle, true)
	later(gt.m, time.Hour)
	gt.check()
	for _, call := range gt.b.calls.get() {
		if strings.HasPrefix(call, "connection ") {
			t.Errorf("Expected no request to GitHub, got %s", call)
		}
	}
}
