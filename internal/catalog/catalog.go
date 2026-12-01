// Package catalog is a small SQLite table of every tablet document the flows
// have seen, so a pass downloads only what it should: a doc whose cloud
// listing changed since its last download, that is not ignored and is not
// waiting out a retry. It also keeps that retry backoff across restarts and
// shows what is tracked (`paperloop docs`).
//
// The state file (internal/state) still does duplicate protection for pages
// and routed items; the catalog only decides what is downloaded.
package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rahutchinson/paper-loop/internal/core"

	_ "modernc.org/sqlite" // pure Go: no cgo on the server
)

// Status values.
const (
	Active  = "active"  // downloaded when its listing changes
	Ignored = "ignored" // never downloaded (`paperloop docs ignore`)
	Gone    = "gone"    // no longer in its folder (moved or deleted on the tablet)
)

const schema = `
CREATE TABLE IF NOT EXISTS docs (
	scope            TEXT NOT NULL,           -- flow: sketch, sketch-markup
	id               TEXT NOT NULL,           -- backend id (rmapi uuid)
	name             TEXT NOT NULL,
	folder           TEXT NOT NULL,
	status           TEXT NOT NULL DEFAULT 'active',
	modified         TEXT NOT NULL DEFAULT '', -- cloud modified time, last listing
	fetched_modified TEXT NOT NULL DEFAULT '', -- cloud modified time at the last good download
	fetched_at       TEXT NOT NULL DEFAULT '',
	downloads        INTEGER NOT NULL DEFAULT 0,
	result           TEXT NOT NULL DEFAULT '', -- last outcome, one line
	last_error       TEXT NOT NULL DEFAULT '',
	fails            INTEGER NOT NULL DEFAULT 0,
	retry_at         TEXT NOT NULL DEFAULT '',
	force            INTEGER NOT NULL DEFAULT 0, -- download on the next pass even if unchanged
	first_seen       TEXT NOT NULL,
	last_seen        TEXT NOT NULL,
	PRIMARY KEY (scope, id)
);`

// DB is the catalog. Safe for concurrent use and shared by several
// processes (watch, CLI commands): WAL + busy timeout.
type DB struct {
	db  *sql.DB
	now func() time.Time
}

// Open opens (creating if needed) the catalog at path.
func Open(path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("catalog %s: %w", path, err)
	}
	return &DB{db: db, now: time.Now}, nil
}

// SetClock replaces time.Now (tests).
func (c *DB) SetClock(now func() time.Time) { c.now = now }

// Close closes the database.
func (c *DB) Close() error { return c.db.Close() }

