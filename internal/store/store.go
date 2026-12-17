package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "modernc.org/sqlite" // Pure-Go zero-CGO SQLite driver.
)

// Store provides single-writer zero-CGO SQLite persistence and content-addressed blob storage.
type Store struct {
	db       *sql.DB
	dataDir  string
	dbPath   string
	blobsDir string
	blobMu   sync.RWMutex
	nowFn    func() time.Time
}

// Option customizes Store initialization.
type Option func(*Store) error

// WithClock overrides the Store clock for deterministic tests.
func WithClock(fn func() time.Time) Option {
	return func(s *Store) error {
		if fn == nil {
			return errors.New("store: clock function must not be nil")
		}
		s.nowFn = fn
		return nil
	}
}

// Open initializes dataDir, opens state.db with strict pragmas and single-writer pool,
// verifies schema version, and enforces 0o700/0o600 permissions.
func Open(ctx context.Context, dataDir string, opts ...Option) (*Store, error) {
	if dataDir == "" {
		return nil, errors.New("store: dataDir must not be empty")
	}
	absDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("store: resolve dataDir: %w", err)
	}
	blobsDir := filepath.Join(absDir, "blobs")
	if err := ensurePrivateDir(absDir); err != nil {
		return nil, err
	}
	if err := ensurePrivateDir(blobsDir); err != nil {
		return nil, err
	}

	s := &Store{
		dataDir:  absDir,
		dbPath:   filepath.Join(absDir, "state.db"),
		blobsDir: blobsDir,
		nowFn:    func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if err := opt(s); err != nil {
			return nil, err
		}
	}

	dsn := buildSQLiteDSN(s.dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite: %w", err)
	}
	// Single-writer pool eliminates intra-process SQLITE_BUSY contention.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(0)
	s.db = db

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: ping sqlite: %w", err)
	}
	if err := os.Chmod(s.dbPath, 0o600); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: chmod state.db: %w", err)
	}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close checkpoints WAL if possible and closes the underlying SQLite handle.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = s.db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	return s.db.Close()
}

// DataDir returns the canonical data directory holding state.db and blobs.
func (s *Store) DataDir() string {
	return s.dataDir
}

// BlobsDir returns the content-addressed blobs directory path.
func (s *Store) BlobsDir() string {
	return s.blobsDir
}

// QuickCheck runs SQLite PRAGMA quick_check and returns schema version.
func (s *Store) QuickCheck(ctx context.Context) (int, error) {
	var result string
	if err := s.db.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&result); err != nil {
		return 0, fmt.Errorf("store: quick_check: %w", err)
	}
	if result != "ok" {
		return 0, fmt.Errorf("store: quick_check failed: %s", result)
	}
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, fmt.Errorf("store: user_version: %w", err)
	}
	return version, nil
}

func (s *Store) nowMS() int64 {
	return s.nowFn().UTC().UnixMilli()
}

func buildSQLiteDSN(dbPath string) string {
	u := &url.URL{
		Scheme: "file",
		Path:   dbPath,
		RawQuery: "_txlock=immediate" +
			"&_pragma=foreign_keys(1)" +
			"&_pragma=journal_mode(WAL)" +
			"&_pragma=synchronous(NORMAL)" +
			"&_pragma=busy_timeout(5000)" +
			"&_pragma=temp_store(MEMORY)" +
			"&_pragma=cache_size(-16384)",
	}
	return u.String()
}

func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("store: mkdir %s: %w", dir, err)
	}
	//nolint:gosec // G302: directories require owner execute bit (0o700) for traversal.
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("store: chmod %s: %w", dir, err)
	}
	return nil
}

// withImmediateTx executes fn inside a SQLite BEGIN IMMEDIATE transaction.
func (s *Store) withImmediateTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin tx: %w", err)
	}
	// Note: with SetMaxOpenConns(1) and modernc.org/sqlite, BEGIN executes on the single writer conn.
	// We commit or rollback explicitly to avoid dangling transaction state.
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit tx: %w", err)
	}
	return nil
}

func timeFromMS(ms int64) time.Time {
	return time.UnixMilli(ms).UTC()
}

func nullTimeFromMS(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := time.UnixMilli(v.Int64).UTC()
	return &t
}

func nullStringPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

func nullIntPtr(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	n := int(v.Int64)
	return &n
}

func nullFloatPtr(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	f := v.Float64
	return &f
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
