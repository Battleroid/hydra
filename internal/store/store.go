// Package store persists jobs, attempts, logs and API tokens in SQLite.
//
// SQLite allows one writer at a time, so writes go through a single-connection
// pool and reads through a separate read-only pool. Live progress is kept in
// memory by the queue and only persisted on state changes.
package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// MaxLogsPerJob caps the log rows kept per job; older rows are pruned.
const MaxLogsPerJob = 2000

// Store wraps the database pools.
type Store struct {
	w *sql.DB
	r *sql.DB
}

// Open opens (creating if needed) the database at file and migrates it.
func Open(ctx context.Context, file string) (*Store, error) {
	common := []string{"busy_timeout(10000)", "foreign_keys(1)", "synchronous(NORMAL)"}
	w, err := open(ctx, file, append([]string{"journal_mode(WAL)"}, common...), true)
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	w.SetMaxIdleConns(1)
	s := &Store{w: w}
	if err := s.migrate(ctx); err != nil {
		_ = w.Close()
		return nil, err
	}
	r, err := open(ctx, file, append(common, "query_only(1)"), false)
	if err != nil {
		_ = w.Close()
		return nil, err
	}
	r.SetMaxOpenConns(8)
	s.r = r
	return s, nil
}

func open(ctx context.Context, file string, pragmas []string, immediate bool) (*sql.DB, error) {
	q := url.Values{}
	for _, p := range pragmas {
		q.Add("_pragma", p)
	}
	if immediate {
		q.Set("_txlock", "immediate")
	}
	d, err := sql.Open("sqlite", "file:"+file+"?"+q.Encode())
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", file, err)
	}
	if err := d.PingContext(ctx); err != nil {
		_ = d.Close()
		return nil, fmt.Errorf("open %s: %w", file, err)
	}
	return d, nil
}

// Close closes both pools.
func (s *Store) Close() error { return errors.Join(s.r.Close(), s.w.Close()) }

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.w.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (name TEXT PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return err
	}
	names, err := fs.Glob(migrationFS, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	for _, name := range names {
		var n int
		if err := s.w.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations WHERE name = ?`, name).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		body, err := migrationFS.ReadFile(name)
		if err != nil {
			return err
		}
		tx, err := s.w.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, string(body)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migrate %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(name, applied_at) VALUES (?, ?)`, name, ms(time.Now())); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

/* ------------------------------------------------------------------ */
/* jobs                                                                */
/* ------------------------------------------------------------------ */

const jobCols = `id, status, host, title, page_url, rule, dest_path, error, attempts, hidden, size,
	request, resolved, progress, created_at, updated_at, started_at, ended_at`

// PutJob inserts or replaces a job row.
func (s *Store) PutJob(ctx context.Context, j *core.Job) error {
	req, err := json.Marshal(j.Request)
	if err != nil {
		return err
	}
	var res, prog any
	if j.Resolved != nil {
		b, err := json.Marshal(j.Resolved)
		if err != nil {
			return err
		}
		res = string(b)
	}
	if b, err := json.Marshal(j.Progress); err == nil {
		prog = string(b)
	}
	_, err = s.w.ExecContext(ctx, `INSERT INTO jobs (`+jobCols+`)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET status=excluded.status, host=excluded.host, title=excluded.title,
		page_url=excluded.page_url, rule=excluded.rule, dest_path=excluded.dest_path, error=excluded.error,
		attempts=excluded.attempts, hidden=excluded.hidden, size=excluded.size, request=excluded.request,
		resolved=excluded.resolved, progress=excluded.progress, updated_at=excluded.updated_at,
		started_at=excluded.started_at, ended_at=excluded.ended_at`,
		j.ID, string(j.Status), j.Host, j.Title, j.Request.PageURL, j.Rule, j.DestPath, j.Error,
		j.Attempts, boolInt(j.Hidden), j.Size, string(req), res, prog,
		ms(j.CreatedAt), ms(j.UpdatedAt), msPtr(j.StartedAt), msPtr(j.EndedAt))
	return err
}

type scanner interface{ Scan(dest ...any) error }

func scanJob(sc scanner) (*core.Job, error) {
	var (
		j                core.Job
		status, req      string
		res, prog        sql.NullString
		hidden           int
		created, updated int64
		started, ended   sql.NullInt64
		pageURL          string
	)
	if err := sc.Scan(&j.ID, &status, &j.Host, &j.Title, &pageURL, &j.Rule, &j.DestPath, &j.Error,
		&j.Attempts, &hidden, &j.Size, &req, &res, &prog, &created, &updated, &started, &ended); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, core.ErrNotFound
		}
		return nil, err
	}
	j.Status = core.Status(status)
	j.Hidden = hidden != 0
	if err := json.Unmarshal([]byte(req), &j.Request); err != nil {
		return nil, fmt.Errorf("job %s request: %w", j.ID, err)
	}
	if res.Valid {
		j.Resolved = &core.Resolved{}
		if err := json.Unmarshal([]byte(res.String), j.Resolved); err != nil {
			return nil, fmt.Errorf("job %s resolved: %w", j.ID, err)
		}
	}
	if prog.Valid {
		_ = json.Unmarshal([]byte(prog.String), &j.Progress)
	}
	j.CreatedAt = fromMs(created)
	j.UpdatedAt = fromMs(updated)
	j.StartedAt = fromMsNull(started)
	j.EndedAt = fromMsNull(ended)
	return &j, nil
}

