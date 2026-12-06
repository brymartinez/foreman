package db

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/brymartinez/foreman/internal/app"
	"github.com/brymartinez/foreman/internal/startslots"
	"github.com/brymartinez/foreman/internal/task"
)

func TestOpenCreatesTheVersionedSchema(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "sub", "foreman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var version int
	if err := d.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil || version != SchemaVersion() {
		t.Fatalf("schema version = %d, %v; want %d", version, err, SchemaVersion())
	}
	for _, table := range []string{"tasks", "triage", "start_locks", "local_issues", "knowledge_events", "attempts", "locks", "meta", "workspace", "workspace_entries"} {
		if _, err := d.Exec(`SELECT 1 FROM ` + table + ` LIMIT 1`); err != nil {
			t.Errorf("table %s: %v", table, err)
		}
	}
	for _, table := range []string{"learnings", "evaluations"} {
		if _, err := d.Exec(`SELECT 1 FROM ` + table + ` LIMIT 1`); err == nil {
			t.Errorf("table %s survived the knowledge log migration", table)
		}
	}
	var mode string
	if err := d.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("journal mode = %q, %v; want wal so the dashboard and runners share the file", mode, err)
	}
}

func TestReopeningAppliesNothingTwice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "foreman.db")
	for range 3 {
		d, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		var n int
		if err := d.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&n); err != nil || n != len(migrations) {
			t.Fatalf("migrations recorded = %d, %v; want %d", n, err, len(migrations))
		}
		d.Close()
	}
}

func TestADatabaseFromANewerForemanIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "foreman.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, 'future', 'now')`, SchemaVersion()+1); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if _, err := Open(path); !errors.Is(err, ErrNewerSchema) {
		t.Fatalf("Open = %v, want ErrNewerSchema", err)
	}
}

func TestAFailedMigrationLeavesNoPartialSchema(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "foreman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	err = apply(d, migration{version: 99, name: "broken", sql: `CREATE TABLE half (x INTEGER); CREATE TABLE half (x INTEGER);`})
	if err == nil {
		t.Fatal("a broken migration succeeded")
	}
	if _, err := d.Exec(`SELECT 1 FROM half`); err == nil {
		t.Error("the table from a failed migration survived")
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = 99`).Scan(&n); err != nil || n != 0 {
		t.Errorf("a failed migration was recorded: %d, %v", n, err)
	}
}

func TestOpenRefusesAnEmptyPathInsteadOfUsingATemporaryDatabase(t *testing.T) {
	for _, p := range []string{"", "  "} {
		if d, err := Open(p); err == nil {
			d.Close()
			t.Errorf("Open(%q) succeeded", p)
		}
	}
}

// Characters that mean something in a URI must stay part of the file name.
func TestOpenKeepsURICharactersInThePath(t *testing.T) {
	for _, name := range []string{"foreman#review.db", "a?b.db", "50%.db", "with space.db", "x#y?z%20.db"} {
		path := filepath.Join(t.TempDir(), name)
		d, err := Open(path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := d.Exec(`INSERT INTO meta (key, value) VALUES ('k', 'v')`); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		d.Close()
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s: the database is not at the configured path: %v", name, err)
		}
		again, err := Open(path)
		if err != nil {
			t.Fatalf("%s reopen: %v", name, err)
		}
		var v string
		if err := again.QueryRow(`SELECT value FROM meta WHERE key = 'k'`).Scan(&v); err != nil || v != "v" {
			t.Fatalf("%s: second open lost the row: %q, %v", name, v, err)
		}
		again.Close()
	}
}

func TestReservationMigrationFromSix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "foreman.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if _, err := old.Exec(`CREATE TABLE schema_migrations (
		version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:6] {
		if err := apply(old, m); err != nil {
			t.Fatal(err)
		}
	}
	legacyConn, err := old.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer legacyConn.Close()
	if _, err := legacyConn.ExecContext(context.Background(), `INSERT INTO tasks
		(id,source,repo,number,external_id,state,title,document,updated_at)
		VALUES ('acme/app#1','github','acme/app',1,'','PLANNING','active','','')`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		d, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		var n, version int
		if err := d.QueryRow("SELECT count(*), max(version) FROM schema_migrations").Scan(&n, &version); err != nil || n != len(migrations) || version != migrations[len(migrations)-1].version {
			t.Fatalf("migrations=%d version=%d err=%v", n, version, err)
		}
		if err := d.QueryRow("SELECT count(*) FROM start_reservations").Scan(&n); err != nil || n != 0 {
			t.Fatalf("reservations=%d err=%v", n, err)
		}
		slot, err := (startslots.SQLite{DB: d}).Acquire(context.Background(), task.Key{Repo: "acme/app", Number: 2}, 1)
		if slot != nil {
			slot.Release()
		}
		if !errors.Is(err, app.ErrNoSlot) || slot != nil {
			t.Fatalf("old task did not count: slot=%v err=%v", slot, err)
		}
	}
	// An already-open connection can still use the old tables after the upgrade.
	if _, err := legacyConn.ExecContext(context.Background(), "INSERT INTO meta (key,value) VALUES ('legacy-write','allowed')"); err != nil {
		t.Fatal(err)
	}
}

// The knowledge log only grows: the schema itself refuses an update or a delete,
// whatever code path tries one.
func TestKnowledgeEventsRefuseUpdateDeleteAndReplace(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "foreman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec(`INSERT INTO knowledge_events (repo, id, at, type, data) VALUES ('o/r', 'e1', '2026-01-01T00:00:00Z', 'used', '{}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE knowledge_events SET data = 'x' WHERE id = 'e1'`); err == nil {
		t.Error("an update of a knowledge event succeeded")
	}
	if _, err := d.Exec(`DELETE FROM knowledge_events WHERE id = 'e1'`); err == nil {
		t.Error("a delete of a knowledge event succeeded")
	}
	if _, err := d.Exec(`INSERT OR REPLACE INTO knowledge_events (repo, id, at, type, data)
        VALUES ('o/r', 'e1', '2026-01-01T00:00:00Z', 'used', 'changed')`); err == nil {
		t.Error("a replacement of a knowledge event succeeded")
	}
	res, err := d.Exec(`INSERT OR REPLACE INTO knowledge_events (repo, id, at, type, data)
        VALUES ('o/r', 'e1', '2026-01-01T00:00:00Z', 'used', '{}')`)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 0 {
		t.Fatalf("duplicate replay affected %d rows: %v", n, err)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM knowledge_events WHERE data = '{}'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("events = %d, %v; want the original one", n, err)
	}
}
