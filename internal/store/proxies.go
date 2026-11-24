package store

import (
	"context"
	"database/sql"
	"time"
)

// ProxyRow is one pool proxy as persisted (see migrations/0002_proxies.sql).
// Zero times are stored as NULL.
type ProxyRow struct {
	ID, Scheme, Host      string
	Port                  int
	Username, Password    string
	Source                string
	Disabled              bool
	State                 string
	LatencyMS             int64
	Succ, Fail            float64
	TotalOK, TotalFail    int64
	Consec                int
	BPS                   float64
	LastError             string
	DecayAt, LastChecked  time.Time
	LastOK, CooldownUntil time.Time
	DeadSince, AddedAt    time.Time
}

const proxyCols = `id, scheme, host, port, username, password, source, disabled, state, latency_ms,
	succ, fail, total_ok, total_fail, consec, bps, last_error, decay_at, last_checked, last_ok,
	cooldown_until, dead_since, added_at`

// ProxyRows returns every stored proxy.
func (s *Store) ProxyRows(ctx context.Context) ([]ProxyRow, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT `+proxyCols+` FROM proxies`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ProxyRow
	for rows.Next() {
		var p ProxyRow
		var disabled int
		var decay, checked, ok, cool, dead sql.NullInt64
		var added int64
		if err := rows.Scan(&p.ID, &p.Scheme, &p.Host, &p.Port, &p.Username, &p.Password, &p.Source, &disabled,
			&p.State, &p.LatencyMS, &p.Succ, &p.Fail, &p.TotalOK, &p.TotalFail, &p.Consec, &p.BPS, &p.LastError,
			&decay, &checked, &ok, &cool, &dead, &added); err != nil {
			return nil, err
		}
		p.Disabled = disabled != 0
		p.DecayAt, p.LastChecked, p.LastOK = zeroMs(decay), zeroMs(checked), zeroMs(ok)
		p.CooldownUntil, p.DeadSince, p.AddedAt = zeroMs(cool), zeroMs(dead), fromMs(added)
		out = append(out, p)
	}
	return out, rows.Err()
}

// PutProxies upserts rows in one transaction.
func (s *Store) PutProxies(ctx context.Context, rows []ProxyRow) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO proxies (`+proxyCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, p := range rows {
		if _, err := stmt.ExecContext(ctx, p.ID, p.Scheme, p.Host, p.Port, p.Username, p.Password, p.Source,
			boolInt(p.Disabled), p.State, p.LatencyMS, p.Succ, p.Fail, p.TotalOK, p.TotalFail, p.Consec, p.BPS,
			p.LastError, msZero(p.DecayAt), msZero(p.LastChecked), msZero(p.LastOK), msZero(p.CooldownUntil),
			msZero(p.DeadSince), ms(p.AddedAt)); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// DeleteProxies removes rows by id.
func (s *Store) DeleteProxies(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM proxies WHERE id = ?`, id); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// ProxySourceRow is a free-list URL added in the UI.
type ProxySourceRow struct {
	URL, Scheme string
	AddedAt     time.Time
	LastFetch   time.Time // zero: never
	LastError   string
}

// ProxySources returns the stored list URLs, oldest first.
func (s *Store) ProxySources(ctx context.Context) ([]ProxySourceRow, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT url, scheme, added_at, last_fetch, last_error FROM proxy_sources ORDER BY added_at, url`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ProxySourceRow
	for rows.Next() {
		var r ProxySourceRow
		var added int64
		var fetched sql.NullInt64
		if err := rows.Scan(&r.URL, &r.Scheme, &added, &fetched, &r.LastError); err != nil {
			return nil, err
		}
		r.AddedAt, r.LastFetch = fromMs(added), zeroMs(fetched)
		out = append(out, r)
	}
	return out, rows.Err()
}

// PutProxySource inserts or replaces a list URL.
func (s *Store) PutProxySource(ctx context.Context, r ProxySourceRow) error {
	_, err := s.w.ExecContext(ctx, `INSERT OR REPLACE INTO proxy_sources (url, scheme, added_at, last_fetch, last_error) VALUES (?, ?, ?, ?, ?)`,
		r.URL, r.Scheme, ms(r.AddedAt), msZero(r.LastFetch), r.LastError)
	return err
}

// DeleteProxySource removes a list URL (its proxies are the caller's to drop).
func (s *Store) DeleteProxySource(ctx context.Context, url string) error {
	_, err := s.w.ExecContext(ctx, `DELETE FROM proxy_sources WHERE url = ?`, url)
	return err
}

func msZero(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}

func zeroMs(v sql.NullInt64) time.Time {
	if !v.Valid {
		return time.Time{}
	}
	return fromMs(v.Int64)
}