// GetJob returns one job or core.ErrNotFound.
func (s *Store) GetJob(ctx context.Context, id string) (*core.Job, error) {
	return scanJob(s.r.QueryRowContext(ctx, `SELECT `+jobCols+` FROM jobs WHERE id = ?`, id))
}

// Filter narrows and orders ListJobs. Its fields are those of web.JobFilter,
// in the same order, so queue.Manager.List converts one to the other.
type Filter struct {
	Status     []core.Status
	Host       string   // exact host
	Hosts      []string // any of these hosts
	NotHosts   []string
	Rules      []string // any of these rule names (case-insensitive)
	NotRules   []string
	Kinds      []string // any of hls, dash, direct; "" is a job with no resolved media yet
	NotKinds   []string
	AddedIn    [][2]time.Time // [from, to) created-at windows; a zero end is open. All must hold.
	AddedNot   [][2]time.Time // none may hold
	SizeIn     [][2]int64     // [min, max] bytes, inclusive; a negative max is open. All must hold.
	SizeNot    [][2]int64     // none may hold
	Query      string         // free text over title, page URL, dest path
	Terms      []string       // more free text, each its own substring
	NotTerms   []string       // free text that must not occur
	ShowHidden bool
	Sort       string // a key of SortKeys; anything else lists newest first
	Desc       bool
	Limit      int
	Offset     int
}

// SortKeys are the columns ListJobs can order by, in the order the UI shows them.
var SortKeys = []string{"title", "host", "status", "size", "dest", "added", "updated"}

// kindExpr is the job's media kind; it matches the jobs_kind index.
const kindExpr = `COALESCE(json_extract(resolved, '$.kind'), '')`

// statusRank orders statuses by how much they need attention: running, then
// waiting, then stopped, then finished.
const statusRank = `CASE status WHEN 'downloading' THEN 0 WHEN 'muxing' THEN 1 WHEN 'resolving' THEN 2
	WHEN 'queued' THEN 3 WHEN 'paused' THEN 4 WHEN 'failed' THEN 5 WHEN 'done' THEN 6 ELSE 7 END`

