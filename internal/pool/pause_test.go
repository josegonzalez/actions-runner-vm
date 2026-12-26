package pool

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// startWith starts a manager with pool a, as after a restart of arvm.
func startWith(t *testing.T, s *store.Store, enabled *bool) (*Manager, *bytes.Buffer) {
	t.Helper()
	var log bytes.Buffer
	m := NewManager([]config.PoolConfig{{Name: "a", MaxRunners: 1, Enabled: enabled}}, s, logging.NewWithOutput("warn", &log))
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return m, &log
}

func newStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func wantRow(t *testing.T, s *store.Store, name string, want bool) {
	t.Helper()
	state, err := s.GetPoolState(name)
	if err != nil {
		t.Fatal(err)
	}
	if (state != nil) != want {
		t.Errorf("Expected a saved state of %s=%v, got %+v", name, want, state)
	}
}

func change(t *testing.T, f func() error) {
	t.Helper()
	if err := f(); err != nil {
		t.Fatal(err)
	}
}

func TestSavedState(t *testing.T) {
	s := newStore(t)
	m, log := startWith(t, s, nil)
	if log.Len() != 0 {
		t.Errorf("Expected no warning, got %s", log)
	}
	change(t, func() error { return m.Disable("a") })
	wantRow(t, s, "a", true)
	if err := s.UpsertPoolState(&store.PoolState{Name: "gone"}); err != nil {
		t.Fatal(err)
	}

	m, log = startWith(t, s, nil)
	if m.Get("a").Enabled || !slices.Equal(m.List(), []string{"a"}) {
		t.Errorf("Expected only pool a, disabled, got %+v", m.Snapshot())
	}
	if n := strings.Count(log.String(), "The pool is disabled"); n != 1 {
		t.Errorf("Expected one warning, got %s", log)
	}
	wantRow(t, s, "gone", true)

	change(t, func() error { return m.Enable("a") })
	wantRow(t, s, "a", false)
}

func TestSavedState_UntilTheConfigurationChanges(t *testing.T) {
	s := newStore(t)
	m, _ := startWith(t, s, new(false))
	change(t, func() error { return m.Enable("a") })
	for _, step := range []struct{ file, enabled, saved bool }{
		{false, true, true},
		{true, true, false},
		{false, false, false},
	} {
		var log *bytes.Buffer
		m, log = startWith(t, s, new(step.file))
		if got := strings.Contains(log.String(), "although the configuration disables it"); got != (step.enabled && !step.file) {
			t.Errorf("Expected a warning only if the saved state enables the pool, got %s", log)
		}
		if got := m.Get("a").Enabled; got != step.enabled {
			t.Errorf("Expected enabled=%v with %v in the file, got %v", step.enabled, step.file, got)
		}
		wantRow(t, s, "a", step.saved)
	}
}

func TestUnknownPool(t *testing.T) {
	s := newStore(t)
	m, _ := startWith(t, s, nil)
	for _, f := range []func(string) error{m.Enable, m.Disable} {
		if err := f("typo"); !errors.Is(err, ErrNotFound) {
			t.Errorf("Expected ErrNotFound, got %v", err)
		}
	}
	wantRow(t, s, "typo", false)
}

func TestPause(t *testing.T) {
	s := newStore(t)
	m, log := startWith(t, s, nil)
	change(t, m.Pause)
	if n := strings.Count(log.String(), "arvm is paused"); n != 1 {
		t.Errorf("Expected a warning about the change, got %s", log)
	}
	first := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	m.pausedSince = first
	change(t, m.Pause)
	if since, paused := m.Paused(); !paused || !since.Equal(first) {
		t.Errorf("Expected the time of the first pause, got %v, %v", since, paused)
	}
	if err := s.SetSetting(store.SettingPausedSince, first.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	m, log = startWith(t, s, nil)
	if since, paused := m.Paused(); !paused || !since.Equal(first) {
		t.Errorf("Expected the pause to be saved, got %v, %v", since, paused)
	}
	if n := strings.Count(log.String(), "arvm is paused"); n != 1 {
		t.Errorf("Expected one warning, got %s", log)
	}
	if !m.IsClosed("a") || !m.IsClosed("gone") || len(m.EnabledConfigs(m.Groups()[0])) != 0 {
		t.Error("Expected all pools to be closed")
	}

	change(t, m.Resume)
	change(t, m.Resume)
	for range 2 {
		if _, paused := m.Paused(); paused || m.IsClosed("a") || m.IsClosed("gone") {
			t.Error("Expected no pause")
		}
		m, _ = startWith(t, s, nil)
	}
}

// A pause is logged once a day, also if it began before the start.
func TestRemindOfPause(t *testing.T) {
	m, log := startWith(t, newStore(t), nil)
	want := func(want int) {
		t.Helper()
		if n := strings.Count(log.String(), "arvm is paused"); n != want {
			t.Errorf("Expected %d warnings, got %s", want, log)
		}
	}
	m.RemindOfPause()
	want(0)
	change(t, m.Pause)
	m.RemindOfPause()
	want(1)
	for i := range 2 {
		m.pauseLogged = m.pauseLogged.Add(-pauseReminder)
		m.RemindOfPause()
		m.RemindOfPause()
		want(i + 2)
	}
	change(t, m.Resume)
	m.pauseLogged = time.Time{}
	m.RemindOfPause()
	want(3)
}

// Without its time, a pause still applies.
func TestPause_InvalidTime(t *testing.T) {
	s := newStore(t)
	if err := s.SetSetting(store.SettingPausedSince, "yesterday"); err != nil {
		t.Fatal(err)
	}
	m, _ := startWith(t, s, nil)
	if since, paused := m.Paused(); !paused || time.Since(since) > time.Minute {
		t.Errorf("Expected a pause since the start, got %v, %v", since, paused)
	}
}

// If a change cannot be saved, it does not apply.
func TestChanges_NotSaved(t *testing.T) {
	s := newStore(t)
	m, _ := startWith(t, s, nil)
	s.Close()
	if m.Pause() == nil || m.Disable("a") == nil || m.IsClosed("a") {
		t.Error("Expected errors, and an open pool")
	}
}
