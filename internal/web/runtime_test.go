package web_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/web"
	"github.com/Battleroid/hls-hydra/internal/web/webtest"
)

func runtimeEnv(t *testing.T, pool bool, env map[string]string) (*env, *webtest.Settings) {
	t.Helper()
	set := webtest.NewSettings(env, pool)
	e := newEnv(t, func(d *web.Deps) {
		d.Settings = set
		if pool {
			d.Proxies = newFakeProxies()
		}
	})
	e.login()
	return e, set
}

func TestSettingsPageRuntimeSections(t *testing.T) {
	e, _ := runtimeEnv(t, true, map[string]string{"HYDRA_PER_HOST": "4"})
	res, body := e.get("/settings", nil)
	if res.StatusCode != 200 {
		t.Fatalf("GET /settings: %d", res.StatusCode)
	}
	mustContain(t, "settings", body,
		`<section id="downloads">`, `<section id="pool">`, `href="#downloads"`, `href="#pool"`,
		`action="/settings/runtime" data-section`, `name="section" value="downloads"`,
		`name="jobs.total" value="3" min="1" max="32"`, `name="jobs.perHost" value="4"`, "from HYDRA_PER_HOST",
		`name="jobs.bandwidthKiB" value="0"`, "KiB/s",
		`role="switch" class="pb-switch" id="set-pool.enabled" name="pool.enabled" value="on"`, `name="pool.enabled" value="off"`,
		`<option value="fallback" selected>`, `name="pool.checkInterval" value="10m"`,
		"Applies to downloads that start after the change", `>Save</button>`, `>Discard</button>`,
		`href="/proxies"`)
	mustNotContain(t, "settings", body, "disabled by HYDRA_POOL=off", `name="reset"`, "style=")
}

func TestSettingsPagePoolDisabledByEnv(t *testing.T) {
	e, _ := runtimeEnv(t, false, nil)
	_, body := e.get("/settings", nil)
	mustContain(t, "settings", body, `<section id="downloads">`, "The proxy pool is disabled by HYDRA_POOL=off")
	mustNotContain(t, "settings", body, `name="pool.enabled"`, `href="/proxies"`)
	// And the queue page's nav has no Proxies entry either.
	_, body = e.get("/", nil)
	mustNotContain(t, "queue", body, `href="/proxies"`)
	if res, body := e.post("/settings/runtime", url.Values{"section": {"pool"}, "pool.enabled": {"off"}}, nil); res.StatusCode != 400 {
		t.Fatalf("pool section with the pool disabled: %d %s", res.StatusCode, clip(body))
	}
}

func TestSettingsPageWithoutRuntimeSettings(t *testing.T) {
	e := newEnv(t, func(d *web.Deps) { d.Settings = nil })
	e.login()
	_, body := e.get("/settings", nil)
	mustNotContain(t, "settings", body, `<section id="downloads">`, `href="#downloads"`)
	mustContain(t, "settings", body, `<section id="tokens">`)
	if res, _ := e.api("GET", "/api/v1/settings", "", nil); res.StatusCode != 404 {
		t.Fatalf("API without settings: %d", res.StatusCode)
	}
}

func TestSettingsSaveAppliesAndResets(t *testing.T) {
	e, set := runtimeEnv(t, true, map[string]string{"HYDRA_PER_HOST": "4"})
	_, _ = e.get("/settings", nil)
	form := url.Values{"section": {"downloads"}, "jobs.total": {"6"}, "jobs.perHost": {"4"}, "jobs.segments": {"8"}, "jobs.bandwidthKiB": {"0"}}
	res, _ := e.post("/settings/runtime", form, nil)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/settings?saved=downloads#downloads" {
		t.Fatalf("save: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	if v := set.M.Get(); v.Jobs != 6 || v.PerHost != 4 || set.Applied != 1 {
		t.Fatalf("values %+v, applied %d", v, set.Applied)
	}
	_, body := e.get("/settings?saved=downloads", nil)
	mustContain(t, "after save", body, "Saved, applied", `name="jobs.total" value="6"`, `name="reset" value="jobs.total"`,
		"Reset to the default, 3", "saved here · default 3")
	// Untouched fields keep following the environment (perHost was posted unchanged).
	mustNotContain(t, "after save", body, `name="reset" value="jobs.perHost"`)

	// The switch: hidden "off" alone switches the pool off.
	res, _ = e.post("/settings/runtime", url.Values{"section": {"pool"}, "pool.enabled": {"off"}, "pool.direct": {"mix"}}, nil)
	if res.StatusCode != http.StatusSeeOther || set.M.Get().PoolEnabled || set.M.Get().PoolDirect != "mix" {
		t.Fatalf("pool save: %d %+v", res.StatusCode, set.M.Get())
	}
	res, _ = e.post("/settings/runtime", url.Values{"section": {"pool"}, "pool.enabled": {"off", "on"}}, nil)
	if res.StatusCode != http.StatusSeeOther || !set.M.Get().PoolEnabled {
		t.Fatalf("switch back on: %d %+v", res.StatusCode, set.M.Get())
	}

	// Reset drops the saved value.
	res, _ = e.post("/settings/runtime", url.Values{"section": {"downloads"}, "jobs.total": {"6"}, "reset": {"jobs.total"}}, nil)
	if res.StatusCode != http.StatusSeeOther || set.M.Get().Jobs != 3 {
		t.Fatalf("reset: %d %+v", res.StatusCode, set.M.Get())
	}
	_, body = e.get("/settings", nil)
	mustNotContain(t, "after reset", body, `name="reset" value="jobs.total"`)
}

