package router

import (
	"testing"
	"time"
)

// The shipped example must parse and keep doing what its comments claim.
func TestExampleRules(t *testing.T) {
	t.Setenv("HYDRA_LIBRARY", "")
	rs, err := Load("../../deploy/rules.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	nowFunc = func() time.Time { return time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { nowFunc = time.Now })

	tests := []struct {
		page, title string
		vars        map[string]string
		rule, want  string
	}{
		{"https://www.example.com/videos/jane-doe--john-roe---a-sample-video---48213.html", "", nil,
			"videos", "videos/example/Jane Doe & John Roe A Sample Video [48213].mp4"},
		{"https://example.org/watch", "Some Show - 07", nil, "episodes", "shows/some-show/Some Show E07.mp4"},
		{"https://a.coursehost.test/v/123456", "Intro", map[string]string{"collection": "lectures"}, "courses", "lectures/Intro.mp4"},
		{"https://a.coursehost.test/v/123456", "", nil, "courses", "inbox/123456.mp4"},
		{"https://news.example.co.uk/a", "Some Title", nil, "default", "example.co.uk/2026-11/Some Title.mp4"},
	}
	for _, tc := range tests {
		rel, m := render(t, rs, tc.page, tc.title, tc.vars, map[string]string{"ext": "mp4"})
		if m.Rule != tc.rule || rel != tc.want {
			t.Errorf("%s: rule=%q path=%q; want %q %q", tc.page, m.Rule, rel, tc.rule, tc.want)
		}
	}
}

// The example must never route anything through a proxy or the pool: a
// proxy that isn't running, or an empty pool, fails every job of that rule.
func TestExampleRulesUseNoProxyOrPool(t *testing.T) {
	t.Setenv("HYDRA_LIBRARY", "")
	rs, err := Load("../../deploy/rules.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rs.Rules {
		if r.Proxy != "" || (r.Pool != "" && r.Pool != PoolOff) {
			t.Errorf("rule %q ships with proxy %q / pool %q", r.Name, r.Proxy, r.Pool)
		}
	}
}
