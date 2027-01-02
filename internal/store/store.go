package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"

	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/grovedir"
	"github.com/provasign/grove/internal/parser"
)

type Store struct {
	db *sql.DB
}

// EdgeFingerprint identifies the complete persisted edge set. Count makes
// diagnostics useful; Digest detects equal-count substitutions and metadata
// drift that a cardinality-only invariant cannot see.
type EdgeFingerprint struct {
	Count  int
	Digest [sha256.Size]byte
}

// diagnoseOpenErr turns sqlite's bare open-time errors (e.g. "unable to open
// database file (14)") into an actionable message that names the path and,
// when detectable, the cause. SQLite needs WRITE access to the .grove
// directory even for reads: WAL mode creates -wal/-shm sidecar files next to
// the db, so a read-only .grove fails with CANTOPEN and no path.
func diagnoseOpenErr(groveDir, dbPath string, err error) error {
	// Probe directory writability — the most common cause in the field
	// (.grove created by another user or with sudo).
	probe := filepath.Join(groveDir, ".grove-write-probe")
	if f, perr := os.Create(probe); perr != nil {
		return fmt.Errorf("open %s: %w (the %s directory is not writable by this "+
			"process — SQLite WAL mode needs to create sidecar files there; "+
			"fix ownership/permissions, e.g. `chmod u+w %s`, or remove the "+
			"directory and re-run `grove index`)", dbPath, err, groveDir, groveDir)
	} else {
		_ = f.Close()
		_ = os.Remove(probe)
	}
	if fi, serr := os.Stat(dbPath); serr == nil && fi.Mode().Perm()&0o200 == 0 {
		return fmt.Errorf("open %s: %w (the database file is read-only for this "+
			"process; fix ownership/permissions or delete it and re-run "+
			"`grove index`)", dbPath, err)
	}
	return fmt.Errorf("open %s: %w", dbPath, err)
}

func Open(root string) (*Store, error) {
	// Before anything is made, tightened or written: a .grove that leads
	// elsewhere would have all of it done there.
	if err := grovedir.Check(root); err != nil {
		return nil, err
	}
	groveDir := filepath.Join(root, ".grove")
	// The database stores full source bodies, so the index is private to the
	// owner: 0700 dir, 0600 db. Chmod tightens directories created 0755 by
	// earlier versions; failures are ignored (e.g. .grove owned by another
	// user), leaving the write-probe below to produce the actionable error.
	// Windows has no POSIX permission bits — and Chmod(0o700) there CLEARS
	// the read-only attribute, silently undoing a deliberately read-only
	// .grove — so the tightening is Unix-only.
	if err := os.MkdirAll(groveDir, 0o700); err != nil {
		return nil, fmt.Errorf("create %s: %w", groveDir, err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(groveDir, 0o700)
	}
	ignoreItself(groveDir)
	dbPath := filepath.Join(groveDir, "grove.db")
	store, err := openRetryingBusy(groveDir, dbPath)
	if err != nil {
		return nil, err
	}
	// SQLite creates the db 0644 and WAL/SHM sidecars inherit its mode;
	// tighten all three (best-effort) since they hold indexed source bodies.
	// Unix-only for the same reason as the directory chmod above.
	if runtime.GOOS != "windows" {
		for _, name := range []string{"grove.db", "grove.db-wal", "grove.db-shm"} {
			p := filepath.Join(groveDir, name)
			if _, statErr := os.Stat(p); statErr == nil {
				_ = os.Chmod(p, 0o600)
			}
		}
	}
	return store, nil
}

// openBusyWait bounds how long Open retries a database another process is
// creating: the same 30 s as busy_timeout. Changing the journal mode of a
// new file returns SQLITE_BUSY at once instead of waiting, so parallel
// first commands on an unindexed repository failed (BUG-11).
var openBusyWait = 30 * time.Second

func openRetryingBusy(groveDir, dbPath string) (*Store, error) {
	deadline := time.Now().Add(openBusyWait)
	delay := 25 * time.Millisecond
	for {
		store, err := openOnce(groveDir, dbPath)
		if err == nil || !isBusy(err) || time.Now().After(deadline) {
			return store, err
		}
		time.Sleep(delay)
		if delay < 500*time.Millisecond {
			delay *= 2
		}
	}
}

func isBusy(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") || strings.Contains(msg, "database is locked")
}

func openOnce(groveDir, dbPath string) (*Store, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, diagnoseOpenErr(groveDir, dbPath, err)
	}
	// Single writer connection prevents "database is locked" errors from
	// concurrent agents (Copilot + Claude Code CLI + Relay) racing on writes.
	// WAL mode (set in schema) allows concurrent reads alongside this writer.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	pragmas := []string{
		// 30 s retry window covers slow Relay pipelines and multi-agent bursts.
		`PRAGMA busy_timeout=30000`,
		// Checkpoint every ~1 000 pages so long-running agents' many small
		// writes do not pile up uncheckpointed. This does not shrink the WAL
		// file: SQLite reuses it at its largest size.
		`PRAGMA wal_autocheckpoint=1000`,
		// After a checkpoint resets the WAL, truncate the file to 4 MiB: a
		// full index left a 36-50 MB WAL beside a 36-50 MB database for good
		// (IDX-01, 2026-11-28).
		`PRAGMA journal_size_limit=4194304`,
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			// sql.Open is lazy: the real file open happens here, so this is
			// where "unable to open database file (14)" surfaces.
			return nil, diagnoseOpenErr(groveDir, dbPath, err)
		}
	}
	store := &Store{db: db}
	if err := store.Migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, diagnoseOpenErr(groveDir, dbPath, err)
	}
	return store, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

// OpenReadOnly opens an existing index without creating, migrating, or
// writing anything: no .grove directory is made, no permission is changed,
// no schema statement runs. It is how one repository's index is consulted on
// behalf of another, where the caller must leave the tree exactly as found.
// It fails when the root has no index.
func OpenReadOnly(root string) (*Store, error) {
	if err := grovedir.Check(root); err != nil {
		return nil, err
	}
	dbPath := filepath.Join(root, ".grove", "grove.db")
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("no index at %s: %w", dbPath, err)
	}
	dsn := "file:" + filepath.ToSlash(dbPath) + "?mode=ro&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s read-only: %w", dbPath, err)
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open %s read-only: %w", dbPath, err)
	}
	return &Store{db: db}, nil
}

// ExternalContract is one method that fulfils a library interface's contract.
type ExternalContract struct {
	Interfaces string // "pkg/path.Iface,other/path.Other"
	File       string
	Method     string // qualified name: Type.Method
	Line       int
}

// ExternalContracts returns the methods whose external-contract record
// mentions any of ifaces ("import/path.Interface"). The caller matches the
// names exactly; this narrows by substring.
func (s *Store) ExternalContracts(ctx context.Context, ifaces []string) ([]ExternalContract, error) {
	if len(ifaces) == 0 {
		return nil, nil
	}
	conds := make([]string, len(ifaces))
	args := make([]any, len(ifaces))
	for i, name := range ifaces {
		conds[i] = "instr(e.lines, ?) > 0"
		args[i] = name
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT e.lines, y.file_path, y.qualified_name, y.span_start
		FROM edges_v e JOIN symbols y ON y.id = e.from_node
		WHERE e.edge_type = 'external-contract' AND (`+strings.Join(conds, " OR ")+`)
		ORDER BY y.file_path, y.span_start`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExternalContract
	for rows.Next() {
		var c ExternalContract
		if err := rows.Scan(&c.Interfaces, &c.File, &c.Method, &c.Line); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// AllExternalRefRecords returns every external-reference record.
func (s *Store) AllExternalRefRecords(ctx context.Context) ([]core.Edge, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT from_node, lines FROM edges_v WHERE edge_type = 'external-ref' ORDER BY from_node`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Edge
	for rows.Next() {
		e := core.Edge{Type: core.EdgeExternalRef}
		if err := rows.Scan(&e.From, &e.Lines); err != nil {
			return nil, err
		}
		e.To = e.From
		out = append(out, e)
	}
	return out, rows.Err()
}

// AllCapabilityRefRecords returns every capability record
// (core.EdgeCapabilityRef): calls into the standard-library allowlist.
func (s *Store) AllCapabilityRefRecords(ctx context.Context) ([]core.Edge, error) {
	return s.markerRecords(ctx, core.EdgeCapabilityRef)
}

// AllCapabilityArgRecords returns every capability-argument record
// (core.EdgeCapabilityArg).
func (s *Store) AllCapabilityArgRecords(ctx context.Context) ([]core.Edge, error) {
	return s.markerRecords(ctx, core.EdgeCapabilityArg)
}

// AllExternalCopyRecords returns every declaring-copy record
// (core.EdgeExternalCopy).
func (s *Store) AllExternalCopyRecords(ctx context.Context) ([]core.Edge, error) {
	return s.markerRecords(ctx, core.EdgeExternalCopy)
}

// AllInheritedMappingRecords returns every inherited-mapping record
// (core.EdgeInheritedMapping).
func (s *Store) AllInheritedMappingRecords(ctx context.Context) ([]core.Edge, error) {
	return s.markerRecords(ctx, core.EdgeInheritedMapping)
}

// markerRecords returns every self-marker record of one type.
func (s *Store) markerRecords(ctx context.Context, t core.EdgeType) ([]core.Edge, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT from_node, lines FROM edges_v WHERE edge_type = ? ORDER BY from_node`, string(t))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Edge
	for rows.Next() {
		e := core.Edge{Type: t}
		if err := rows.Scan(&e.From, &e.Lines); err != nil {
			return nil, err
		}
		e.To = e.From
		out = append(out, e)
	}
	return out, rows.Err()
}

// FileStat returns the size and mtime recorded for an indexed file.
func (s *Store) FileStat(ctx context.Context, filePath string) (size, mtime int64, ok bool) {
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(file_size, 0), COALESCE(file_mtime, 0) FROM file_index WHERE file_path = ?`, filePath).Scan(&size, &mtime)
	return size, mtime, err == nil
}

