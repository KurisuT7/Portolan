package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Snapshot writes a consistent single-file SQLite copy of the database using
// VACUUM INTO inside a private 0700 temporary directory with 0600 file
// permissions. Callers must always invoke cleanup (even on error or early
// client disconnect) to remove the temporary directory and snapshot file.
func (s *Store) Snapshot(ctx context.Context) (string, func(), error) {
	return s.snapshotIn(ctx, s.snapshotBaseDir())
}

func (s *Store) snapshotBaseDir() string {
	if s.path == "" || s.path == ":memory:" || strings.HasPrefix(s.path, "file:") {
		return ""
	}
	return filepath.Dir(s.path)
}

func (s *Store) snapshotIn(ctx context.Context, baseDir string) (string, func(), error) {
	dir, err := os.MkdirTemp(baseDir, ".portolan-backup-*")
	if err != nil {
		return "", nil, fmt.Errorf("create snapshot directory: %w", err)
	}
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			_ = os.RemoveAll(dir)
		})
	}
	dest := filepath.Join(dir, "snapshot.db")
	if _, err := s.db.ExecContext(ctx, "VACUUM INTO ?", dest); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("vacuum into snapshot: %w", err)
	}
	if err := os.Chmod(dest, 0o600); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("chmod snapshot: %w", err)
	}
	return dest, cleanup, nil
}