// orderBy is the ORDER BY clause for a sort key. The clause is picked from
// literals; the key is never put into SQL. Unknown keys (and no key) list newest first. Every
// order ends in the id so that pages never repeat or skip a row.
func orderBy(key string, desc bool) string {
	dir := "ASC"
	if desc {
		dir = "DESC"
	}
	var expr string
	switch key {
	case "title":
		expr = "title COLLATE NOCASE"
	case "host":
		expr = "host"
	case "status":
		expr = statusRank
	case "size":
		expr = "size"
	case "dest":
		expr = "dest_path COLLATE NOCASE"
	case "updated":
		expr = "updated_at"
	case "added":
		return " ORDER BY created_at " + dir + ", id " + dir
	default: // newest first, whatever the direction
		return " ORDER BY created_at DESC, id DESC"
	}
	// Ties go newest first whichever way the column runs.
	return " ORDER BY " + expr + " " + dir + ", created_at DESC, id DESC"
}

// inList is "col IN (?,?)" (or NOT IN) and its arguments.
func inList(col string, vals []string, not bool) (string, []any) {
	ph := make([]string, len(vals))
	args := make([]any, len(vals))
	for i, v := range vals {
		ph[i], args[i] = "?", v
	}
	op := " IN ("
	if not {
		op = " NOT IN ("
	}
	return col + op + strings.Join(ph, ",") + ")", args
}

// ListJobs returns a page of jobs in the filter's order (newest first by
// default) and the total match count.
func (s *Store) ListJobs(ctx context.Context, f Filter) ([]core.Job, int, error) {
	var where []string
	var args []any
	add := func(clause string, a ...any) {
		where = append(where, clause)
		args = append(args, a...)
	}
	if len(f.Status) > 0 {
		ph := make([]string, len(f.Status))
		for i, st := range f.Status {
			ph[i] = "?"
			args = append(args, string(st))
		}
		where = append(where, "status IN ("+strings.Join(ph, ",")+")")
	}
	if f.Host != "" {
		add("host = ?", f.Host)
	}
	for _, c := range []struct {
		col  string
		vals []string
		not  bool
	}{
		{"host", f.Hosts, false}, {"host", f.NotHosts, true},
		{"rule COLLATE NOCASE", f.Rules, false}, {"rule COLLATE NOCASE", f.NotRules, true},
		{kindExpr, f.Kinds, false}, {kindExpr, f.NotKinds, true},
	} {
		if len(c.vals) > 0 {
			clause, a := inList(c.col, c.vals, c.not)
			add(clause, a...)
		}
	}
	window := func(w [2]time.Time, not bool) {
		var parts []string
		var a []any
		if !w[0].IsZero() {
			parts, a = append(parts, "created_at >= ?"), append(a, ms(w[0]))
		}
		if !w[1].IsZero() {
			parts, a = append(parts, "created_at < ?"), append(a, ms(w[1]))
		}
		if len(parts) == 0 {
			return
		}
		clause := "(" + strings.Join(parts, " AND ") + ")"
		if not {
			clause = "NOT " + clause
		}
		add(clause, a...)
	}
	for _, w := range f.AddedIn {
		window(w, false)
	}
	for _, w := range f.AddedNot {
		window(w, true)
	}
	span := func(r [2]int64, not bool) {
		clause, a := "(size >= ?", []any{r[0]}
		if r[1] >= 0 {
			clause, a = clause+" AND size <= ?", append(a, r[1])
		}
		clause += ")"
		if not {
			clause = "NOT " + clause
		}
		add(clause, a...)
	}
	for _, r := range f.SizeIn {
		span(r, false)
	}
	for _, r := range f.SizeNot {
		span(r, true)
	}
	const textCols = `(title LIKE ? ESCAPE '\' OR page_url LIKE ? ESCAPE '\' OR dest_path LIKE ? ESCAPE '\')`
	text := func(term string, not bool) {
		term = strings.TrimSpace(term)
		if term == "" {
			return
		}
		like := "%" + escapeLike(term) + "%"
		clause := textCols
		if not {
			clause = "NOT " + textCols
		}
		add(clause, like, like, like)
	}
	text(f.Query, false)
	for _, t := range f.Terms {
		text(t, false)
	}
	for _, t := range f.NotTerms {
		text(t, true)
	}
	if !f.ShowHidden {
		where = append(where, "hidden = 0")
	}
	clause := ""
	if len(where) > 0 {
		clause = " WHERE " + strings.Join(where, " AND ")
	}
	var total int
	if err := s.r.QueryRowContext(ctx, `SELECT count(*) FROM jobs`+clause, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := s.r.QueryContext(ctx, `SELECT `+jobCols+` FROM jobs`+clause+orderBy(f.Sort, f.Desc)+` LIMIT ? OFFSET ?`,
		append(args, limit, max(f.Offset, 0))...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	var out []core.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, *j)
	}
	return out, total, rows.Err()
}