// ExternalRefRecords returns the external-reference records (From, Lines)
// that mention any of keys. Lines still holds every key of that caller; the
// caller of this method picks out the ones it asked for.
func (s *Store) ExternalRefRecords(ctx context.Context, keys []string) ([]core.Edge, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	conds := make([]string, len(keys))
	args := make([]any, 0, len(keys))
	for i, k := range keys {
		conds[i] = "instr(lines, ?) > 0"
		args = append(args, k+"@")
	}
	// The edge type is written as a literal, not bound: SQLite uses the
	// partial index idx_gedge_extref only when the query repeats its
	// predicate verbatim.
	rows, err := s.db.QueryContext(ctx,
		`SELECT from_node, lines FROM edges_v WHERE edge_type = 'external-ref' AND (`+strings.Join(conds, " OR ")+`) ORDER BY from_node`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Edge
	for rows.Next() {
		e := core.Edge{Type: core.EdgeExternalRef}
		if err := rows.Scan(&e.From, &e.Lines); err != nil {
			return nil, err
		}
		e.To = e.From
		out = append(out, e)
	}
	return out, rows.Err()
}

// SymbolsNamed returns the symbols whose name or qualified name is one of
// names, in store order.
func (s *Store) SymbolsNamed(ctx context.Context, names []string) ([]core.SymbolRecord, error) {
	if len(names) == 0 {
		return nil, nil
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(names)), ",")
	args := make([]any, 0, 2*len(names))
	for range 2 {
		for _, n := range names {
			args = append(args, n)
		}
	}
	return s.querySymbols(ctx, len(names),
		`WHERE name IN (`+marks+`) OR qualified_name IN (`+marks+`) ORDER BY file_path, span_start`, args...)
}

func (s *Store) Migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, schemaSQL); err != nil {
		return err
	}
	return s.runAlterMigrations(ctx)
}

