// Package sqlite implements metadata transactions using SQLite WAL, separate
// reader and writer pools, and a cross-process initialization lock. Module record
// payloads remain opaque; image-specific indexes belong to images/catalog.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	moderncsqlite "modernc.org/sqlite"
	modernclib "modernc.org/sqlite/lib"

	"github.com/kumabox/kumabox/internal/errdefs"
	filelock "github.com/kumabox/kumabox/internal/lock/flock"
	"github.com/kumabox/kumabox/internal/metadata"
	"github.com/kumabox/kumabox/internal/storage"
)

const (
	// applicationID distinguishes KumaBox metadata from unrelated SQLite files.
	applicationID = 0x4B554D41
	// schemaVersion identifies the current application collection contract.
	schemaVersion = 6
	// firstSchemaVersion is the oldest metadata version with an in-place migration.
	firstSchemaVersion = 1
	// initLockName serializes schema initialization across processes in this directory.
	initLockName = "init.lock"
	// sqliteCacheKB caps per-connection page cache to 16 MiB (negative means KiB).
	sqliteCacheKB = -16384
	// sqliteMmapBytes enables 256 MiB memory-mapped I/O for low-overhead WAL reads.
	sqliteMmapBytes = 256 << 20
	// checkpointInterval paces background PASSIVE WAL checkpoints off the write path.
	checkpointInterval = time.Second
	// slowTxnWarn surfaces lock contention or storage stalls during write commits.
	slowTxnWarn = 500 * time.Millisecond
)

// Options bounds SQLite lock waits and the overall write transaction lifetime.
// Both durations must be positive.
type Options struct {
	// BusyTimeout is the per-connection SQLite busy-handler wait.
	BusyTimeout time.Duration
	// RetryLimit bounds writer acquisition, begin retries, and callback execution.
	RetryLimit time.Duration
}

// DefaultOptions uses short individual lock waits within a five-second write budget.
func DefaultOptions() Options {
	return Options{BusyTimeout: 50 * time.Millisecond, RetryLimit: 5 * time.Second}
}

// Store is the SQLite implementation of metadata.Store.
type Store struct {
	group writeGroup
	// readers permits concurrent read snapshots against the WAL database.
	readers *sql.DB
	// writer has one connection with synchronous=FULL for durable state transitions.
	writer *sql.DB
	// writerRelaxed has one connection with synchronous=NORMAL for advisory updates.
	writerRelaxed *sql.DB
	// prepared statements avoid re-parsing fixed SQL on every metadata operation.
	stmtsReaders stmtSet
	stmtsWriter  stmtSet
	stmtsRelaxed stmtSet
	// collections is the immutable allowlist shared by transaction handles.
	collections map[metadata.Collection]struct{}
	// retryLimit becomes each Update call's context deadline.
	retryLimit time.Duration
	// background PASSIVE WAL checkpoint lifecycle.
	cpOnce   sync.Once
	cpCancel context.CancelFunc
	cpDone   chan struct{}
}

var (
	_ metadata.Store          = (*Store)(nil)
	_ metadata.RelaxedUpdater = (*Store)(nil)
)

