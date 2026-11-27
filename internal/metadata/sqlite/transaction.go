package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/kumabox/kumabox/internal/metadata"
)

const (
	sqlGetRecord    = "SELECT data FROM records WHERE collection = ? AND id = ?"
	sqlScanRecords  = "SELECT id, data FROM records WHERE collection = ? ORDER BY id"
	sqlPutRecord    = "INSERT INTO records(collection,id,data) VALUES(?,?,?) ON CONFLICT(collection,id) DO UPDATE SET data=excluded.data"
	sqlDeleteRecord = "DELETE FROM records WHERE collection = ? AND id = ?"
)

type stmtSet struct {
	get  *sql.Stmt
	scan *sql.Stmt
	put  *sql.Stmt
	del  *sql.Stmt
}

func prepareStmts(ctx context.Context, db *sql.DB, writable bool) (stmtSet, error) {
	var set stmtSet
	var err error
	if set.get, err = db.PrepareContext(ctx, sqlGetRecord); err != nil {
		return stmtSet{}, errors.Join(mapError(err), set.close())
	}
	if set.scan, err = db.PrepareContext(ctx, sqlScanRecords); err != nil {
		return stmtSet{}, errors.Join(mapError(err), set.close())
	}
	if writable {
		if set.put, err = db.PrepareContext(ctx, sqlPutRecord); err != nil {
			return stmtSet{}, errors.Join(mapError(err), set.close())
		}
		if set.del, err = db.PrepareContext(ctx, sqlDeleteRecord); err != nil {
			return stmtSet{}, errors.Join(mapError(err), set.close())
		}
	}
	return set, nil
}

func (s *stmtSet) close() error {
	var errs []error
	for _, stmt := range []*sql.Stmt{s.get, s.scan, s.put, s.del} {
		if stmt != nil {
			errs = append(errs, stmt.Close())
		}
	}
	*s = stmtSet{}
	return errors.Join(errs...)
}

// transaction restricts a callback-scoped SQL transaction to declared collections.
// Handles must not escape the Store callback or be used concurrently.
type transaction struct {
	// tx owns the snapshot and is committed or rolled back by Store.
	tx *sql.Tx
	// stmts references the handle's precompiled SQL statements.
	stmts *stmtSet
	// allowed references the store's immutable collection allowlist.
	allowed map[metadata.Collection]struct{}
	// writable denies mutations even if the driver does not enforce read-only mode.
	writable bool
}

// Get detaches driver-owned bytes and represents a missing key without an error.
func (t *transaction) Get(ctx context.Context, collection metadata.Collection, id string) ([]byte, bool, error) {
	if err := t.check(collection); err != nil {
		return nil, false, err
	}
	var data []byte
	err := t.tx.StmtContext(ctx, t.stmts.get).QueryRowContext(ctx, collection.String(), id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, mapError(err)
	}
	return append([]byte(nil), data...), true, nil
}

// Scan visits keys in SQL order, copies payloads, and closes rows on every exit.
func (t *transaction) Scan(ctx context.Context, collection metadata.Collection, visit func(string, []byte) error) (returnErr error) {
	if err := t.check(collection); err != nil {
		return err
	}
	rows, err := t.tx.StmtContext(ctx, t.stmts.scan).QueryContext(ctx, collection.String())
	if err != nil {
		return mapError(err)
	}
	defer func() { returnErr = errors.Join(returnErr, rows.Close()) }()
	for rows.Next() {
		var id string
		var data []byte
		if err := rows.Scan(&id, &data); err != nil {
			return mapError(err)
		}
		if err := visit(id, append([]byte(nil), data...)); err != nil {
			return err
		}
	}
	return mapError(rows.Err())
}

// Put upserts a copied payload within the current writable transaction.
func (t *transaction) Put(ctx context.Context, collection metadata.Collection, id string, data []byte) error {
	if !t.writable {
		return fmt.Errorf("metadata transaction is read-only")
	}
	if err := t.check(collection); err != nil {
		return err
	}
	_, err := t.tx.StmtContext(ctx, t.stmts.put).ExecContext(ctx, collection.String(), id, append([]byte(nil), data...))
	return mapError(err)
}

// Delete removes a key within the current writable transaction; absence is harmless.
func (t *transaction) Delete(ctx context.Context, collection metadata.Collection, id string) error {
	if !t.writable {
		return fmt.Errorf("metadata transaction is read-only")
	}
	if err := t.check(collection); err != nil {
		return err
	}
	_, err := t.tx.StmtContext(ctx, t.stmts.del).ExecContext(ctx, collection.String(), id)
	return mapError(err)
}

// check rejects access outside the engine's declared collections before issuing SQL.
func (t *transaction) check(collection metadata.Collection) error {
	if _, ok := t.allowed[collection]; !ok {
		return fmt.Errorf("metadata collection %q was not declared", collection)
	}
	return nil
}
