package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "hydra.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestJobRoundTripAndFilters(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for i := range 5 {
		j := &core.Job{
			ID: fmt.Sprintf("j%d", i), Status: core.StatusQueued, Host: "a.test",
			Title:     fmt.Sprintf("Title %d_x", i),
			Request:   core.Request{PageURL: fmt.Sprintf("https://a.test/v/%d", i), Vars: map[string]string{"k": "v"}},
			CreatedAt: base.Add(time.Duration(i) * time.Minute), UpdatedAt: base,
		}
		if i == 3 {
			j.Status, j.Host, j.Hidden = core.StatusFailed, "b.test", true
		}
		if i == 4 {
			j.Status = core.StatusDone
			j.Resolved = &core.Resolved{Kind: core.KindDirect, URL: "https://cdn/x.mp4", Height: 720}
			end := base.Add(time.Hour)
			j.EndedAt, j.Size = &end, 1234
		}
		if err := s.PutJob(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.GetJob(ctx, "j4")
	if err != nil {
		t.Fatal(err)
	}
	if got.Resolved == nil || got.Resolved.Height != 720 || got.Request.Vars["k"] != "v" || got.EndedAt == nil {
		t.Fatalf("round trip lost fields: %+v", got)
	}
	if _, err := s.GetJob(ctx, "nope"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}

	jobs, total, err := s.ListJobs(ctx, Filter{})
	if err != nil || total != 4 || jobs[0].ID != "j4" {
		t.Fatalf("default list: total=%d first=%v err=%v", total, jobs, err)
	}
	_, total, _ = s.ListJobs(ctx, Filter{ShowHidden: true, Status: []core.Status{core.StatusFailed}})
	if total != 1 {
		t.Fatalf("failed+hidden: %d", total)
	}
	// LIKE wildcards in the query are literal.
	_, total, _ = s.ListJobs(ctx, Filter{Query: "2_x"})
	if total != 1 {
		t.Fatalf("query: %d", total)
	}
	_, total, _ = s.ListJobs(ctx, Filter{Query: "%"})
	if total != 0 {
		t.Fatalf("escaped %%: %d", total)
	}
	b, _ := s.BytesSince(ctx, base)
	if b != 1234 {
		t.Fatalf("bytes: %d", b)
	}
	if err := s.DeleteJob(ctx, "j4"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteJob(ctx, "j4"); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestLogsPrunedAndOrdered(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	if err := s.PutJob(ctx, &core.Job{ID: "j", Status: core.StatusQueued, Request: core.Request{PageURL: "https://x"}, CreatedAt: time.Now(), UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	var lines []core.LogLine
	for i := range MaxLogsPerJob + 10 {
		lines = append(lines, core.LogLine{JobID: "j", At: time.Now(), Level: "info", Msg: fmt.Sprint(i)})
	}
	if err := s.AddLogs(ctx, lines); err != nil {
		t.Fatal(err)
	}
	got, err := s.Logs(ctx, "j", MaxLogsPerJob)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != MaxLogsPerJob || got[0].Msg != "10" || got[len(got)-1].Msg != fmt.Sprint(MaxLogsPerJob+9) {
		t.Fatalf("got %d lines, first %q last %q", len(got), got[0].Msg, got[len(got)-1].Msg)
	}
	if err := s.PutAttempt(ctx, core.Attempt{JobID: "j", N: 1, StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	end := time.Now()
	if err := s.PutAttempt(ctx, core.Attempt{JobID: "j", N: 1, StartedAt: time.Now(), EndedAt: &end, Error: "boom"}); err != nil {
		t.Fatal(err)
	}
	as, _ := s.Attempts(ctx, "j")
	if len(as) != 1 || as[0].Error != "boom" || as[0].EndedAt == nil {
		t.Fatalf("attempts: %+v", as)
	}
	// Cascade.
	if err := s.DeleteJob(ctx, "j"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Logs(ctx, "j", 10); len(got) != 0 {
		t.Fatal("logs not cascaded")
	}
}

func TestTokens(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	ts := NewTokenService(s, []string{" envsecret ", ""})
	plain, info, err := ts.Create(ctx, "userscript")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ts.Check(ctx, plain); err != nil || got.ID != info.ID || got.LastUsed == nil {
		t.Fatalf("check minted: %+v %v", got, err)
	}
	if got, err := ts.Check(ctx, "envsecret"); err != nil || !got.FromEnv {
		t.Fatalf("check env: %+v %v", got, err)
	}
	if _, err := ts.Check(ctx, plain+"x"); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("wrong token accepted")
	}
	list, _ := ts.List(ctx)
	if len(list) != 2 {
		t.Fatalf("list: %+v", list)
	}
	if err := ts.Revoke(ctx, list[0].ID); !errors.Is(err, core.ErrInvalid) {
		t.Fatal("env token revoked")
	}
	if err := ts.Revoke(ctx, info.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.Check(ctx, plain); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("revoked token accepted")
	}
}
