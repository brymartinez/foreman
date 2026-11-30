package hostlock

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

type Dir string

// ForDB finds the directory for the main database's local locks.
func ForDB(ctx context.Context, d *sql.DB) (Dir, error) {
	var path string
	if err := d.QueryRowContext(ctx, "SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&path); err != nil {
		return "", err
	}
	if path == "" {
		return "", errors.New("host locks require a database file")
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	dir := Dir(canonical + ".locks")
	return dir, os.MkdirAll(string(dir), 0o700)
}

// Try returns a held file, or nil when another open file description holds it.
func (d Dir) Try(name string) (*os.File, error) {
	return d.try(name, syscall.LOCK_EX)
}

func (d Dir) try(name string, mode int) (*os.File, error) {
	path := filepath.Join(string(d), fmt.Sprintf("%x.lock", sha256.Sum256([]byte(name))))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err == nil {
		return f, nil
	}
	_ = f.Close()
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, nil
	}
	return nil, err
}

// Held reports whether another open file description holds an exclusive lock.
func (d Dir) Held(name string) (bool, error) {
	f, err := d.try(name, syscall.LOCK_SH)
	if f != nil {
		_ = f.Close()
	}
	return f == nil && err == nil, err
}