// runAlterMigrations adds columns that were introduced after the initial schema.
// Each migration is idempotent: it silently ignores the "duplicate column name"
// error that SQLite raises when the column already exists.
func (s *Store) runAlterMigrations(ctx context.Context) error {
	alters := []string{
		`ALTER TABLE symbols ADD COLUMN modifiers       TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE symbols ADD COLUMN type_parameters TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE symbols ADD COLUMN annotations     TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE symbols ADD COLUMN call_sites      TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE symbols ADD COLUMN attr_sites      TEXT NOT NULL DEFAULT '[]'`,
		// Stat cache: the walk skips hashing files whose size+mtime are
		// unchanged since the last index (-1 = unknown, forces one hash).
		"ALTER TABLE file_index ADD COLUMN file_size  INTEGER NOT NULL DEFAULT -1",
		"ALTER TABLE file_index ADD COLUMN file_mtime INTEGER NOT NULL DEFAULT -1",
		// One copy of a file's import list (see fileImportsMarker).
		`ALTER TABLE file_index ADD COLUMN imports TEXT NOT NULL DEFAULT '[]'`,
		// The FTS5 mirror was never queried by any retrieval path (search
		// runs in-memory over the graph), yet its sync triggers doubled the
		// cost of every symbol write and the table duplicated symbol text
		// on disk. Drop it from existing databases.
		`DROP TRIGGER IF EXISTS symbols_fts_insert`,
		`DROP TRIGGER IF EXISTS symbols_fts_delete`,
		`DROP TRIGGER IF EXISTS symbols_fts_update`,
		`DROP TABLE IF EXISTS symbols_fts`,
	}
	for _, stmt := range alters {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			// SQLite returns "duplicate column name" when the column already
			// exists — that is the happy path for a re-run migration.
			if !strings.Contains(err.Error(), "duplicate column name") {
				return fmt.Errorf("migration %q: %w", stmt, err)
			}
		}
	}
	if err := s.migrateTextEdges(ctx); err != nil {
		return err
	}
	if err := s.migrateLegacyEdges(ctx); err != nil {
		return err
	}
	// Heuristic tests edges were removed from the graph entirely; purge rows
	// written by earlier versions so stored counts and splice invariants
	// stay consistent. (The GROVE_MATERIALIZED_TESTS rollback flag is gone —
	// the eager/persisted behavior it restored no longer exists.)
	//
	// Runs ONCE per database. It used to run on every Open, and the only
	// reason it was cheap is that idx_edge_type existed to serve it — an
	// index over 7 distinct values across 600k rows, rebuilt at ~2s on every
	// cold index, kept alive for a migration that can only fire once. Gate
	// the purge and the index has no callers left.
	if done, err := s.migrationDone(ctx, purgeTestsEdgesKey); err != nil {
		return err
	} else if !done {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM edges3 WHERE edge_type = 'tests'`); err != nil {
			return fmt.Errorf("migration (purge tests edges): %w", err)
		}
		if err := s.markMigrationDone(ctx, purgeTestsEdgesKey); err != nil {
			return err
		}
	}
	return nil
}

// legacyEdgesStamp is the extractor stamp of the last release that stored
// edges in the old "edges" table; a database at exactly this stamp holds
// otherwise-current data, so converting its edges in place is a complete
// upgrade and needs no re-extract.
const legacyEdgesStamp = "2026-10-13.1"

// migrateLegacyEdges moves rows from the pre-2026-10-13 "edges" table (TEXT
// id column) into graph_edges, then drops it. Every column but the derived
// id is copied, so the edge set is unchanged. When the database was current
// apart from this layout, the extractor stamp is advanced so the next index
// does not re-extract; any other stamp is left alone and the indexer's
// usual stamp check decides.
func (s *Store) migrateLegacyEdges(ctx context.Context) error {
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'edges'`).Scan(&n); err != nil || n == 0 {
		return err
	}
	// Columns very old databases lack, so the copy below can name them.
	for _, stmt := range []string{
		`ALTER TABLE edges ADD COLUMN source TEXT NOT NULL DEFAULT 'unknown'`,
		`ALTER TABLE edges ADD COLUMN reason TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE edges ADD COLUMN lines  TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migration %q: %w", stmt, err)
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := copyTextEdges(ctx, tx, "edges"); err != nil {
		return fmt.Errorf("migration (copy edges): %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE edges`); err != nil {
		return fmt.Errorf("migration (drop edges): %w", err)
	}
	var stamp string
	_ = tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'extractor-version'`).Scan(&stamp)
	if stamp == legacyEdgesStamp {
		if _, err := tx.ExecContext(ctx,
			`UPDATE meta SET value = ? WHERE key = 'extractor-version'`, parser.ExtractorVersion); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// The dropped table's pages stay in the file as free space; give them
	// back once. Best effort: another connection holding the database makes
	// VACUUM fail with "busy", and the indexer's free-space check compacts
	// later instead.
	_, _ = s.db.ExecContext(ctx, `VACUUM`)
	return nil
}

// migrateTextEdges moves a graph_edges table (text endpoints, v0.64.8 and
// earlier) into edge_nodes/edges3, then drops it. Every column is copied, so
// the edge set is unchanged and no re-extract is needed.
func (s *Store) migrateTextEdges(ctx context.Context) error {
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'graph_edges'`).Scan(&n); err != nil || n == 0 {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := copyTextEdges(ctx, tx, "graph_edges"); err != nil {
		return fmt.Errorf("migration (integer edges): %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE graph_edges`); err != nil {
		return fmt.Errorf("migration (drop graph_edges): %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_, _ = s.db.ExecContext(ctx, `VACUUM`) // best effort, as migrateLegacyEdges
	return nil
}

// copyTextEdges copies a text-endpoint edge table (from_node, to_node,
// edge_type, ...) into the integer layout.
func copyTextEdges(ctx context.Context, tx *sql.Tx, table string) error {
	for _, q := range []string{
		`INSERT OR IGNORE INTO edge_nodes (name) SELECT from_node FROM ` + table + ` UNION SELECT to_node FROM ` + table,
		`INSERT OR IGNORE INTO edges3 (from_id, edge_type, to_id, confidence, source, reason, lines)
		 SELECT f.id, e.edge_type, t.id, e.confidence, COALESCE(e.source, 'unknown'), COALESCE(e.reason, ''), COALESCE(e.lines, '')
		 FROM ` + table + ` e JOIN edge_nodes f ON f.name = e.from_node JOIN edge_nodes t ON t.name = e.to_node`,
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// edgeNames loads the endpoint dictionary, indexed by id. Bulk edge reads
// scan edges3 as integers and look names up here: joining edge_nodes twice
// per row in SQL made django's first query 42% slower (IDX-02 measurement).
func (s *Store) edgeNames(ctx context.Context) ([]string, error) {
	var maxID int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM edge_nodes`).Scan(&maxID); err != nil {
		return nil, err
	}
	names := make([]string, maxID+1)
	rows, err := s.db.QueryContext(ctx, `SELECT id, name FROM edge_nodes`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		if id >= 0 && id < int64(len(names)) {
			names[id] = name
		}
	}
	return names, rows.Err()
}

// scanEdges streams edges3 rows (optionally filtered by where, written
// against edges3's columns) with endpoint names from the dictionary.
func (s *Store) scanEdges(ctx context.Context, where string, visit func(core.Edge), args ...any) error {
	names, err := s.edgeNames(ctx)
	if err != nil {
		return err
	}
	name := func(id int64) string {
		if id >= 0 && id < int64(len(names)) {
			return names[id]
		}
		return ""
	}
	rows, err := s.db.QueryContext(ctx, `SELECT from_id, to_id, edge_type, confidence, source, reason, lines FROM edges3 `+where, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var from, to int64
		var e core.Edge
		var typ, source, reason string
		if err := rows.Scan(&from, &to, &typ, &e.Confidence, &source, &reason, &e.Lines); err != nil {
			return err
		}
		e.From, e.To = name(from), name(to)
		e.Type, e.Source, e.Reason = core.EdgeType(typ), core.EvidenceSource(source), core.EdgeReason(reason)
		visit(e)
	}
	return rows.Err()
}

// gcEdgeNodes deletes endpoint names no edge uses any more.
func gcEdgeNodes(ctx context.Context, q interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}) error {
	_, err := q.ExecContext(ctx, `DELETE FROM edge_nodes WHERE NOT EXISTS (SELECT 1 FROM edges3 WHERE from_id = edge_nodes.id)
		AND NOT EXISTS (SELECT 1 FROM edges3 WHERE to_id = edge_nodes.id)`)
	return err
}

// purgeTestsEdgesKey marks the one-shot removal of persisted heuristic
// test-coverage edges.
const purgeTestsEdgesKey = "migration:purge-tests-edges"

// migrationDone reports whether a one-shot migration has already run against
// this database. A missing meta table (a database older than it) reads as
// not-done, which is the safe answer.
func (s *Store) migrationDone(ctx context.Context, key string) (bool, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("migration marker %q: %w", key, err)
	}
	return v == "done", nil
}

// GetMeta reads one key from the meta table ("" and false when absent).
func (s *Store) GetMeta(ctx context.Context, key string) (string, bool, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("meta %q: %w", key, err)
	}
	return v, true, nil
}

// IntegrityCheck runs SQLite's PRAGMA integrity_check and returns the
// problems it reports, or nil when the database file is sound.
func (s *Store) IntegrityCheck(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `PRAGMA integrity_check`)
	if err != nil {
		return nil, fmt.Errorf("integrity check: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var problems []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return nil, fmt.Errorf("integrity check: %w", err)
		}
		if line != "ok" {
			problems = append(problems, line)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("integrity check: %w", err)
	}
	return problems, nil
}

// SetMeta writes one key into the meta table.
func (s *Store) SetMeta(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	if err != nil {
		return fmt.Errorf("meta %q: %w", key, err)
	}
	return nil
}

// SetMetas writes several keys in one transaction: all of them or none.
func (s *Store) SetMetas(ctx context.Context, values map[string]string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for key, value := range values {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value); err != nil {
			return fmt.Errorf("meta %q: %w", key, err)
		}
	}
	return tx.Commit()
}

func (s *Store) markMigrationDone(ctx context.Context, key string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO meta (key, value) VALUES (?, 'done') ON CONFLICT(key) DO UPDATE SET value = 'done'`, key)
	if err != nil {
		return fmt.Errorf("migration marker %q: %w", key, err)
	}
	return nil
}

func (s *Store) FileBlobSHA(ctx context.Context, filePath string) (string, bool, error) {
	var blobSHA string
	err := s.db.QueryRowContext(ctx, `SELECT blob_sha FROM file_index WHERE file_path = ?`, filePath).Scan(&blobSHA)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return blobSHA, true, nil
}

// FileMeta is the per-file identity the walk uses to decide whether a file
// needs re-hashing (stat match) or re-parsing (blob mismatch).
type FileMeta struct {
	BlobSHA string
	Size    int64
	Mtime   int64
}

// AllFileMeta returns the stat cache for every indexed file in one query.
func (s *Store) AllFileMeta(ctx context.Context) (map[string]FileMeta, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT file_path, blob_sha, file_size, file_mtime FROM file_index`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]FileMeta{}
	for rows.Next() {
		var p string
		var m FileMeta
		if err := rows.Scan(&p, &m.BlobSHA, &m.Size, &m.Mtime); err != nil {
			return nil, err
		}
		out[p] = m
	}
	return out, rows.Err()
}

// UpdateFileStats refreshes size+mtime for files whose content was verified
// unchanged (touched files: stat differs, blob identical).
func (s *Store) UpdateFileStats(ctx context.Context, stats map[string][2]int64) error {
	if len(stats) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for p, sm := range stats {
		if _, err := tx.ExecContext(ctx,
			`UPDATE file_index SET file_size = ?, file_mtime = ? WHERE file_path = ?`,
			sm[0], sm[1], p); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) UpsertFile(ctx context.Context, filePath, blobSHA, language string, size, mtime int64, symbols []core.SymbolRecord) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := deleteFileEdges(ctx, tx, filePath); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM symbols WHERE file_path = ?`, filePath); err != nil {
		return err
	}

	insertStmt, err := tx.PrepareContext(ctx, insertSymbolSQL)
	if err != nil {
		return err
	}
	defer insertStmt.Close()

	fileImports, err := commonImports(symbols)
	if err != nil {
		return err
	}

	// Defensive: collapse duplicate IDs within a single file. Some Tree-sitter
	// walkers can revisit a node (e.g. a class declared on the same line as a
	// nested definition), and the symbols table has a PRIMARY KEY on id.
	seen := make(map[string]bool, len(symbols))
	for _, symbol := range symbols {
		if seen[symbol.ID] {
			continue
		}
		seen[symbol.ID] = true
		if err := execInsertSymbolWith(ctx, insertStmt, &symbol, fileImports); err != nil {
			return err
		}
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO file_index (file_path, blob_sha, language, symbol_count, indexed_at, file_size, file_mtime, imports)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(file_path) DO UPDATE SET
			blob_sha     = excluded.blob_sha,
			language     = excluded.language,
			symbol_count = excluded.symbol_count,
			indexed_at   = excluded.indexed_at,
			file_size    = excluded.file_size,
			file_mtime   = excluded.file_mtime,
			imports      = excluded.imports
	`, filePath, blobSHA, language, len(symbols), time.Now().UTC().Format(time.RFC3339), size, mtime, fileImports)
	if err != nil {
		return err
	}

	return tx.Commit()
}

// FileImports is the import list an index records for the file of symbols.
func FileImports(symbols []core.SymbolRecord) []string {
	var list []string
	if js, err := commonImports(symbols); err == nil {
		_ = json.Unmarshal([]byte(js), &list)
	}
	return list
}

// InsertSymbols adds symbols the native analyzers declared beside the
// parsed ones (compiler-declared symbols, see native.Result.Symbols). An
// existing ID is left as it is: a scoped re-attribution reports the same
// declarations again for files whose parsed symbols did not change.
func (s *Store) InsertSymbols(ctx context.Context, symbols []core.SymbolRecord) error {
	if len(symbols) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, strings.Replace(insertSymbolSQL, "INSERT INTO", "INSERT OR IGNORE INTO", 1))
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i := range symbols {
		if err := execInsertSymbol(ctx, stmt, &symbols[i]); err != nil {
			return err
		}
	}
	return tx.Commit()
}

const insertSymbolSQL = `
		INSERT INTO symbols
			(id, file_path, blob_sha, language, kind, name, qualified_name, signature,
			 docstring, span_start, span_end, imports, exports, raw_text, parent_symbol, token_estimate,
			 modifiers, type_parameters, annotations, call_sites, attr_sites)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`

// fileImportsMarker stands in a symbol's imports column for "the import
// list stored once on this file's file_index row". Every symbol of a file
// carries the file's whole import list, so storing it per symbol was 135MB
// of django's 593MB index (60,720 copies of 2,160 lists, measured
// 2026-10-13). The marker is not JSON on purpose: a reader that does not
// know it gets no imports rather than wrong ones.
const fileImportsMarker = "@file"

// commonImports is the JSON import list most symbols of a file carry ("[]"
// when none do): the one stored on the file_index row.
func commonImports(symbols []core.SymbolRecord) (string, error) {
	counts := map[string]int{}
	best, bestN := "[]", 0
	for i := range symbols {
		if len(symbols[i].Imports) == 0 {
			continue
		}
		b, err := marshalSlice(symbols[i].Imports)
		if err != nil {
			return "", err
		}
		k := string(b)
		counts[k]++
		if counts[k] > bestN || (counts[k] == bestN && k < best) {
			best, bestN = k, counts[k]
		}
	}
	return best, nil
}

func execInsertSymbol(ctx context.Context, stmt *sql.Stmt, symbol *core.SymbolRecord) error {
	return execInsertSymbolWith(ctx, stmt, symbol, "")
}

// execInsertSymbolWith writes symbol; when its imports equal fileImports (a
// non-empty list stored on the file row), the column holds the marker.
func execInsertSymbolWith(ctx context.Context, stmt *sql.Stmt, symbol *core.SymbolRecord, fileImports string) error {
	imports, err := marshalSlice(symbol.Imports)
	if err != nil {
		return err
	}
	if fileImports != "" && fileImports != "[]" && string(imports) == fileImports {
		imports = []byte(fileImportsMarker)
	}
	modifiers, err := marshalSlice(symbol.Modifiers)
	if err != nil {
		return err
	}
	typeParams, err := marshalSlice(symbol.TypeParameters)
	if err != nil {
		return err
	}
	annotations, err := marshalSlice(symbol.Annotations)
	if err != nil {
		return err
	}
	callSites, err := json.Marshal(nilToEmpty(symbol.CallSites))
	if err != nil {
		return err
	}
	attrSites, err := json.Marshal(nilToEmpty(symbol.AttrSites))
	if err != nil {
		return err
	}
	exports := 0
	if symbol.Exports {
		exports = 1
	}
	_, err = stmt.ExecContext(ctx,
		symbol.ID, symbol.FilePath, symbol.BlobSHA, symbol.Language, string(symbol.Kind),
		symbol.Name, symbol.QualifiedName, symbol.Signature, encodeField(symbol.Docstring),
		symbol.Span.Start, symbol.Span.End, string(imports), exports,
		encodeField(symbol.RawText), symbol.ParentSymbol, symbol.TokenEstimate,
		string(modifiers), string(typeParams), string(annotations), encodeField(string(callSites)), encodeField(string(attrSites)))
	return err
}

// ReplaceEdges makes the edges table equal to the given set. It diffs
// against what is stored and writes only the difference: a one-file change
// on a million-edge repo touches hundreds of rows, and the previous
// delete-everything-reinsert paid the full million-row write every index
// (21s on a 19k-file monorepo). Inserts are batched multi-row.
func (s *Store) ReplaceEdges(ctx context.Context, edges []core.Edge) error {
	tick := storeTimer("edgewrite")
	type edgeMeta struct {
		confidence float64
		source     string
		reason     string
		lines      string
	}
	stored := map[edgeKey]edgeMeta{}
	if err := s.scanEdges(ctx, "", func(e core.Edge) {
		stored[edgeKey{from: e.From, typ: string(e.Type), to: e.To}] = edgeMeta{confidence: e.Confidence, source: string(e.Source), reason: string(e.Reason), lines: e.Lines}
	}); err != nil {
		return err
	}

	tick("load-stored-ids")

	wantIDs := make(map[edgeKey]bool, len(edges))
	var upserts []core.Edge
	for _, edge := range edges {
		k := edgeKey{from: edge.From, typ: string(edge.Type), to: edge.To}
		if wantIDs[k] {
			continue // duplicate (from, type, to); first one wins
		}
		wantIDs[k] = true
		if meta, ok := stored[k]; ok && meta.confidence == edge.Confidence && meta.source == string(edge.Source) && meta.reason == string(edge.Reason) && meta.lines == edge.Lines {
			continue
		}
		upserts = append(upserts, edge)
	}
	var deletes []edgeKey
	for k := range stored {
		if !wantIDs[k] {
			deletes = append(deletes, k)
		}
	}
	tick("diff")
	if len(upserts) == 0 && len(deletes) == 0 {
		return nil
	}

	// Bulk load (cold index / huge delta): maintaining the three secondary
	// indexes incrementally while millions of rows stream in thrashes b-tree
	// pages through the default page cache — measured 600s of mostly system
	// time for 6.3M edges on a monorepo. Dropping the indexes, loading with a
	// large cache and no WAL checkpointing, then rebuilding each index as one
	// sort brings the same load to well under a minute. Single-connection pool
	// (SetMaxOpenConns(1)) means these session pragmas cannot leak to a
	// concurrent writer.
	bulk := len(upserts) > 200_000
	if bulk {
		// Insert in unique-key order: random-order TEXT-key insertion lands
		// on random b-tree pages (the unique index cannot be dropped);
		// sorted insertion is append-like and keeps the hot page set tiny.
		sort.Slice(upserts, func(a, b int) bool { return edgeKeyLess(&upserts[a], &upserts[b]) })
		for _, p := range []string{
			`PRAGMA cache_size=-262144`, // 256MB
			`PRAGMA wal_autocheckpoint=0`,
			`DROP INDEX IF EXISTS idx_e3_to`,
			`DROP INDEX IF EXISTS idx_e3_source`,
		} {
			if _, err := s.db.ExecContext(ctx, p); err != nil {
				return err
			}
		}
	}

	tick("bulk-prep")
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if len(deletes) > 0 {
		del, err := tx.PrepareContext(ctx, `DELETE FROM edges3 WHERE from_id = (SELECT id FROM edge_nodes WHERE name = ?) AND edge_type = ? AND to_id = (SELECT id FROM edge_nodes WHERE name = ?)`)
		if err != nil {
			return err
		}
		for _, k := range deletes {
			if _, err := del.ExecContext(ctx, k.from, k.typ, k.to); err != nil {
				del.Close()
				return err
			}
		}
		del.Close()
	}

	tick("deletes")
	if err := upsertEdges(ctx, tx, upserts); err != nil {
		return err
	}
	tick("inserts")
	if err := tx.Commit(); err != nil {
		return err
	}
	tick("commit")
	if len(deletes) > 0 {
		if err := gcEdgeNodes(ctx, s.db); err != nil {
			return err
		}
		tick("gc-nodes")
	}
	if bulk {
		// Rebuild what the bulk path dropped, restore steady-state pragmas,
		// and truncate the WAL the disabled autocheckpoint let grow.
		for _, p := range []string{
			`CREATE INDEX IF NOT EXISTS idx_e3_to     ON edges3(to_id)`,
			`CREATE INDEX IF NOT EXISTS idx_e3_source ON edges3(source)`,
			`PRAGMA wal_autocheckpoint=1000`,
			`PRAGMA wal_checkpoint(TRUNCATE)`,
			`PRAGMA cache_size=-2000`,
		} {
			if _, err := s.db.ExecContext(ctx, p); err != nil {
				return err
			}
			tick("bulk-restore:" + firstWords(p))
		}
	}
	return nil
}

// edgeKey identifies a stored edge: graph_edges' unique key.
type edgeKey struct{ from, typ, to string }

// edgeKeyLess orders edges by graph_edges' unique key (from, type, to) —
// also AllEdges' order.
func edgeKeyLess(a, b *core.Edge) bool {
	if a.From != b.From {
		return a.From < b.From
	}
	if a.Type != b.Type {
		return a.Type < b.Type
	}
	return a.To < b.To
}

// upsertEdges writes edges in multi-row statements; an existing (from, type,
// to) row takes the incoming metadata. Endpoint names are registered in
// edge_nodes first, then each row resolves its ids through the name index.
func upsertEdges(ctx context.Context, tx *sql.Tx, edges []core.Edge) error {
	const nodeChunk = 900
	names := make([]string, 0, 2*len(edges))
	seen := make(map[string]bool, 2*len(edges))
	for _, e := range edges {
		for _, n := range [2]string{e.From, e.To} {
			if !seen[n] {
				seen[n] = true
				names = append(names, n)
			}
		}
	}
	sort.Strings(names) // append-like inserts into the name index
	for start := 0; start < len(names); start += nodeChunk {
		end := min(start+nodeChunk, len(names))
		part := names[start:end]
		args := make([]any, len(part))
		for i, n := range part {
			args[i] = n
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO edge_nodes (name) VALUES `+
			strings.TrimSuffix(strings.Repeat("(?),", len(part)), ","), args...); err != nil {
			return err
		}
	}
	ids := make(map[string]int64, len(names))
	for start := 0; start < len(names); start += nodeChunk {
		end := min(start+nodeChunk, len(names))
		part := names[start:end]
		args := make([]any, len(part))
		for i, n := range part {
			args[i] = n
		}
		rows, err := tx.QueryContext(ctx, `SELECT id, name FROM edge_nodes WHERE name IN (`+
			strings.TrimSuffix(strings.Repeat("?,", len(part)), ",")+`)`, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			var n string
			if err := rows.Scan(&id, &n); err != nil {
				rows.Close()
				return err
			}
			ids[n] = id
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	const insertChunk = 342 // 7 parameters × 342 = 2394 per statement
	for start := 0; start < len(edges); start += insertChunk {
		end := min(start+insertChunk, len(edges))
		chunk := edges[start:end]
		var sb strings.Builder
		sb.WriteString(`INSERT INTO edges3 (from_id, to_id, edge_type, confidence, source, reason, lines) VALUES `)
		args := make([]any, 0, len(chunk)*7)
		for i, edge := range chunk {
			if i > 0 {
				sb.WriteString(",")
			}
			sb.WriteString("(?,?,?,?,?,?,?)")
			args = append(args, ids[edge.From], ids[edge.To], string(edge.Type), edge.Confidence, string(edge.Source), string(edge.Reason), edge.Lines)
		}
		sb.WriteString(` ON CONFLICT(from_id, edge_type, to_id) DO UPDATE SET confidence = excluded.confidence, source = excluded.source, reason = excluded.reason, lines = excluded.lines`)
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			return err
		}
	}
	return nil
}

// firstWords shortens a DDL/pragma statement to a timing label.
func firstWords(stmt string) string {
	f := strings.Fields(stmt)
	if len(f) > 3 {
		f = f[:3]
	}
	return strings.Join(f, " ")
}

// FilesNotIn returns the indexed file paths absent from current — the files
// a delete pass would prune — without deleting anything.
func (s *Store) FilesNotIn(ctx context.Context, current map[string]bool) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT file_path FROM file_index`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var stale []string
	for rows.Next() {
		var filePath string
		if err := rows.Scan(&filePath); err != nil {
			return nil, err
		}
		if !current[filePath] {
			stale = append(stale, filePath)
		}
	}
	return stale, rows.Err()
}

func (s *Store) DeleteFilesNotIn(ctx context.Context, current map[string]bool) (int, error) {
	stale, err := s.FilesNotIn(ctx, current)
	if err != nil {
		return 0, err
	}
	if len(stale) == 0 {
		return 0, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, filePath := range stale {
		if err := deleteFileEdges(ctx, tx, filePath); err != nil {
			return 0, err
		}
		// And the imports of it: the file is gone, not replaced.
		if _, err := tx.ExecContext(ctx, `DELETE FROM edges3 WHERE to_id = (SELECT id FROM edge_nodes WHERE name = ?)`, "file:"+filePath); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM symbols WHERE file_path = ?`, filePath); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM file_index WHERE file_path = ?`, filePath); err != nil {
			return 0, err
		}
	}
	if err := gcEdgeNodes(ctx, tx); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(stale), nil
}

// SymbolKeysForFile returns the stored identity of one file's symbols (ID,
// qualified name, signature, kind). The indexer reads it before a changed
// file is overwritten, to remap stored edges from the old symbol IDs (which
// embed the old blob SHA) to the new ones.
func (s *Store) SymbolKeysForFile(ctx context.Context, filePath string) ([]core.SymbolRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, file_path, kind, qualified_name, signature
		FROM symbols WHERE file_path = ? ORDER BY span_start, id`, filePath)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.SymbolRecord
	for rows.Next() {
		var sym core.SymbolRecord
		var kind string
		if err := rows.Scan(&sym.ID, &sym.FilePath, &kind, &sym.QualifiedName, &sym.Signature); err != nil {
			return nil, err
		}
		sym.Kind = core.SymbolKind(kind)
		out = append(out, sym)
	}
	return out, rows.Err()
}