// JobsByStatus returns all jobs in the given states, oldest first (for
// rebuilding the in-memory queue at startup).
func (s *Store) JobsByStatus(ctx context.Context, sts ...core.Status) ([]core.Job, error) {
	if len(sts) == 0 {
		return nil, nil
	}
	ph := make([]string, len(sts))
	args := make([]any, len(sts))
	for i, st := range sts {
		ph[i], args[i] = "?", string(st)
	}
	rows, err := s.r.QueryContext(ctx, `SELECT `+jobCols+` FROM jobs WHERE status IN (`+strings.Join(ph, ",")+`) ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []core.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, rows.Err()
}

// DeleteJob removes a job and (by cascade) its attempts and logs.
func (s *Store) DeleteJob(ctx context.Context, id string) error {
	res, err := s.w.ExecContext(ctx, `DELETE FROM jobs WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return core.ErrNotFound
	}
	return nil
}

// Counts returns jobs per status (hidden included).
func (s *Store) Counts(ctx context.Context) (map[core.Status]int, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT status, count(*) FROM jobs GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[core.Status]int{}
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[core.Status(st)] = n
	}
	return out, rows.Err()
}

// BytesSince sums final sizes of jobs that finished at or after t.
func (s *Store) BytesSince(ctx context.Context, t time.Time) (int64, error) {
	var n sql.NullInt64
	err := s.r.QueryRowContext(ctx, `SELECT sum(size) FROM jobs WHERE status = ? AND ended_at >= ?`, string(core.StatusDone), ms(t)).Scan(&n)
	return n.Int64, err
}

/* ------------------------------------------------------------------ */
/* attempts and logs                                                   */
/* ------------------------------------------------------------------ */

// PutAttempt inserts or updates an attempt.
func (s *Store) PutAttempt(ctx context.Context, a core.Attempt) error {
	_, err := s.w.ExecContext(ctx, `INSERT INTO attempts (job_id, n, started_at, ended_at, resolver, media_url, error)
		VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(job_id, n) DO UPDATE SET ended_at=excluded.ended_at, resolver=excluded.resolver,
		media_url=excluded.media_url, error=excluded.error`,
		a.JobID, a.N, ms(a.StartedAt), msPtr(a.EndedAt), a.Resolver, a.MediaURL, a.Error)
	return err
}