// Open validates paths and declarations, initializes or migrates the database
// under a transient file lock, and verifies identity and declared collections.
// The caller owns the returned store and must Close it.
func Open(ctx context.Context, path string, collections []metadata.Collection, options Options) (*Store, error) {
	if options.BusyTimeout <= 0 || options.RetryLimit <= 0 {
		return nil, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, errors.New("sqlite timeouts must be positive"))
	}
	declared := make(map[metadata.Collection]struct{}, len(collections))
	for _, collection := range collections {
		parsed, err := metadata.NewCollection(collection.String())
		if err != nil {
			return nil, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
		}
		if _, exists := declared[parsed]; exists {
			return nil, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, fmt.Errorf("collection %s declared twice", parsed))
		}
		declared[parsed] = struct{}{}
	}
	for _, file := range []string{path, path + "-wal", path + "-shm"} {
		if err := storage.CheckPath(file); err != nil {
			return nil, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
		}
	}
	if err := storage.EnsureDir(filepath.Dir(path)); err != nil {
		return nil, errdefs.New(errdefs.ClassUnavailable, errdefs.CodeArtifactUnavailable, err)
	}
	guard := filelock.NewTransient(filepath.Join(filepath.Dir(path), initLockName))
	if err := guard.Lock(ctx); err != nil {
		return nil, errdefs.New(errdefs.ClassUnavailable, errdefs.CodeStoreBusy, err)
	}
	initErr := initialize(ctx, path, collections, options)
	unlockErr := guard.Unlock(context.WithoutCancel(ctx))
	if err := errors.Join(initErr, unlockErr); err != nil {
		return nil, err
	}

	readers, err := sql.Open("sqlite", dsn(path, options, "FULL", false))
	if err != nil {
		return nil, mapError(err)
	}
	readers.SetMaxOpenConns(max(2, runtime.NumCPU()))
	writer, err := sql.Open("sqlite", dsn(path, options, "FULL", true))
	if err != nil {
		return nil, errors.Join(mapError(err), readers.Close())
	}
	writer.SetMaxOpenConns(1)
	writerRelaxed, err := sql.Open("sqlite", dsn(path, options, "NORMAL", true))
	if err != nil {
		return nil, errors.Join(mapError(err), readers.Close(), writer.Close())
	}
	writerRelaxed.SetMaxOpenConns(1)
	store := &Store{readers: readers, writer: writer, writerRelaxed: writerRelaxed, collections: declared, retryLimit: options.RetryLimit}
	if err := store.verify(ctx); err != nil {
		return nil, errors.Join(err, store.Close())
	}
	if store.stmtsReaders, err = prepareStmts(ctx, readers, false); err != nil {
		return nil, errors.Join(err, store.Close())
	}
	if store.stmtsWriter, err = prepareStmts(ctx, writer, true); err != nil {
		return nil, errors.Join(err, store.Close())
	}
	if store.stmtsRelaxed, err = prepareStmts(ctx, writerRelaxed, true); err != nil {
		return nil, errors.Join(err, store.Close())
	}
	// A background PASSIVE checkpoint keeps the WAL short so foreground writers
	// rarely absorb autocheckpoint stalls during concurrent sandbox creation.
	cpCtx, cpCancel := context.WithCancel(context.Background())
	store.cpCancel = cpCancel
	store.cpDone = make(chan struct{})
	go checkpointLoop(cpCtx, readers, store.cpDone)
	return store, nil
}

// View runs one callback in a read-only SQL transaction and rolls back on failure.
func (s *Store) View(ctx context.Context, fn func(metadata.Reader) error) error {
	tx, err := s.readers.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return mapError(err)
	}
	handle := &transaction{tx: tx, stmts: &s.stmtsReaders, allowed: s.collections, writable: false}
	if err := fn(handle); err != nil {
		return errors.Join(err, rollback(tx))
	}
	return commit(ctx, tx)
}

// Update retries busy transaction acquisition within RetryLimit. An immediate
// transaction obtains SQLite's writer reservation before invoking the callback,
// so user callbacks run at most once and are never replayed for lock contention.
//
//	write deadline -> BEGIN IMMEDIATE -- busy --> jitter and retry
//	                        |
//	                        v
//	                    callback -> success: COMMIT
//	                        |
//	                        +-----> failure: ROLLBACK
func (s *Store) Update(ctx context.Context, fn func(metadata.Writer) error) error {
	return s.update(ctx, s.writer, &s.stmtsWriter, "full", fn)
}

// UpdateRelaxed runs an immediate write transaction with synchronous=NORMAL for
// advisory metadata such as snapshot usage timestamps.
func (s *Store) UpdateRelaxed(ctx context.Context, fn func(metadata.Writer) error) error {
	return s.update(ctx, s.writerRelaxed, &s.stmtsRelaxed, "normal", fn)
}

