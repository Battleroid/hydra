package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/proxypool"
	"github.com/Battleroid/hls-hydra/internal/settings"
	"github.com/Battleroid/hls-hydra/internal/web"
)

/* --- runtime settings → pool and web --------------------------------- */

func poolLive(v settings.Values) proxypool.Live {
	return proxypool.Live{Enabled: v.PoolEnabled, PerProxy: v.PoolPerProxy, Max: v.PoolMax, CheckInterval: v.PoolCheck}
}

// settingsAdapter serves the settings page. With HYDRA_POOL=off the pool
// settings are not offered and cannot be changed.
type settingsAdapter struct {
	m    *settings.Manager
	pool bool
}

var _ web.Settings = settingsAdapter{}

func (a settingsAdapter) Fields(context.Context) []web.SettingField {
	var out []web.SettingField
	for _, f := range a.m.Fields() {
		if f.Group == settings.GroupPool && !a.pool {
			continue
		}
		opts := make([]web.SettingOption, len(f.Options))
		for i, o := range f.Options {
			opts[i] = web.SettingOption{Value: o.Value, Label: o.Label}
		}
		out = append(out, web.SettingField{
			Key: f.Key, Group: f.Group, Label: f.Label, Help: f.Help, Kind: f.Kind, Value: f.Value,
			Default: f.Default, Env: f.Env, EnvValue: f.EnvValue, Source: f.Source, Min: f.Min, Max: f.Max, Options: opts,
		})
	}
	return out
}

func (a settingsAdapter) Update(ctx context.Context, values map[string]string, reset []string) error {
	if !a.pool {
		var bad web.SettingErrors
		for k := range values {
			if strings.HasPrefix(k, "pool.") {
				bad = append(bad, web.SettingError{Key: k, Msg: "the proxy pool is disabled (HYDRA_POOL=off)"})
			}
		}
		for _, k := range reset {
			if strings.HasPrefix(k, "pool.") {
				bad = append(bad, web.SettingError{Key: k, Msg: "the proxy pool is disabled (HYDRA_POOL=off)"})
			}
		}
		if len(bad) > 0 {
			return bad
		}
	}
	err := a.m.Update(ctx, values, reset)
	var fe settings.Errors
	if errors.As(err, &fe) {
		out := make(web.SettingErrors, len(fe))
		for i, e := range fe {
			out[i] = web.SettingError{Key: e.Key, Msg: e.Msg}
		}
		return out
	}
	if err != nil && errors.Is(err, core.ErrInvalid) {
		return fmt.Errorf("settings: %w", err)
	}
	return err
}