// Native-edge range queries. "+source" keeps SQLite on the from_node /
// to_node range index: with a plain source = 'native' it chose
// the source index and scanned every native edge once per file (guava: 172k
// rows x 216 files x 2 per edit, 25s). spliceplan_test pins the plans.
const (
	sqlDeleteNativeFromFile   = `DELETE FROM edges3 WHERE from_id IN (SELECT id FROM edge_nodes WHERE name >= ? AND name < ?) AND +source = 'native'`
	sqlDeleteNativeFromFileID = `DELETE FROM edges3 WHERE from_id = (SELECT id FROM edge_nodes WHERE name = ?) AND +source = 'native'`
	sqlNativeEdgesFrom        = `SELECT f.name, t.name, e.edge_type, e.confidence, e.source, COALESCE(e.reason, ''), COALESCE(e.lines, '')
		FROM edge_nodes f JOIN edges3 e ON e.from_id = f.id JOIN edge_nodes t ON t.id = e.to_id
		WHERE ((f.name >= ? AND f.name < ?) OR f.name = ?) AND +e.source = 'native'`
	sqlNativeEdgesInto = `SELECT f.name, t.name, e.edge_type, e.confidence, e.source, COALESCE(e.reason, ''), COALESCE(e.lines, '')
		FROM edge_nodes t JOIN edges3 e ON e.to_id = t.id JOIN edge_nodes f ON f.id = e.from_id
		WHERE t.name >= ? AND t.name < ? AND +e.source = 'native'
		  AND NOT (f.name >= ? AND f.name < ?)`
)

