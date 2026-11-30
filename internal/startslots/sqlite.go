package startslots

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"sync"

	"github.com/brymartinez/foreman/internal/app"
	"github.com/brymartinez/foreman/internal/hostlock"
	"github.com/brymartinez/foreman/internal/task"
)

// SQLite coordinates starts through a database opened by db.Open.
type SQLite struct{ DB *sql.DB }

type reservation struct {
	db      *sql.DB
	id      int64
	key     task.Key
	release func()
}

func (r *reservation) Release() { r.release() }

func (r *reservation) Rekey(ctx context.Context, key task.Key) error {
	key = task.SlotKey(key)
	if key == r.key {
		return nil
	}
	res, err := r.db.ExecContext(ctx, `UPDATE start_reservations SET source=?, repo=?, number=?, external_id=? WHERE id=?`, key.Source, key.Repo, key.Number, key.ExternalID, r.id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("start reservation %d disappeared", r.id)
	}
	r.key = key
	return nil
}

func (s SQLite) Acquire(ctx context.Context, key task.Key, max int) (_ app.StartSlot, err error) {
	dir, err := hostlock.ForDB(ctx, s.DB)
	if err != nil {
		return nil, err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	starts, occupied, err := liveStarts(ctx, tx, dir)
	if err != nil {
		return nil, err
	}
	if max > 0 {
		used, err := count(ctx, tx, starts)
		if err != nil {
			return nil, err
		}
		if used >= max {
			if err := tx.Commit(); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("%w: %d runs are active and auto.max_concurrent is %d", app.ErrNoSlot, used, max)
		}
	}
	next, f, err := takeFreeID(dir, occupied)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
		}
	}()
	key = task.SlotKey(key)
	if _, err = tx.ExecContext(ctx, `INSERT INTO start_reservations (id,source,repo,number,external_id) VALUES (?,?,?,?,?)`, next, key.Source, key.Repo, key.Number, key.ExternalID); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &reservation{db: s.DB, id: next, key: key, release: sync.OnceFunc(func() { _ = f.Close() })}, nil
}

func lockName(id int64) string { return "start-reservation:" + strconv.FormatInt(id, 10) }

// A short-lived probe or a descriptor copied by fork before exec may still
// hold a file whose ID is free. Bound the number of such files we skip.
func takeFreeID(dir hostlock.Dir, occupied map[int64]bool) (int64, *os.File, error) {
	const attempts = 8
	for id, tried := int64(1), 0; tried < attempts; id++ {
		if occupied[id] {
			continue
		}
		tried++
		f, err := dir.Try(lockName(id))
		if err != nil || f != nil {
			return id, f, err
		}
	}
	return 0, nil, fmt.Errorf("%d free start reservation files are still held", attempts)
}

func liveStarts(ctx context.Context, tx *sql.Tx, dir hostlock.Dir) (map[task.Key]bool, map[int64]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, source, repo, number, external_id FROM start_reservations`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	type row struct {
		id  int64
		key task.Key
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.key.Source, &r.key.Repo, &r.key.Number, &r.key.ExternalID); err != nil {
			return nil, nil, err
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	starts := map[task.Key]bool{}
	occupied := map[int64]bool{}
	for _, r := range all {
		held, err := dir.Held(lockName(r.id))
		if err != nil {
			return nil, nil, err
		}
		if held {
			starts[r.key] = true
			occupied[r.id] = true
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM start_reservations WHERE id=?`, r.id); err != nil {
			return nil, nil, err
		}
	}
	return starts, occupied, nil
}

func count(ctx context.Context, tx *sql.Tx, starts map[task.Key]bool) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT source,repo,number,external_id,state FROM tasks`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var k task.Key
		var state task.State
		if err := rows.Scan(&k.Source, &k.Repo, &k.Number, &k.ExternalID, &state); err != nil {
			return 0, err
		}
		if state.Active() || state == task.LegacyWorking || state == task.LegacyReviewing {
			n++
			delete(starts, task.SlotKey(k))
		}
	}
	return n + len(starts), rows.Err()
}