func (s *Store) update(ctx context.Context, db *sql.DB, stmts *stmtSet, syncMode string, fn func(metadata.Writer) error) error {
	writeCtx, cancel := context.WithTimeout(ctx, s.retryLimit)
	defer cancel()
	started := time.Now()
	for {
		tx, err := db.BeginTx(writeCtx, nil)
		if err == nil {
			waited := time.Since(started)
			handle := &transaction{tx: tx, stmts: stmts, allowed: s.collections, writable: true}
			if err := fn(handle); err != nil {
				return errors.Join(err, rollback(tx))
			}
			commitStart := time.Now()
			err = commit(writeCtx, tx)
			if total := time.Since(started); total > slowTxnWarn {
				slog.WarnContext(ctx, "slow sqlite metadata write", "sync", syncMode, "total", total, "wait", waited, "commit", time.Since(commitStart))
			}
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if writeCtx.Err() != nil {
			return errdefs.New(errdefs.ClassUnavailable, errdefs.CodeStoreBusy, err)
		}
		if !busy(err) {
			return mapError(err)
		}
		pause := time.Duration(rand.Int64N(int64(2 * time.Millisecond))) //nolint:gosec // scheduling jitter is not cryptographic
		select {
		case <-writeCtx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errdefs.New(errdefs.ClassUnavailable, errdefs.CodeStoreBusy, writeCtx.Err())
		case <-time.After(pause):
		}
	}
}

// Close stops background checkpointing, closes prepared statements, and
// releases all connection pools while preserving errors from each.
func (s *Store) Close() error {
	s.cpOnce.Do(func() {
		if s.cpCancel != nil {
			s.cpCancel()
		}
		if s.cpDone != nil {
			<-s.cpDone
		}
	})
	var errs []error
	errs = append(errs, s.stmtsReaders.close(), s.stmtsWriter.close(), s.stmtsRelaxed.close())
	for _, db := range []*sql.DB{s.readers, s.writer, s.writerRelaxed} {
		if db != nil {
			errs = append(errs, db.Close())
		}
	}
	return errors.Join(errs...)
}

// verify checks database ownership, schema version, and declared collection presence.
func (s *Store) verify(ctx context.Context) error {
	var appID, version int
	if err := s.readers.QueryRowContext(ctx, "PRAGMA application_id").Scan(&appID); err != nil {
		return mapError(err)
	}
	if err := s.readers.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return mapError(err)
	}
	if appID != applicationID || version != schemaVersion {
		return errdefs.New(errdefs.ClassCorrupt, errdefs.CodeArtifactCorrupt, fmt.Errorf("unexpected metadata identity %#x/version %d", appID, version))
	}
	for collection := range s.collections {
		var present int
		err := s.readers.QueryRowContext(ctx, "SELECT 1 FROM collections WHERE name = ?", collection.String()).Scan(&present)
		if errors.Is(err, sql.ErrNoRows) {
			return errdefs.New(errdefs.ClassCorrupt, errdefs.CodeArtifactCorrupt, fmt.Errorf("collection %s is not initialized", collection))
		}
		if err != nil {
			return mapError(err)
		}
	}
	return nil
}

// initialize creates an unidentified empty database or applies a supported
// forward migration. The caller holds the directory initialization lock for
// this entire operation.
func initialize(ctx context.Context, path string, collections []metadata.Collection, options Options) (returnErr error) {
	query := url.Values{}
	query.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", options.BusyTimeout.Milliseconds()))
	query.Add("_txlock", "immediate")
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: filepath.Clean(path), RawQuery: query.Encode()}).String())
	if err != nil {
		return mapError(err)
	}
	db.SetMaxOpenConns(1)
	defer func() { returnErr = errors.Join(returnErr, db.Close()) }()
	var tables int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master").Scan(&tables); err != nil {
		return mapError(err)
	}
	var appID, version int
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&appID); err != nil {
		return mapError(err)
	}
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return mapError(err)
	}
	if tables > 0 {
		if appID != applicationID {
			return errdefs.New(errdefs.ClassCorrupt, errdefs.CodeArtifactCorrupt, fmt.Errorf("database belongs to application %#x, expected KumaBox %#x", appID, applicationID))
		}
		switch {
		case version == schemaVersion:
			return nil
		case version >= firstSchemaVersion && version < schemaVersion:
			return migrateCollections(ctx, db, collections, version)
		default:
			return errdefs.New(errdefs.ClassCorrupt, errdefs.CodeArtifactCorrupt, fmt.Errorf("metadata schema version %d is unsupported; this binary supports versions %d through %d", version, firstSchemaVersion, schemaVersion))
		}
	}
	if appID != 0 || version != 0 {
		return errdefs.New(errdefs.ClassCorrupt, errdefs.CodeArtifactCorrupt, errors.New("empty database has unexpected identity"))
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return mapError(err)
	}
	defer func() {
		if returnErr != nil {
			returnErr = errors.Join(returnErr, rollback(tx))
		}
	}()
	statements := []string{
		"CREATE TABLE collections (name TEXT NOT NULL PRIMARY KEY)",
		"CREATE TABLE records (collection TEXT NOT NULL, id TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(collection, id), FOREIGN KEY(collection) REFERENCES collections(name))",
		fmt.Sprintf("PRAGMA application_id = %d", applicationID),
		fmt.Sprintf("PRAGMA user_version = %d", schemaVersion),
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return mapError(err)
		}
	}
	for _, collection := range collections {
		if _, err := tx.ExecContext(ctx, "INSERT INTO collections(name) VALUES (?)", collection.String()); err != nil {
			return mapError(err)
		}
	}
	return commit(ctx, tx)
}