// NativeEdgesFrom returns the stored compiler (native) edges leaving one
// file: from its symbols, or from the file itself. Replacing the file
// deletes them; a forced re-index of an unchanged file reads them first so
// they can be carried when its analyzer does not run.
func (s *Store) NativeEdgesFrom(ctx context.Context, filePath string) ([]core.Edge, error) {
	lo, hi := filePath+"::", filePath+":;"
	rows, err := s.db.QueryContext(ctx, sqlNativeEdgesFrom, lo, hi, "file:"+filePath)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Edge
	for rows.Next() {
		var e core.Edge
		var typ, source, reason string
		if err := rows.Scan(&e.From, &e.To, &typ, &e.Confidence, &source, &reason, &e.Lines); err != nil {
			return nil, err
		}
		e.Type, e.Source, e.Reason = core.EdgeType(typ), core.EvidenceSource(source), core.EdgeReason(reason)
		out = append(out, e)
	}
	return out, rows.Err()
}

// NativeEdgesInto returns the stored compiler (native) edges pointing into
// one file from other files. Replacing the file deletes them; the indexer
// reads them first so an incremental run can carry them to the file's new
// symbol IDs.
func (s *Store) NativeEdgesInto(ctx context.Context, filePath string) ([]core.Edge, error) {
	lo, hi := filePath+"::", filePath+":;"
	rows, err := s.db.QueryContext(ctx, sqlNativeEdgesInto, lo, hi, lo, hi)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Edge
	for rows.Next() {
		var e core.Edge
		var typ, source, reason string
		if err := rows.Scan(&e.From, &e.To, &typ, &e.Confidence, &source, &reason, &e.Lines); err != nil {
			return nil, err
		}
		e.Type, e.Source, e.Reason = core.EdgeType(typ), core.EvidenceSource(source), core.EdgeReason(reason)
		out = append(out, e)
	}
	return out, rows.Err()
}

