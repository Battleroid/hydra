package config

import (
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestDefaultsAndValidation(t *testing.T) {
	c, err := FromEnv(env(map[string]string{"HYDRA_ADMIN_PASSWORD": "pw", "HYDRA_API_TOKENS": "a, b,,c"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Concurrency != 3 || c.PerHost != 2 || !c.SkipAds || len(c.APITokens) != 3 || c.RulesPath() != "/config/rules.yaml" {
		t.Fatalf("defaults: %+v", c)
	}
	_, err = FromEnv(env(map[string]string{
		"HYDRA_CONCURRENCY": "0", "HYDRA_PROXY": "ftp://x:1", "HYDRA_PUBLIC_URL": "nope", "HYDRA_SESSION_KEY": "short",
	}))
	for _, want := range []string{"HYDRA_CONCURRENCY", "HYDRA_PROXY", "HYDRA_PUBLIC_URL", "HYDRA_SESSION_KEY", "HYDRA_ADMIN_PASSWORD"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("missing %s in %v", want, err)
		}
	}
	if _, err := FromEnv(env(map[string]string{"HYDRA_INSECURE_NO_AUTH": "1"})); err != nil {
		t.Fatalf("insecure mode: %v", err)
	}
}

func TestSessionKeyPersists(t *testing.T) {
	dir := t.TempDir()
	a := Config{DataDir: dir}
	if err := a.EnsureSessionKey(); err != nil || len(a.SessionKey) != 32 {
		t.Fatal(err)
	}
	b := Config{DataDir: dir}
	if err := b.EnsureSessionKey(); err != nil || string(a.SessionKey) != string(b.SessionKey) {
		t.Fatal("key not reused")
	}
}