// migrateCollections adds collections introduced after the stored version and
// publishes the current version only after every declaration is durable. All
// supported versions use the same collections and records tables, so existing
// module payloads remain unchanged.
//
//	BEGIN IMMEDIATE -> register missing collections -> publish version -> COMMIT
//	       \---------------- any failure: ROLLBACK -----------------/
func migrateCollections(ctx context.Context, db *sql.DB, collections []metadata.Collection, from int) (returnErr error) {
	if from < firstSchemaVersion || from >= schemaVersion {
		return errdefs.New(errdefs.ClassCorrupt, errdefs.CodeArtifactCorrupt, fmt.Errorf("cannot migrate metadata schema version %d", from))
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return mapError(err)
	}
	defer func() {
		if returnErr != nil {
			returnErr = errors.Join(returnErr, rollback(tx))
		}
	}()
	for _, collection := range collections {
		if _, err := tx.ExecContext(ctx, "INSERT INTO collections(name) VALUES (?) ON CONFLICT(name) DO NOTHING", collection.String()); err != nil {
			return mapError(err)
		}
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		return mapError(err)
	}
	return commit(ctx, tx)
}

// dsn configures each connection with WAL durability, bounded page cache,
// memory-mapped I/O, and foreign-key enforcement; writer connections reserve
// the write lock when a transaction begins.
func dsn(path string, options Options, synchronous string, immediate bool) string {
	query := url.Values{}
	query.Add("_pragma", "foreign_keys(1)")
	query.Add("_pragma", "trusted_schema(0)")
	query.Add("_pragma", "journal_mode(WAL)")
	query.Add("_pragma", fmt.Sprintf("synchronous(%s)", synchronous))
	query.Add("_pragma", fmt.Sprintf("cache_size(%d)", sqliteCacheKB))
	query.Add("_pragma", fmt.Sprintf("mmap_size(%d)", sqliteMmapBytes))
	query.Add("_pragma", "temp_store(MEMORY)")
	query.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", options.BusyTimeout.Milliseconds()))
	if immediate {
		query.Add("_txlock", "immediate")
	}
	return (&url.URL{Scheme: "file", Path: filepath.Clean(path), RawQuery: query.Encode()}).String()
}

func checkpointLoop(ctx context.Context, db *sql.DB, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(checkpointInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			var busyCount, frames, moved int
			if err := db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busyCount, &frames, &moved); err != nil {
				continue
			}
			if frames > 0 {
				slog.DebugContext(ctx, "sqlite passive WAL checkpoint", "moved", moved, "frames", frames, "busy", busyCount)
			}
		}
	}
}

// mapError translates engine failures into shared policy while retaining causes
// for errors.Is/errors.As and leaving cancellation or unknown errors intact.
func mapError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrPermission) {
		return errdefs.New(errdefs.ClassUnavailable, errdefs.CodeArtifactUnavailable, err)
	}
	var sqliteErr *moderncsqlite.Error
	if !errors.As(err, &sqliteErr) {
		return err
	}
	switch sqliteErr.Code() & 0xff {
	case modernclib.SQLITE_BUSY, modernclib.SQLITE_LOCKED:
		return errdefs.New(errdefs.ClassUnavailable, errdefs.CodeStoreBusy, err)
	case modernclib.SQLITE_CONSTRAINT:
		return errdefs.New(errdefs.ClassConflict, errdefs.CodeNameTaken, err)
	case modernclib.SQLITE_CORRUPT, modernclib.SQLITE_NOTADB:
		return errdefs.New(errdefs.ClassCorrupt, errdefs.CodeArtifactCorrupt, err)
	case modernclib.SQLITE_FULL, modernclib.SQLITE_IOERR, modernclib.SQLITE_CANTOPEN, modernclib.SQLITE_READONLY:
		return errdefs.New(errdefs.ClassUnavailable, errdefs.CodeArtifactUnavailable, err)
	default:
		return err
	}
}

// busy recognizes both database contention and table/schema lock contention.
func busy(err error) bool {
	var sqliteErr *moderncsqlite.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	code := sqliteErr.Code() & 0xff
	return code == modernclib.SQLITE_BUSY || code == modernclib.SQLITE_LOCKED
}

// commit handles the database/sql race where cancellation automatically rolls a
// transaction back before Commit observes its context.
// Preserve the cancellation cause without reporting cancellation after a successful commit.
func commit(ctx context.Context, tx *sql.Tx) error {
	if err := ctx.Err(); err != nil {
		return errors.Join(err, rollback(tx))
	}
	err := tx.Commit()
	if errors.Is(err, sql.ErrTxDone) {
		if canceled := ctx.Err(); canceled != nil {
			return canceled
		}
	}
	return mapError(err)
}

// rollback treats an already completed transaction as successfully cleaned up.
func rollback(tx *sql.Tx) error {
	err := tx.Rollback()
	if errors.Is(err, sql.ErrTxDone) {
		return nil
	}
	return mapError(err)
}