// CallsInto returns every call edge whose target is one of ids, from any
// evidence source, with the source and the mechanism of each. Like
// NativeCallsInto it joins the endpoint names in SQL.
func (s *Store) CallsInto(ctx context.Context, ids []string) ([]core.Edge, error) {
	var out []core.Edge
	const chunk = 500
	for start := 0; start < len(ids); start += chunk {
		part := ids[start:min(start+chunk, len(ids))]
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}
		ph := strings.TrimSuffix(strings.Repeat("?,", len(part)), ",")
		rows, err := s.db.QueryContext(ctx, `SELECT f.name, t.name, e.confidence, e.source, COALESCE(e.reason, ''), COALESCE(e.lines, '')
			FROM edge_nodes t JOIN edges3 e ON e.to_id = t.id JOIN edge_nodes f ON f.id = e.from_id
			WHERE t.name IN (`+ph+`) AND e.edge_type = 'calls'`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			e := core.Edge{Type: core.EdgeCalls}
			var source, reason string
			if err := rows.Scan(&e.From, &e.To, &e.Confidence, &source, &reason, &e.Lines); err != nil {
				rows.Close()
				return nil, err
			}
			e.Source, e.Reason = core.EvidenceSource(source), core.EdgeReason(reason)
			out = append(out, e)
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Overridden returns, for each method among ids, the declarations it
// overrides or implements: an interface's method, a base class's. The graph
// records an override from the method to the type that declares it, or to
// the overridden method itself; a type is resolved to its member of the
// same name.
func (s *Store) Overridden(ctx context.Context, ids []string) (map[string][]string, error) {
	out := map[string][]string{}
	const chunk = 500
	for start := 0; start < len(ids); start += chunk {
		part := ids[start:min(start+chunk, len(ids))]
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}
		ph := strings.TrimSuffix(strings.Repeat("?,", len(part)), ",")
		for _, q := range []string{
			`SELECT f.name, m.id FROM edge_nodes f JOIN edges3 e ON e.from_id = f.id JOIN edge_nodes t ON t.id = e.to_id
				JOIN symbols own ON own.id = f.name JOIN symbols sup ON sup.id = t.name
				JOIN symbols m ON m.file_path = sup.file_path AND m.qualified_name = sup.qualified_name || '.' || own.name
				WHERE f.name IN (` + ph + `) AND e.edge_type = 'overrides' AND sup.kind NOT IN ('method', 'function')`,
			`SELECT f.name, sup.id FROM edge_nodes f JOIN edges3 e ON e.from_id = f.id JOIN edge_nodes t ON t.id = e.to_id
				JOIN symbols sup ON sup.id = t.name
				WHERE f.name IN (` + ph + `) AND e.edge_type = 'overrides' AND sup.kind IN ('method', 'function')`,
		} {
			rows, err := s.db.QueryContext(ctx, q, args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var from, decl string
				if err := rows.Scan(&from, &decl); err != nil {
					rows.Close()
					return nil, err
				}
				if from != decl {
					out[from] = append(out[from], decl)
				}
			}
			if err := rows.Close(); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// NativeCallsInto returns the compiler (native) call edges whose target is
// one of ids. It joins the endpoint names in SQL: a few targets are read,
// not the whole dictionary.
func (s *Store) NativeCallsInto(ctx context.Context, ids []string) ([]core.Edge, error) {
	var out []core.Edge
	const chunk = 500
	for start := 0; start < len(ids); start += chunk {
		part := ids[start:min(start+chunk, len(ids))]
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}
		ph := strings.TrimSuffix(strings.Repeat("?,", len(part)), ",")
		rows, err := s.db.QueryContext(ctx, `SELECT f.name, t.name, e.confidence, COALESCE(e.reason, ''), COALESCE(e.lines, '')
			FROM edge_nodes t JOIN edges3 e ON e.to_id = t.id JOIN edge_nodes f ON f.id = e.from_id
			WHERE t.name IN (`+ph+`) AND e.edge_type = 'calls' AND +e.source = 'native'`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			e := core.Edge{Type: core.EdgeCalls, Source: core.EvidenceSourceNative}
			var reason string
			if err := rows.Scan(&e.From, &e.To, &e.Confidence, &reason, &e.Lines); err != nil {
				rows.Close()
				return nil, err
			}
			e.Reason = core.EdgeReason(reason)
			out = append(out, e)
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) AllSymbols(ctx context.Context) ([]core.SymbolRecord, error) {
	// Count BEFORE opening the row cursor: the pool is capped at one
	// connection (SetMaxOpenConns(1)), so a query issued while rows are open
	// waits for a connection the cursor will not release until it is drained
	// — a self-deadlock, not a slow query.
	nSymbols := s.countRows(ctx, `SELECT COUNT(*) FROM symbols`)
	// Unordered scan sorted in Go: same order as ORDER BY file_path,
	// span_start, id (see AllEdges), without SQLite's temp B-tree sort.
	symbols, err := s.querySymbols(ctx, nSymbols, ``)
	if err != nil {
		return nil, err
	}
	SortSymbols(symbols)
	return symbols, nil
}

// SortSymbols puts symbols in the order AllSymbols gives them.
func SortSymbols(symbols []core.SymbolRecord) {
	sort.Slice(symbols, func(i, j int) bool { return symbolStoreLess(&symbols[i], &symbols[j]) })
}

// EdgeCountBySource returns the number of stored edges with the given
// evidence source.
func (s *Store) EdgeCountBySource(ctx context.Context, source string) int {
	return s.countRows(ctx, `SELECT COUNT(*) FROM edges3 WHERE source = ?`, source)
}

// SymbolCount returns COUNT(*) of the symbols table.
func (s *Store) SymbolCount(ctx context.Context) int {
	return s.countRows(ctx, `SELECT COUNT(*) FROM symbols`)
}

// SymbolsForFiles returns the stored symbols of the given files in
// AllSymbols order (file_path, span_start, id).
func (s *Store) SymbolsForFiles(ctx context.Context, files []string) ([]core.SymbolRecord, error) {
	if len(files) == 0 {
		return nil, nil
	}
	var out []core.SymbolRecord
	const chunk = 500
	for start := 0; start < len(files); start += chunk {
		end := min(start+chunk, len(files))
		part := files[start:end]
		args := make([]any, len(part))
		for i, f := range part {
			args[i] = f
		}
		ph := strings.TrimSuffix(strings.Repeat("?,", len(part)), ",")
		syms, err := s.querySymbols(ctx, 0, `WHERE file_path IN (`+ph+`) ORDER BY file_path, span_start, id`, args...)
		if err != nil {
			return nil, err
		}
		out = append(out, syms...)
	}
	sort.SliceStable(out, func(i, j int) bool { return symbolStoreLess(&out[i], &out[j]) })
	return out, nil
}

// symbolStoreLess is the AllSymbols ORDER BY (file_path, span_start, id).
func symbolStoreLess(a, b *core.SymbolRecord) bool {
	if a.FilePath != b.FilePath {
		return a.FilePath < b.FilePath
	}
	if a.Span.Start != b.Span.Start {
		return a.Span.Start < b.Span.Start
	}
	return a.ID < b.ID
}

// SymbolStoreLess exposes the stored symbol order for callers that merge
// symbol slices and must match AllSymbols exactly.
func SymbolStoreLess(a, b *core.SymbolRecord) bool { return symbolStoreLess(a, b) }

// CompilerDeclaredSymbols returns the symbols a compiler pass added to the
// parsed ones.
func (s *Store) CompilerDeclaredSymbols(ctx context.Context) ([]core.SymbolRecord, error) {
	return s.querySymbols(ctx, 0, `WHERE modifiers LIKE '%"compiler-declared"%' ORDER BY file_path, span_start, id`)
}

func (s *Store) querySymbols(ctx context.Context, capHint int, tail string, args ...any) ([]core.SymbolRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, file_path, blob_sha, language, kind, name, qualified_name,
		       signature, docstring, span_start, span_end, imports, exports,
		       raw_text, COALESCE(parent_symbol, ''), token_estimate,
		       modifiers, type_parameters, annotations, call_sites,
		       COALESCE(attr_sites, '[]')
		FROM symbols
		`+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	symbols := make([]core.SymbolRecord, 0, capHint)
	var fromFile []int // symbols whose imports live on the file row
	// The JSON lists and the stored (possibly deflated) text fields are kept
	// raw while scanning and decoded afterwards across cores: decoding every
	// compressed body on one goroutine made django's first query 38% slower
	// than v0.64.8 (IDX-03 measurement); decoded in parallel it is not.
	type rawSym struct{ imports, modifiers, typeParams, annotations, callSites, attrSites string }
	raws := make([]rawSym, 0, capHint)
	for rows.Next() {
		var symbol core.SymbolRecord
		var kind string
		var r rawSym
		var exports int
		if err := rows.Scan(
			&symbol.ID, &symbol.FilePath, &symbol.BlobSHA, &symbol.Language,
			&kind, &symbol.Name, &symbol.QualifiedName, &symbol.Signature,
			&symbol.Docstring, &symbol.Span.Start, &symbol.Span.End,
			&r.imports, &exports, &symbol.RawText, &symbol.ParentSymbol,
			&symbol.TokenEstimate,
			&r.modifiers, &r.typeParams, &r.annotations, &r.callSites,
			&r.attrSites,
		); err != nil {
			return nil, err
		}
		if r.imports == fileImportsMarker {
			fromFile = append(fromFile, len(symbols))
		}
		symbol.Kind = core.SymbolKind(kind)
		symbol.Exports = exports == 1
		symbols = append(symbols, symbol)
		raws = append(raws, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := decodeSymbolsParallel(symbols, len(symbols), func(i int) error {
		sym, r := &symbols[i], &raws[i]
		if r.imports != fileImportsMarker {
			_ = json.Unmarshal([]byte(r.imports), &sym.Imports)
		}
		_ = json.Unmarshal([]byte(r.modifiers), &sym.Modifiers)
		_ = json.Unmarshal([]byte(r.typeParams), &sym.TypeParameters)
		_ = json.Unmarshal([]byte(r.annotations), &sym.Annotations)
		var err error
		if sym.Docstring, err = decodeField(sym.Docstring); err != nil {
			return fmt.Errorf("symbol %s docstring: %w", sym.ID, err)
		}
		if sym.RawText, err = decodeField(sym.RawText); err != nil {
			return fmt.Errorf("symbol %s raw_text: %w", sym.ID, err)
		}
		calls, err := decodeField(r.callSites)
		if err != nil {
			return fmt.Errorf("symbol %s call_sites: %w", sym.ID, err)
		}
		attrs, err := decodeField(r.attrSites)
		if err != nil {
			return fmt.Errorf("symbol %s attr_sites: %w", sym.ID, err)
		}
		_ = json.Unmarshal([]byte(calls), &sym.CallSites)
		_ = json.Unmarshal([]byte(attrs), &sym.AttrSites)
		return nil
	}); err != nil {
		return nil, err
	}
	if len(fromFile) > 0 {
		if err := s.fillFileImports(ctx, symbols, fromFile); err != nil {
			return nil, err
		}
	}
	return symbols, nil
}

// decodeSymbolsParallel runs decode(i) for i in [0, n) on GOMAXPROCS
// goroutines and returns the first error.
func decodeSymbolsParallel(_ []core.SymbolRecord, n int, decode func(int) error) error {
	workers := min(runtime.GOMAXPROCS(0), max(1, n/256))
	if workers <= 1 {
		for i := 0; i < n; i++ {
			if err := decode(i); err != nil {
				return err
			}
		}
		return nil
	}
	var next atomic.Int64
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				start := int(next.Add(512)) - 512
				if start >= n {
					return
				}
				for i := start; i < min(start+512, n); i++ {
					if err := decode(i); err != nil {
						errs <- err
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	return <-errs
}

// fillFileImports sets Imports on symbols[idx...] from their files'
// file_index rows. Symbols of one file share one decoded slice, as they
// shared one list when parsed.
// AllFileImports returns each indexed file's import list as stored.
func (s *Store) AllFileImports(ctx context.Context) (map[string][]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT file_path, imports FROM file_index`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var f, js string
		if err := rows.Scan(&f, &js); err != nil {
			return nil, err
		}
		var list []string
		_ = json.Unmarshal([]byte(js), &list)
		out[f] = list
	}
	return out, rows.Err()
}

func (s *Store) fillFileImports(ctx context.Context, symbols []core.SymbolRecord, idx []int) error {
	var files []string
	seen := map[string]bool{}
	for _, i := range idx {
		if f := symbols[i].FilePath; !seen[f] {
			seen[f] = true
			files = append(files, f)
		}
	}
	byFile := make(map[string][]string, len(files))
	scan := func(rows *sql.Rows) error {
		defer rows.Close()
		for rows.Next() {
			var f, js string
			if err := rows.Scan(&f, &js); err != nil {
				return err
			}
			var list []string
			_ = json.Unmarshal([]byte(js), &list)
			byFile[f] = list
		}
		return rows.Err()
	}
	// Most callers load a large share of the files (AllSymbols): one scan
	// beats thousands of bound parameters.
	if len(files) > 400 {
		rows, err := s.db.QueryContext(ctx, `SELECT file_path, imports FROM file_index`)
		if err != nil {
			return err
		}
		if err := scan(rows); err != nil {
			return err
		}
	} else {
		args := make([]any, len(files))
		for i, f := range files {
			args[i] = f
		}
		rows, err := s.db.QueryContext(ctx,
			`SELECT file_path, imports FROM file_index WHERE file_path IN (?`+strings.Repeat(",?", len(files)-1)+`)`, args...)
		if err != nil {
			return err
		}
		if err := scan(rows); err != nil {
			return err
		}
	}
	for _, i := range idx {
		symbols[i].Imports = byFile[symbols[i].FilePath]
	}
	return nil
}

func (s *Store) AllEdges(ctx context.Context) ([]core.Edge, error) {
	nEdges := s.countRows(ctx, `SELECT COUNT(*) FROM edges3`) // before the cursor: see AllSymbols
	// No ORDER BY: SQLite answered it with an index scan plus a temp B-tree
	// sort, the bulk of a session's first-query hydration. A table scan
	// sorted in Go yields the same order (the key is unique and BINARY
	// collation compares bytes like Go strings).
	edges := make([]core.Edge, 0, nEdges)
	if err := s.scanEdges(ctx, "", func(e core.Edge) { edges = append(edges, e) }); err != nil {
		return nil, err
	}
	sort.Slice(edges, func(i, j int) bool { return edgeKeyLess(&edges[i], &edges[j]) })
	return edges, nil
}

// storeTimer mirrors graph.edgeTimer: sub-phase attribution for the edge
// write, which is the single largest phase of a cold index (~7s of a ~14s
// guava run) and was previously one opaque number.
func storeTimer(label string) func(string) {
	if os.Getenv("GROVE_TIMING") == "" {
		return func(string) {}
	}
	last := time.Now()
	return func(phase string) {
		now := time.Now()
		fmt.Fprintf(os.Stderr, "[timing]   %s/%-20s %8.2fs\n", label, phase, now.Sub(last).Seconds())
		last = now
	}
}

// SpliceEdges applies an incremental write-set instead of ReplaceEdges' full
// 6.3M-row diff: point-delete the out-rows of recomputed owners, range-delete
// the native-source rows of natively re-analyzed files, then upsert the
// insert rows with merge semantics (higher confidence wins, native wins exact
// ties — the same resolution mergeEdges applies in memory). The caller verifies
// the result with an edge-set fingerprint and falls back to ReplaceEdges on any
// mismatch, so a write-set miss self-heals in-run.
func (s *Store) SpliceEdges(ctx context.Context, deleteOwners []string, nativeFiles []string, inserts []core.Edge) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	const chunk = 500
	for start := 0; start < len(deleteOwners); start += chunk {
		end := start + chunk
		if end > len(deleteOwners) {
			end = len(deleteOwners)
		}
		part := deleteOwners[start:end]
		ph := strings.TrimSuffix(strings.Repeat("?,", len(part)), ",")
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM edges3 WHERE from_id IN (SELECT id FROM edge_nodes WHERE name IN (`+ph+`))`, args...); err != nil {
			return err
		}
	}
	for _, f := range nativeFiles {
		lo, hi := f+"::", f+":;"
		if _, err := tx.ExecContext(ctx,
			sqlDeleteNativeFromFile, lo, hi); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			sqlDeleteNativeFromFileID, "file:"+f); err != nil {
			return err
		}
	}

	// Dedupe the write-set in Go with mergeEdges' exact resolution (higher
	// confidence wins, native wins exact ties) so the SQL upsert can be
	// unconditional. A confidence-gated upsert would let a STALE stored row
	// survive whenever it tied or beat the incoming row's confidence,
	// keeping its old source/reason while the in-memory set — which the
	// COUNT(*) invariant compares against, and which cannot see a metadata
	// difference — moved on. That divergence is silent by construction.
	inserts = dedupeWriteSet(inserts)

	if err := upsertEdges(ctx, tx, inserts); err != nil {
		return err
	}
	return tx.Commit()
}

// dedupeWriteSet collapses duplicate (from, type, to) rows using the same
// resolution mergeEdges applies in memory: higher confidence wins, native
// evidence wins exact ties. Order of first appearance is preserved.
func dedupeWriteSet(edges []core.Edge) []core.Edge {
	type key struct {
		from string
		to   string
		typ  core.EdgeType
	}
	pos := make(map[key]int, len(edges))
	out := make([]core.Edge, 0, len(edges))
	for _, e := range edges {
		k := key{from: e.From, to: e.To, typ: e.Type}
		i, seen := pos[k]
		if !seen {
			pos[k] = len(out)
			out = append(out, e)
			continue
		}
		if core.EdgeWinsMerge(e, out[i]) {
			out[i] = e
		}
	}
	return out
}

// countRows returns COUNT(*) for a table (optionally filtered) so the big
// loaders can preallocate. Growing a 600k-element slice by append doubles it
// ~20 times and copies tens of MB of string headers on every cold load; one
// counting scan of an index is far cheaper. A failure just means no
// preallocation, never an error.
func (s *Store) countRows(ctx context.Context, query string, args ...any) int {
	var n int
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return 0
	}
	return n
}

// EdgeCount returns COUNT(*) of the edges table — the cheap post-splice
// invariant check.
func (s *Store) EdgeCount(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM edges3`).Scan(&n)
	return n, err
}

// FingerprintEdges returns a deterministic fingerprint of an in-memory edge
// set. The input is copied before sorting so callers retain their graph order.
func FingerprintEdges(edges []core.Edge) EdgeFingerprint {
	var sum fingerprintSum
	for _, edge := range edges {
		sum.add(edge)
	}
	return EdgeFingerprint{Count: len(edges), Digest: sum.digest()}
}

// EdgeFingerprint returns the fingerprint of the persisted edge set without
// materializing every row. The digest is the sum of per-edge hashes (mod
// 2^256), so it does not depend on row order: the integer-endpoint layout
// has no index ordered by endpoint names, and sorting every edge to stream
// them in name order would cost more than the check.
func (s *Store) EdgeFingerprint(ctx context.Context) (EdgeFingerprint, error) {
	var sum fingerprintSum
	count := 0
	if err := s.scanEdges(ctx, "", func(e core.Edge) { sum.add(e); count++ }); err != nil {
		return EdgeFingerprint{}, err
	}
	return EdgeFingerprint{Count: count, Digest: sum.digest()}, nil
}

// fingerprintSum adds per-edge SHA-256 digests as 256-bit integers.
type fingerprintSum [4]uint64

func (f *fingerprintSum) add(edge core.Edge) {
	h := sha256.New()
	writeEdgeFingerprint(h, edge)
	var d [sha256.Size]byte
	copy(d[:], h.Sum(nil))
	var carry uint64
	for i := 3; i >= 0; i-- {
		w := binary.BigEndian.Uint64(d[i*8 : i*8+8])
		var c1, c2 uint64
		f[i], c1 = bits.Add64(f[i], w, 0)
		f[i], c2 = bits.Add64(f[i], carry, 0)
		carry = c1 + c2
	}
}

func (f *fingerprintSum) digest() [sha256.Size]byte {
	var d [sha256.Size]byte
	for i := 0; i < 4; i++ {
		binary.BigEndian.PutUint64(d[i*8:i*8+8], f[i])
	}
	return d
}

func writeEdgeFingerprint(h hash.Hash, edge core.Edge) {
	id := edge.From + "::" + string(edge.Type) + "::" + edge.To
	var word [8]byte
	for _, value := range []string{id, string(edge.Source), string(edge.Reason), edge.Lines} {
		binary.BigEndian.PutUint64(word[:], uint64(len(value)))
		_, _ = h.Write(word[:])
		_, _ = h.Write([]byte(value))
	}
	binary.BigEndian.PutUint64(word[:], math.Float64bits(edge.Confidence))
	_, _ = h.Write(word[:])
}

// EdgesBySource returns stored edges whose evidence source equals source, in
// the same (from_node, edge_type, to_node) order AllEdges uses, so callers
// that previously filtered AllEdges see an identical sequence. On monorepos
// this avoids materializing millions of rows the caller would discard (the
// delta carry path keeps only native edges — ~1/6 of the table).
func (s *Store) EdgesBySource(ctx context.Context, source string) ([]core.Edge, error) {
	nEdges := s.countRows(ctx, `SELECT COUNT(*) FROM edges3 WHERE source = ?`, source) // before the cursor: see AllSymbols
	edges := make([]core.Edge, 0, nEdges)
	if err := s.scanEdges(ctx, "WHERE source = ?", func(e core.Edge) { edges = append(edges, e) }, source); err != nil {
		return nil, err
	}
	sort.Slice(edges, func(i, j int) bool { return edgeKeyLess(&edges[i], &edges[j]) })
	return edges, nil
}

// Vacuum rebuilds the database file, returning the pages a re-index's
// deleted rows and the bulk edge load's dropped indexes left free. It
// needs free disk for a full copy and cannot run inside a transaction.
// FreeFraction is the share of the database file that is free pages, and
// the file's size in bytes.
func (s *Store) FreeFraction(ctx context.Context) (float64, int64) {
	var free, pages, size int64
	if s.db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&free) != nil ||
		s.db.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pages) != nil ||
		s.db.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&size) != nil || pages == 0 {
		return 0, 0
	}
	return float64(free) / float64(pages), pages * size
}