func ts(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parse(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

// Present records one folder listing: docs of the folder that are listed
// again after going missing are active again, and docs missing from the
// listing are marked gone (moved or deleted on the tablet).
func (c *DB) Present(ctx context.Context, folder string, docs []core.Doc) error {
	args := []any{folder}
	in := ""
	if len(docs) > 0 {
		for _, d := range docs {
			args = append(args, d.ID)
		}
		in = `id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(docs)), ",") + `)`
		if _, err := c.db.ExecContext(ctx, `UPDATE docs SET status = 'active' WHERE folder = ? AND status = 'gone' AND `+in, args...); err != nil {
			return err
		}
	}
	q := `UPDATE docs SET status = 'gone', force = 0 WHERE folder = ? AND status != 'gone'`
	if in != "" {
		q += ` AND NOT ` + in
	}
	_, err := c.db.ExecContext(ctx, q, args...)
	return err
}

// Decision says whether to download a doc this pass.
type Decision struct {
	Fetch bool
	Why   string // why not, or why ("new", "changed", "resync", ...)
}

// Decide reports whether doc (of scope) should be downloaded now. coarse
// docs (their backend cannot tell edits apart) are always downloaded unless
// ignored or waiting out a retry.
//
// The doc's row is added or refreshed (name, folder, modified) first.
func (c *DB) Decide(ctx context.Context, scope string, doc core.Doc, coarse bool) (Decision, error) {
	now := ts(c.now())
	_, err := c.db.ExecContext(ctx, `
INSERT INTO docs (scope, id, name, folder, modified, first_seen, last_seen) VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (scope, id) DO UPDATE SET name = excluded.name, folder = excluded.folder,
	modified = excluded.modified, last_seen = excluded.last_seen,
	status = CASE status WHEN 'gone' THEN 'active' ELSE status END`,
		scope, doc.ID, doc.Name, doc.Folder, ts(doc.Modified), now, now)
	if err != nil {
		return Decision{}, err
	}
	var status, fetched, retryAt, modified string
	var force int
	err = c.db.QueryRowContext(ctx, `SELECT status, fetched_modified, retry_at, modified, force FROM docs WHERE scope = ? AND id = ?`,
		scope, doc.ID).Scan(&status, &fetched, &retryAt, &modified, &force)
	if err != nil {
		return Decision{}, err
	}
	switch {
	case status == Ignored:
		return Decision{false, "ignored"}, nil
	case force != 0:
		return Decision{true, "resync"}, nil
	case retryAt != "" && c.now().Before(parse(retryAt)):
		return Decision{false, "retry at " + parse(retryAt).Local().Format("15:04")}, nil
	case coarse:
		return Decision{true, "coarse time"}, nil
	case fetched != "" && fetched == ts(doc.Modified):
		return Decision{false, "unchanged since last download"}, nil
	case fetched == "":
		return Decision{true, "never downloaded"}, nil
	}
	return Decision{true, "changed"}, nil
}

// Done records a finished attempt on doc: a good download (err nil, or a
// document error that a retry will not fix: final) clears the retry and
// remembers the modified time it saw, so the doc is not downloaded again
// until it changes. result is a short note for `paperloop docs`.
func (c *DB) Done(ctx context.Context, scope string, doc core.Doc, downloaded bool, result string) error {
	dl := 0
	if downloaded {
		dl = 1
	}
	now := ts(c.now())
	_, err := c.db.ExecContext(ctx, `
UPDATE docs SET fetched_modified = ?, fetched_at = CASE WHEN ? THEN ? ELSE fetched_at END,
	downloads = downloads + ?, result = ?, last_error = '', fails = 0, retry_at = '', force = 0
WHERE scope = ? AND id = ?`, ts(doc.Modified), dl, now, dl, result, scope, doc.ID)
	return err
}

// Failed records a failed attempt that will be retried at retryAt.
func (c *DB) Failed(ctx context.Context, scope string, doc core.Doc, downloaded bool, err error, retryAt time.Time) error {
	dl := 0
	if downloaded {
		dl = 1
	}
	msg := err.Error()
	if len(msg) > 500 {
		msg = msg[:500] + "..."
	}
	_, e := c.db.ExecContext(ctx, `
UPDATE docs SET downloads = downloads + ?, result = 'failed', last_error = ?, fails = fails + 1, retry_at = ?, force = 0
WHERE scope = ? AND id = ?`, dl, msg, ts(retryAt), scope, doc.ID)
	return e
}

// Fails returns the consecutive failure count of doc (0 if unknown).
func (c *DB) Fails(ctx context.Context, scope, id string) int {
	var n int
	c.db.QueryRowContext(ctx, `SELECT fails FROM docs WHERE scope = ? AND id = ?`, scope, id).Scan(&n)
	return n
}

// Row is one tracked document.
type Row struct {
	Scope, ID, Name, Folder, Status string
	Modified, FetchedModified       time.Time
	FetchedAt, RetryAt              time.Time
	Downloads, Fails                int
	Result, LastError               string
	Force                           bool
}

// List returns every row, by folder then name.
func (c *DB) List(ctx context.Context) ([]Row, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT scope, id, name, folder, status, modified, fetched_modified, fetched_at,
	retry_at, downloads, fails, result, last_error, force FROM docs ORDER BY folder, name, scope`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Row
	for rows.Next() {
		var r Row
		var m, fm, fa, ra string
		var force int
		if err := rows.Scan(&r.Scope, &r.ID, &r.Name, &r.Folder, &r.Status, &m, &fm, &fa, &ra,
			&r.Downloads, &r.Fails, &r.Result, &r.LastError, &force); err != nil {
			return nil, err
		}
		r.Modified, r.FetchedModified, r.FetchedAt, r.RetryAt = parse(m), parse(fm), parse(fa), parse(ra)
		r.Force = force != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// Resync makes the docs matching name (exact name or id) download on the
// next pass, and un-ignores them. Returns how many matched.
func (c *DB) Resync(ctx context.Context, name string) (int, error) {
	return c.exec(ctx, `UPDATE docs SET force = 1, retry_at = '', fails = 0,
	status = CASE status WHEN 'ignored' THEN 'active' ELSE status END WHERE name = ? OR id = ?`, name)
}

// Ignore stops the docs matching name (exact name or id) from downloading.
func (c *DB) Ignore(ctx context.Context, name string) (int, error) {
	return c.exec(ctx, `UPDATE docs SET status = 'ignored', force = 0 WHERE (name = ? OR id = ?) AND status != 'gone'`, name)
}

// Unignore makes ignored docs matching name active again.
func (c *DB) Unignore(ctx context.Context, name string) (int, error) {
	return c.exec(ctx, `UPDATE docs SET status = 'active' WHERE (name = ? OR id = ?) AND status = 'ignored'`, name)
}

func (c *DB) exec(ctx context.Context, q, name string) (int, error) {
	res, err := c.db.ExecContext(ctx, q, name, name)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}
