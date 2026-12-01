package sqlite

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"testing"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/store"
)

func TestSQLitePragmasAndForeignDatabaseRefusal(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "memory.db")
	s := openTest(t, path, testSpace())
	var mode string
	var synchronous, timeout int
	if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&timeout); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" || synchronous != 2 || timeout != 5000 {
		t.Fatalf("pragmas: %s %d %d", mode, synchronous, timeout)
	}
	if _, err := s.db.ExecContext(ctx, "DROP TABLE gm_meta; DROP TABLE gm_vectors; DROP TABLE gm_records; CREATE TABLE foreign_data(value TEXT); INSERT INTO foreign_data VALUES('preserved'); PRAGMA user_version=0"); err != nil {
		t.Fatal(err)
	}
	if other, err := Open(ctx, Config{Path: path, Space: testSpace()}); !errors.Is(err, memory.ErrInvalid) {
		if other != nil {
			other.Close()
		}
		t.Fatalf("adopted unrelated database: %v", err)
	}
	var value string
	if err := s.db.QueryRowContext(ctx, "SELECT value FROM foreign_data").Scan(&value); err != nil || value != "preserved" {
		t.Fatalf("foreign data damaged: %s %v", value, err)
	}
}

func TestCancellationWhileWaitingForConnectionAndIndexVersionRange(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, filepath.Join(t.TempDir(), "memory.db"), testSpace())
	p := testPartition("alice", "facts")
	original := record("target", p)
	if _, err := s.Create(ctx, original); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	wait, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	result, err := s.Commit(wait, changeSet(original, memory.ChangeReplace))
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) || result.Outcomes[0].Status != store.CommitRejected {
		t.Fatalf("connection wait cancellation: %+v %v", result, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	current, err := s.Get(ctx, original.Ref)
	if err != nil || current.Version != 1 {
		t.Fatalf("canceled commit mutated record: %+v %v", current, err)
	}
	if _, err := s.ApplyVectors(ctx, indexBatch(original.Ref, uint64(math.MaxInt64)+1, store.IndexRemove, nil)); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("oversized index version accepted: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, original.Ref); err == nil {
		t.Fatal("read after close succeeded")
	}
}