func (s *Store) Vacuum(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `VACUUM`)
	return err
}

func (s *Store) Status(ctx context.Context) (core.Status, error) {
	var status core.Status
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM file_index`).Scan(&status.FilesIndexed); err != nil {
		return status, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM symbols`).Scan(&status.SymbolCount); err != nil {
		return status, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM edges3`).Scan(&status.EdgeCount); err != nil {
		return status, err
	}
	// Run state the indexer records as it goes (see index.indexProgress):
	// the counts above freeze for the whole edge-construction phase, so
	// these are what distinguish a busy index from a wedged one, and the
	// native verdict says which analyzer tier built the stored edges.
	meta := map[string]*string{
		core.MetaIndexPhase:    &status.Phase,
		core.MetaIndexProgress: &status.Progress,
		core.MetaIndexStarted:  &status.IndexStarted,
		core.MetaIndexFinished: &status.IndexFinished,
	}
	for key, dst := range meta {
		v, _, err := s.GetMeta(ctx, key)
		if err != nil {
			return status, err
		}
		*dst = v
	}
	if raw, ok, err := s.GetMeta(ctx, core.MetaIndexNative); err != nil {
		return status, err
	} else if ok && raw != "" {
		_ = json.Unmarshal([]byte(raw), &status.Native)
	}
	if raw, ok, err := s.GetMeta(ctx, core.MetaNativePending); err != nil {
		return status, err
	} else if ok && raw != "" {
		_ = json.Unmarshal([]byte(raw), &status.Pending)
	}
	return status, nil
}

func (s *Store) AcquireLocks(ctx context.Context, intentID string, lockKeys []string, ttl time.Duration) ([]core.LockRecord, error) {
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	now := time.Now().UTC()
	expires := now.Add(ttl)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	for _, lockKey := range lockKeys {
		var existing string
		err := tx.QueryRowContext(ctx,
			`SELECT intent_id FROM icr_locks WHERE lock_key = ? AND expires_at > ?`,
			lockKey, now.Format(time.RFC3339),
		).Scan(&existing)
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
		if existing != "" && existing != intentID {
			return nil, fmt.Errorf("lock %s already held by %s", lockKey, existing)
		}
	}

	records := make([]core.LockRecord, 0, len(lockKeys))
	for _, lockKey := range lockKeys {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO icr_locks (lock_key, intent_id, acquired_at, expires_at)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(lock_key) DO UPDATE SET
				intent_id   = excluded.intent_id,
				acquired_at = excluded.acquired_at,
				expires_at  = excluded.expires_at
		`, lockKey, intentID, now.Format(time.RFC3339), expires.Format(time.RFC3339)); err != nil {
			return nil, err
		}
		records = append(records, core.LockRecord{
			LockKey:    lockKey,
			IntentID:   intentID,
			AcquiredAt: now.Format(time.RFC3339),
			ExpiresAt:  expires.Format(time.RFC3339),
		})
	}
	return records, tx.Commit()
}

