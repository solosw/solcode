// Package sqlite provides optional local, durable records and exact vector search.
// It uses a pure Go SQLite driver and does not require a database server or CGO.
package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/embedding"
	"github.com/solosw/gomemory/store"
	_ "modernc.org/sqlite"
)

const DefaultPath = ".gomemory/memory.db"
const schemaVersion = 2

type Config struct {
	Path              string
	Space             embedding.Space
	AllowSpaceChanges bool
}

// Store must be opened with Open. Records and vectors share a file but model
// calls and the two write stages are not a distributed transaction. Close stops
// accepting new database work; the caller owns model clients independently.
type Store struct {
	db                *sql.DB
	space             embedding.Space
	spaceEnabled      bool
	allowSpaceChanges bool
}

// Open creates only missing directories/files. Existing data is never reset.
// Vector indexes are isolated by embedding-space ID. AllowSpaceChanges permits
// hosts to rebuild indexes for new spaces alongside older, unused indexes.
func Open(ctx context.Context, config Config) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	spaceEnabled := config.Space != (embedding.Space{})
	if spaceEnabled {
		if err := config.Space.Validate(); err != nil {
			return nil, err
		}
	}
	path := config.Path
	if path == "" {
		path = DefaultPath
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("sqlite: resolve path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, fmt.Errorf("sqlite: create directory: %w", err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		if err = file.Close(); err != nil {
			return nil, fmt.Errorf("sqlite: close new file: %w", err)
		}
	} else if !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("sqlite: create file: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("sqlite: stat file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: SQLite path must be a regular file", memory.ErrInvalid)
	}
	params := url.Values{"_pragma": {"busy_timeout(5000)", "synchronous(FULL)"}, "_txlock": {"immediate"}}
	dsn := (&url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: params.Encode()}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("sqlite: open: %w", err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, space: config.Space, spaceEnabled: spaceEnabled, allowSpaceChanges: config.AllowSpaceChanges}
	if err = s.initialize(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) initialize(ctx context.Context) error {
	// journal_mode persists; synchronous and busy_timeout are set per connection
	// by DSN pragmas. BEGIN IMMEDIATE is selected by the driver's _txlock option.
	var mode string
	if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		return fmt.Errorf("sqlite: enable WAL: %w", err)
	}
	if mode != "wal" {
		return fmt.Errorf("%w: database did not enable WAL", memory.ErrCapability)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: initialize transaction: %w", err)
	}
	defer tx.Rollback()
	var version int
	if err = tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("sqlite: read schema version: %w", err)
	}
	if version != 0 && version != 1 && version != schemaVersion {
		return fmt.Errorf("%w: unsupported SQLite schema version %d", memory.ErrInvalid, version)
	}
	if version == 0 {
		var count int
		if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'").Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return fmt.Errorf("%w: refusing to adopt a database without gomemory schema metadata", memory.ErrInvalid)
		}
		for _, statement := range []string{
			"CREATE TABLE gm_meta (id INTEGER PRIMARY KEY CHECK (id=1), space BLOB NOT NULL)",
			"CREATE TABLE gm_records (tenant TEXT NOT NULL, namespace TEXT NOT NULL, owner_type TEXT NOT NULL, owner_id TEXT NOT NULL, layer TEXT NOT NULL, id TEXT NOT NULL, version INTEGER NOT NULL CHECK(version>0), payload BLOB NOT NULL, PRIMARY KEY(tenant,namespace,owner_type,owner_id,layer,id)) WITHOUT ROWID",
			"CREATE TABLE gm_vectors (space_id TEXT NOT NULL, tenant TEXT NOT NULL, namespace TEXT NOT NULL, owner_type TEXT NOT NULL, owner_id TEXT NOT NULL, layer TEXT NOT NULL, id TEXT NOT NULL, version INTEGER NOT NULL CHECK(version>0), action TEXT NOT NULL CHECK(action IN ('upsert','remove')), vector BLOB NOT NULL, PRIMARY KEY(space_id,tenant,namespace,owner_type,owner_id,layer,id)) WITHOUT ROWID",
		} {
			if _, err = tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("sqlite: create schema: %w", err)
			}
		}
		data, err := json.Marshal(s.space)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO gm_meta(id,space) VALUES(1,?)", data); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "PRAGMA user_version=1"); err != nil {
			return err
		}
	} else {
		var data []byte
		if err = tx.QueryRowContext(ctx, "SELECT space FROM gm_meta WHERE id=1").Scan(&data); err != nil {
			return fmt.Errorf("sqlite: read space metadata: %w", err)
		}
		var existing embedding.Space
		if err = json.Unmarshal(data, &existing); err != nil {
			return fmt.Errorf("sqlite: decode space metadata: %w", err)
		}
		if existing != s.space && !s.allowSpaceChanges {
			return fmt.Errorf("%w: SQLite embedding space differs from stored metadata", memory.ErrInvalid)
		}
	}
	if version < 2 {
		for _, statement := range []string{
			"CREATE TABLE gm_edges (tenant TEXT NOT NULL, namespace TEXT NOT NULL, owner_type TEXT NOT NULL, owner_id TEXT NOT NULL, layer TEXT NOT NULL, from_id TEXT NOT NULL, to_id TEXT NOT NULL, relation TEXT NOT NULL, from_version INTEGER NOT NULL, to_version INTEGER NOT NULL, strength REAL NOT NULL, payload BLOB NOT NULL, PRIMARY KEY(tenant,namespace,owner_type,owner_id,layer,from_id,to_id,relation)) WITHOUT ROWID",
			"CREATE INDEX gm_edges_reverse ON gm_edges(tenant,namespace,owner_type,owner_id,layer,to_id,to_version)",
			"PRAGMA user_version=2",
		} {
			if _, err = tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("sqlite: graph migration: %w", err)
			}
		}
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: initialize commit: %w", err)
	}
	return nil
}

const refWhere = "tenant=? AND namespace=? AND owner_type=? AND owner_id=? AND layer=? AND id=?"
const partitionWhere = "tenant=? AND namespace=? AND owner_type=? AND owner_id=? AND layer=?"

func partitionArgs(p memory.Partition) []any {
	return []any{p.Scope.Tenant, p.Scope.Namespace, p.Scope.OwnerType, p.Scope.OwnerID, p.Layer}
}
func refArgs(r memory.MemoryRef) []any { return append(partitionArgs(r.Partition), r.ID) }

func decodeRecord(data []byte, ref memory.MemoryRef, version int64) (memory.Memory, error) {
	var record memory.Memory
	if err := json.Unmarshal(data, &record); err != nil {
		return record, fmt.Errorf("sqlite: decode record: %w", err)
	}
	if version <= 0 || record.Ref != ref || record.Version != uint64(version) {
		return memory.Memory{}, fmt.Errorf("%w: inconsistent stored record", memory.ErrInvalid)
	}
	return record, nil
}

// rollbackError classifies an unsuccessful transaction before Commit is called.
// A successful rollback (or database/sql's automatic rollback) proves rejection.
func rollbackError(tx *sql.Tx, cause error) error {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return errors.Join(cause, store.ErrOutcomeUnknown, fmt.Errorf("sqlite: rollback: %w", err))
	}
	return cause
}

var (
	_ store.Repository      = (*Store)(nil)
	_ store.Committer       = (*Store)(nil)
	_ store.AtomicCommitter = (*Store)(nil)
	_ store.VectorSearcher  = (*Store)(nil)
	_ store.VectorWriter    = (*Store)(nil)
)