func TestSettingsSaveRejectsBadValuesAndNeedsCSRF(t *testing.T) {
	e, set := runtimeEnv(t, true, nil)
	_, _ = e.get("/settings", nil)
	res, body := e.post("/settings/runtime", url.Values{"section": {"downloads"}, "jobs.total": {"0"}, "jobs.perHost": {"5"}}, nil)
	if res.StatusCode != 400 {
		t.Fatalf("bad value: %d", res.StatusCode)
	}
	mustContain(t, "bad value", body, "want a whole number from 1 to 32", "Nothing was saved", `name="jobs.total" value="0"`, `data-state="error"`, "data-invalid")
	if v := set.M.Get(); v.Jobs != 3 || v.PerHost != 2 {
		t.Fatalf("a bad save changed values: %+v", v)
	}
	if res, _ := e.post("/settings/runtime", url.Values{"section": {"downloads"}, "jobs.total": {"5"}, "_nocsrf": {"1"}}, nil); res.StatusCode != 403 {
		t.Fatalf("no CSRF: %d", res.StatusCode)
	}
	if set.M.Get().Jobs != 3 {
		t.Fatal("a POST without CSRF saved")
	}
}

func TestSettingsAPI(t *testing.T) {
	e, set := runtimeEnv(t, true, nil)
	res, body := e.api("GET", "/api/v1/settings", "", nil)
	if res.StatusCode != 200 {
		t.Fatalf("GET: %d %s", res.StatusCode, body)
	}
	var got struct {
		Settings []web.SettingField `json:"settings"`
		Values   map[string]any     `json:"values"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if got.Values["jobs.perHost"] != float64(2) || got.Values["pool.enabled"] != true || got.Values["pool.direct"] != "fallback" || len(got.Settings) != 11 {
		t.Fatalf("values %v (%d fields)", got.Values, len(got.Settings))
	}
	res, body = e.api("PUT", "/api/v1/settings", `{"values":{"jobs.perHost":5,"pool.enabled":false,"pool.checkInterval":"5m"}}`, nil)
	if res.StatusCode != 200 || !strings.Contains(body, `"jobs.perHost":5`) {
		t.Fatalf("PUT: %d %s", res.StatusCode, body)
	}
	if v := set.M.Get(); v.PerHost != 5 || v.PoolEnabled || v.PoolCheck.String() != "5m0s" {
		t.Fatalf("after PUT %+v", v)
	}
	res, body = e.api("PUT", "/api/v1/settings", `{"values":{"jobs.total":4,"jobs.segments":99}}`, nil)
	if res.StatusCode != 400 || !strings.Contains(body, `"key":"jobs.segments"`) || set.M.Get().Jobs != 3 {
		t.Fatalf("bad PUT: %d %s %+v", res.StatusCode, body, set.M.Get())
	}
	if res, _ = e.api("PUT", "/api/v1/settings", `{"reset":["jobs.perHost"]}`, nil); res.StatusCode != 200 || set.M.Get().PerHost != 2 {
		t.Fatalf("reset PUT: %d", res.StatusCode)
	}
	if res, _ = e.api("PUT", "/api/v1/settings", `{"values":{"jobs.total":4}}`, map[string]string{"Authorization": ""}); res.StatusCode != 401 {
		t.Fatalf("PUT without a token: %d", res.StatusCode)
	}
}

func TestQueueTileShowsSlots(t *testing.T) {
	e, _ := runtimeEnv(t, true, nil)
	e.seedJob("Running one", core.StatusDownloading)
	_, body := e.get("/", nil)
	mustContain(t, "queue", body, `data-stat="slots" title="2 per site">1 of 3 slots`)
}