func (s *Store) ReleaseLocks(ctx context.Context, intentID string) (int64, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM icr_locks WHERE intent_id = ?`, intentID)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// ─── helpers ─────────────────────────────────────────────────────────────────

// deleteFileEdges removes every edge anchored to a file: the file-level node
// ("file:" + path) and every symbol-anchored endpoint ("path::name@sha").
// The prefix match uses half-open range predicates instead of LIKE: the old
// `LIKE ... ESCAPE` form could never be served by the BINARY-collation
// from/to indexes (and ESCAPE disables the prefix optimization anyway), so
// every per-file delete scanned the whole edge table — 16s per changed file
// on a 6.3M-edge monorepo. Ranges compare raw bytes, so no wildcard escaping
// is needed, and each statement provably uses the from_node (unique) / to_node index.
// The prefix "path::" ends in ':' (0x3A), so "path:;" (';' == ':'+1) is its
// exclusive upper bound. Three statements rather than one OR'd statement so
// each gets its index; DELETE is idempotent per row, so the split is
// set-identical.
func deleteFileEdges(ctx context.Context, tx *sql.Tx, filePath string) error {
	fileNode := "file:" + filePath
	lo := filePath + "::"
	hi := filePath + ":;"
	if _, err := tx.ExecContext(ctx, `DELETE FROM edges3 WHERE from_id = (SELECT id FROM edge_nodes WHERE name = ?)`, fileNode); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM edges3 WHERE from_id IN (SELECT id FROM edge_nodes WHERE name >= ? AND name < ?)`, lo, hi); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM edges3 WHERE to_id IN (SELECT id FROM edge_nodes WHERE name >= ? AND name < ?)`, lo, hi); err != nil {
		return err
	}
	return nil
}

// marshalSlice marshals a string slice to JSON, emitting "[]" for nil slices
// (instead of the "null" that json.Marshal would produce for nil).
func marshalSlice(v []string) ([]byte, error) {
	if v == nil {
		return []byte("[]"), nil
	}
	return json.Marshal(v)
}

// nilToEmpty converts a nil CallSite slice to an empty slice so json.Marshal
// emits "[]" rather than "null".
func nilToEmpty(v []core.CallSite) []core.CallSite {
	if v == nil {
		return []core.CallSite{}
	}
	return v
}

// ─── Schema ──────────────────────────────────────────────────────────────────

const schemaSQL = `
PRAGMA journal_mode=WAL;
PRAGMA synchronous=NORMAL;
PRAGMA foreign_keys=ON;

CREATE TABLE IF NOT EXISTS meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS file_index (
    file_path    TEXT PRIMARY KEY,
    blob_sha     TEXT NOT NULL,
    language     TEXT NOT NULL,
    symbol_count INTEGER NOT NULL DEFAULT 0,
    indexed_at   TEXT NOT NULL,
    imports      TEXT NOT NULL DEFAULT '[]'
);

CREATE TABLE IF NOT EXISTS symbols (
    id              TEXT PRIMARY KEY,
    file_path       TEXT NOT NULL,
    blob_sha        TEXT NOT NULL,
    language        TEXT NOT NULL,
    kind            TEXT NOT NULL,
    name            TEXT NOT NULL,
    qualified_name  TEXT NOT NULL,
    signature       TEXT NOT NULL DEFAULT '',
    docstring       TEXT NOT NULL DEFAULT '',
    span_start      INTEGER NOT NULL,
    span_end        INTEGER NOT NULL,
    imports         TEXT NOT NULL DEFAULT '[]',
    exports         INTEGER NOT NULL DEFAULT 0,
    raw_text        TEXT NOT NULL DEFAULT '',
    parent_symbol   TEXT,
    token_estimate  INTEGER NOT NULL DEFAULT 0,
    modifiers       TEXT NOT NULL DEFAULT '[]',
    type_parameters TEXT NOT NULL DEFAULT '[]',
    annotations     TEXT NOT NULL DEFAULT '[]',
    call_sites      TEXT NOT NULL DEFAULT '[]',
    attr_sites      TEXT NOT NULL DEFAULT '[]'
);

CREATE INDEX IF NOT EXISTS idx_sym_file      ON symbols(file_path);
CREATE INDEX IF NOT EXISTS idx_sym_name      ON symbols(name);
CREATE INDEX IF NOT EXISTS idx_sym_kind      ON symbols(kind);
CREATE INDEX IF NOT EXISTS idx_sym_lang      ON symbols(language);
CREATE INDEX IF NOT EXISTS idx_sym_qualified ON symbols(qualified_name);
CREATE INDEX IF NOT EXISTS idx_sym_parent    ON symbols(parent_symbol);

-- Edges are stored with integer endpoints (IDX-02, 2026-11-28). Each
-- endpoint name ("path::Qualified@blob", "file:path", "npm:pkg#X") is kept
-- once in edge_nodes; edges3 and its indexes hold integers. Text endpoints,
-- about 70 bytes each, were repeated in the table, its unique key and the
-- to_node index: most of a large index (grafana 895 -> ~550 MiB compacted).
-- edges_v is the old row shape for reads. The tables are named so an older
-- binary finds no graph_edges table, creates an empty one, and its resolver
-- stamp mismatch makes it rebuild.
CREATE TABLE IF NOT EXISTS edge_nodes (
    id   INTEGER PRIMARY KEY,
    name TEXT NOT NULL UNIQUE
);
CREATE TABLE IF NOT EXISTS edges3 (
    from_id    INTEGER NOT NULL,
    edge_type  TEXT NOT NULL,
    to_id      INTEGER NOT NULL,
    confidence REAL NOT NULL DEFAULT 1.0,
    source     TEXT NOT NULL DEFAULT 'unknown',
    reason     TEXT NOT NULL DEFAULT '',
    lines      TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (from_id, edge_type, to_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_e3_to     ON edges3(to_id);
-- edges(source): EdgesBySource('native') is the delta carry path's read, and
-- native rows are ~5% of the table. No index on edge_type: 7 distinct values.
CREATE INDEX IF NOT EXISTS idx_e3_source ON edges3(source);
-- External-reference records are a few percent of the edges and are read by
-- a second repository asking "who names this symbol".
CREATE INDEX IF NOT EXISTS idx_e3_extref ON edges3(from_id) WHERE edge_type = 'external-ref';
CREATE INDEX IF NOT EXISTS idx_e3_extcontract ON edges3(from_id) WHERE edge_type = 'external-contract';
CREATE VIEW IF NOT EXISTS edges_v AS
    SELECT f.name AS from_node, t.name AS to_node, e.edge_type, e.confidence, e.source, e.reason, e.lines
    FROM edges3 e JOIN edge_nodes f ON f.id = e.from_id JOIN edge_nodes t ON t.id = e.to_id;

CREATE TABLE IF NOT EXISTS icr_locks (
    lock_key    TEXT PRIMARY KEY,
    intent_id   TEXT NOT NULL,
    acquired_at TEXT NOT NULL,
    expires_at  TEXT NOT NULL
);
`

// ignoreItself keeps the index out of version control: a .gitignore of "*"
// inside .grove ignores the folder, itself included, with no edit to the
// project's own .gitignore. Without it an agent's `git add -A` committed the
// database (a developer trial, 2026-11-03). A file someone wrote there is
// kept; a failure to write it is ignored, as it only affects git.
func ignoreItself(groveDir string) {
	p := filepath.Join(groveDir, ".gitignore")
	if _, err := os.Stat(p); err == nil {
		return
	}
	_ = os.WriteFile(p, []byte("# The index Grove keeps for this project; never commit it.\n*\n"), 0o600)
}

// IndexedLanguages lists the distinct languages of indexed files, sorted.
func (s *Store) IndexedLanguages(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT language FROM file_index ORDER BY language`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}
