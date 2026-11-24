package webtest

import (
	"context"
	"errors"
	"strings"

	"github.com/Battleroid/hls-hydra/internal/settings"
	"github.com/Battleroid/hls-hydra/internal/web"
)

// Settings is the real settings manager in memory (nothing persists), with
// the pool settings left out when Pool is false (HYDRA_POOL=off).
type Settings struct {
	M    *settings.Manager
	Pool bool
	// Applied counts the updates that reached subscribers.
	Applied int
}

// NewSettings returns settings with an environment (nil for none).
func NewSettings(env map[string]string, pool bool) *Settings {
	m, err := settings.New(context.Background(), settings.Options{Pool: pool, Getenv: func(k string) string { return env[k] }})
	if err != nil {
		panic(err)
	}
	s := &Settings{M: m, Pool: pool}
	m.Subscribe(func(_, _ settings.Values) { s.Applied++ })
	return s
}

// Fields implements web.Settings.
func (s *Settings) Fields(context.Context) []web.SettingField {
	var out []web.SettingField
	for _, f := range s.M.Fields() {
		if f.Group == settings.GroupPool && !s.Pool {
			continue
		}
		var opts []web.SettingOption
		for _, o := range f.Options {
			opts = append(opts, web.SettingOption{Value: o.Value, Label: o.Label})
		}
		out = append(out, web.SettingField{Key: f.Key, Group: f.Group, Label: f.Label, Help: f.Help, Kind: f.Kind, Value: f.Value,
			Default: f.Default, Env: f.Env, EnvValue: f.EnvValue, Source: f.Source, Min: f.Min, Max: f.Max, Options: opts})
	}
	return out
}

// Update implements web.Settings.
func (s *Settings) Update(ctx context.Context, values map[string]string, reset []string) error {
	if !s.Pool {
		for k := range values {
			if strings.HasPrefix(k, "pool.") {
				return web.SettingErrors{{Key: k, Msg: "the proxy pool is disabled (HYDRA_POOL=off)"}}
			}
		}
	}
	err := s.M.Update(ctx, values, reset)
	var fe settings.Errors
	if errors.As(err, &fe) {
		out := make(web.SettingErrors, len(fe))
		for i, e := range fe {
			out[i] = web.SettingError{Key: e.Key, Msg: e.Msg}
		}
		return out
	}
	return err
}
