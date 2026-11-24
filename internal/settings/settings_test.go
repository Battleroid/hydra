package settings

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/store"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "hydra.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func field(m *Manager, key string) Field {
	for _, f := range m.Fields() {
		if f.Key == key {
			return f
		}
	}
	return Field{}
}

func TestPrecedenceDefaultEnvSaved(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	m, err := New(ctx, Options{Store: st, Getenv: env(map[string]string{"HYDRA_PER_HOST": "4"}), Pool: true})
	if err != nil {
		t.Fatal(err)
	}
	v := m.Get()
	if v.Jobs != 3 || v.PerHost != 4 || v.PoolDirect != DirectFallback || !v.PoolEnabled || v.PoolCheck != 10*time.Minute {
		t.Fatalf("values %+v", v)
	}
	if f := field(m, JobsTotal); f.Source != SourceDefault {
		t.Errorf("jobs.total source %s", f.Source)
	}
	if f := field(m, JobsPerHost); f.Source != SourceEnv || f.EnvValue != "4" {
		t.Errorf("perHost %+v", f)
	}
	if err := m.Update(ctx, map[string]string{JobsPerHost: "6", PoolEnabled: "off", PoolCheckEvery: "90s"}, nil); err != nil {
		t.Fatal(err)
	}
	if v := m.Get(); v.PerHost != 6 || v.PoolEnabled || v.PoolCheck != 90*time.Second {
		t.Fatalf("after update %+v", v)
	}
	if f := field(m, JobsPerHost); f.Source != SourceSaved || f.Value != "6" {
		t.Errorf("perHost %+v", f)
	}
	// A restart keeps the saved values over the environment.
	m2, err := New(ctx, Options{Store: st, Getenv: env(map[string]string{"HYDRA_PER_HOST": "4"}), Pool: true})
	if err != nil {
		t.Fatal(err)
	}
	if v := m2.Get(); v.PerHost != 6 || v.PoolEnabled || v.PoolCheck != 90*time.Second {
		t.Fatalf("after restart %+v", v)
	}
	if f := field(m2, PoolCheckEvery); f.Value != "1m30s" {
		t.Errorf("check interval text %q", f.Value)
	}
	// Reset drops the saved value: the environment applies again.
	if err := m2.Update(ctx, nil, []string{JobsPerHost}); err != nil {
		t.Fatal(err)
	}
	if f := field(m2, JobsPerHost); f.Source != SourceEnv || m2.Get().PerHost != 4 {
		t.Errorf("after reset %+v", f)
	}
	rows, _ := st.Settings(ctx)
	if _, ok := rows[JobsPerHost]; ok {
		t.Error("reset left the row")
	}
	if string(rows[PoolEnabled]) != "false" {
		t.Errorf("stored bool %s", rows[PoolEnabled])
	}
}

func TestUpdateIsAllOrNothing(t *testing.T) {
	ctx := context.Background()
	m, err := New(ctx, Options{Store: openStore(t)})
	if err != nil {
		t.Fatal(err)
	}
	err = m.Update(ctx, map[string]string{JobsTotal: "8", JobsPerHost: "33", PoolDirect: "sometimes", "nope": "1"}, nil)
	var fe Errors
	if !errors.As(err, &fe) || !errors.Is(err, core.ErrInvalid) || len(fe) != 3 {
		t.Fatalf("err %v", err)
	}
	if m.Get().Jobs != 3 {
		t.Fatal("a valid value was saved alongside invalid ones")
	}
	for _, bad := range []map[string]string{
		{JobsTotal: "0"}, {JobsSegments: "x"}, {JobsBandwidth: "-1"}, {PoolCheckEvery: "5s"}, {PoolCheckEvery: "25h"},
		{PoolMax: "9"}, {PoolSpread: "65"}, {PoolEnabled: "maybe"}, {PoolDefault: "both"},
	} {
		if err := m.Update(ctx, bad, nil); !errors.Is(err, core.ErrInvalid) {
			t.Errorf("%v accepted", bad)
		}
	}
}

func TestSubscribersSeeTheChangeBeforeUpdateReturns(t *testing.T) {
	ctx := context.Background()
	m, err := New(ctx, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var calls []Values
	m.Subscribe(func(old, cur Values) { calls = append(calls, old, cur) })
	if err := m.Update(ctx, map[string]string{JobsTotal: "5"}, nil); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[0].Jobs != 3 || calls[1].Jobs != 5 {
		t.Fatalf("calls %+v", calls)
	}
	_ = m.Update(ctx, map[string]string{JobsTotal: "5"}, nil) // no change: no call
	if len(calls) != 2 {
		t.Fatalf("notified without a change: %d", len(calls))
	}
}

func TestBadEnvironmentAndStaleSavedValue(t *testing.T) {
	ctx := context.Background()
	if _, err := New(ctx, Options{Getenv: env(map[string]string{"HYDRA_POOL_DIRECT": "always"})}); err == nil {
		t.Fatal("bad HYDRA_POOL_DIRECT accepted")
	}
	st := openStore(t)
	_ = st.PutSettings(ctx, map[string]json.RawMessage{JobsTotal: json.RawMessage("99"), JobsPerHost: json.RawMessage(`"5"`)}, nil)
	var logged int
	m, err := New(ctx, Options{Store: st, Logf: func(string, ...any) { logged++ }})
	if err != nil {
		t.Fatal(err)
	}
	if v := m.Get(); v.Jobs != 3 || v.PerHost != 5 || logged != 1 {
		t.Fatalf("values %+v logged %d", v, logged)
	}
}