// Attempts lists a job's attempts, oldest first.
func (s *Store) Attempts(ctx context.Context, jobID string) ([]core.Attempt, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT job_id, n, started_at, ended_at, resolver, media_url, error FROM attempts WHERE job_id = ? ORDER BY n`, jobID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []core.Attempt
	for rows.Next() {
		var a core.Attempt
		var started int64
		var ended sql.NullInt64
		if err := rows.Scan(&a.JobID, &a.N, &started, &ended, &a.Resolver, &a.MediaURL, &a.Error); err != nil {
			return nil, err
		}
		a.StartedAt = fromMs(started)
		a.EndedAt = fromMsNull(ended)
		out = append(out, a)
	}
	return out, rows.Err()
}

// AddLogs appends log lines and prunes each touched job to MaxLogsPerJob.
func (s *Store) AddLogs(ctx context.Context, lines []core.LogLine) error {
	if len(lines) == 0 {
		return nil
	}
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	touched := map[string]bool{}
	for _, l := range lines {
		if _, err := tx.ExecContext(ctx, `INSERT INTO logs (job_id, at, level, msg) VALUES (?,?,?,?)`, l.JobID, ms(l.At), l.Level, l.Msg); err != nil {
			return err
		}
		touched[l.JobID] = true
	}
	for id := range touched {
		if _, err := tx.ExecContext(ctx, `DELETE FROM logs WHERE job_id = ? AND id <= (
			SELECT id FROM logs WHERE job_id = ? ORDER BY id DESC LIMIT 1 OFFSET ?)`, id, id, MaxLogsPerJob); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Logs returns the newest limit lines for a job, oldest first.
func (s *Store) Logs(ctx context.Context, jobID string, limit int) ([]core.LogLine, error) {
	if limit <= 0 || limit > MaxLogsPerJob {
		limit = 500
	}
	rows, err := s.r.QueryContext(ctx, `SELECT job_id, at, level, msg FROM (
		SELECT id, job_id, at, level, msg FROM logs WHERE job_id = ? ORDER BY id DESC LIMIT ?) ORDER BY id`, jobID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []core.LogLine
	for rows.Next() {
		var l core.LogLine
		var at int64
		if err := rows.Scan(&l.JobID, &at, &l.Level, &l.Msg); err != nil {
			return nil, err
		}
		l.At = fromMs(at)
		out = append(out, l)
	}
	return out, rows.Err()
}

/* ------------------------------------------------------------------ */
/* tokens                                                              */
/* ------------------------------------------------------------------ */

// TokenRow is a stored API token.
type TokenRow struct {
	ID, Name, Prefix, Hash string
	CreatedAt              time.Time
	LastUsed               *time.Time
}

// PutToken inserts a token.
func (s *Store) PutToken(ctx context.Context, t TokenRow) error {
	_, err := s.w.ExecContext(ctx, `INSERT INTO tokens (id, name, prefix, hash, created_at) VALUES (?,?,?,?,?)`,
		t.ID, t.Name, t.Prefix, t.Hash, ms(t.CreatedAt))
	return err
}

// Tokens lists tokens, newest first.
func (s *Store) Tokens(ctx context.Context) ([]TokenRow, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT id, name, prefix, hash, created_at, last_used FROM tokens ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []TokenRow
	for rows.Next() {
		var t TokenRow
		var created int64
		var used sql.NullInt64
		if err := rows.Scan(&t.ID, &t.Name, &t.Prefix, &t.Hash, &created, &used); err != nil {
			return nil, err
		}
		t.CreatedAt = fromMs(created)
		t.LastUsed = fromMsNull(used)
		out = append(out, t)
	}
	return out, rows.Err()
}

// TokenByHash finds a token by its hash.
func (s *Store) TokenByHash(ctx context.Context, hash string) (TokenRow, error) {
	var t TokenRow
	var created int64
	var used sql.NullInt64
	err := s.r.QueryRowContext(ctx, `SELECT id, name, prefix, hash, created_at, last_used FROM tokens WHERE hash = ?`, hash).
		Scan(&t.ID, &t.Name, &t.Prefix, &t.Hash, &created, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return t, core.ErrNotFound
	}
	t.CreatedAt = fromMs(created)
	t.LastUsed = fromMsNull(used)
	return t, err
}

// TouchToken records a token use.
func (s *Store) TouchToken(ctx context.Context, id string, at time.Time) error {
	_, err := s.w.ExecContext(ctx, `UPDATE tokens SET last_used = ? WHERE id = ?`, ms(at), id)
	return err
}

// DeleteToken removes a token.
func (s *Store) DeleteToken(ctx context.Context, id string) error {
	res, err := s.w.ExecContext(ctx, `DELETE FROM tokens WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return core.ErrNotFound
	}
	return nil
}

/* ------------------------------------------------------------------ */
/* helpers                                                             */
/* ------------------------------------------------------------------ */

func ms(t time.Time) int64 { return t.UnixMilli() }

func msPtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UnixMilli()
}

func fromMs(v int64) time.Time { return time.UnixMilli(v).UTC() }

func fromMsNull(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := fromMs(v.Int64)
	return &t
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
