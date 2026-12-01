package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/embedding"
	"github.com/solosw/gomemory/store"
)

func (s *Store) Create(ctx context.Context, record memory.Memory) (memory.Memory, error) {
	if err := ctx.Err(); err != nil {
		return memory.Memory{}, err
	}
	if err := record.Ref.Validate(); err != nil {
		return memory.Memory{}, err
	}
	if record.Version != 1 || record.Status != memory.StatusActive {
		return memory.Memory{}, fmt.Errorf("%w: new records require version 1 and active status", memory.ErrInvalid)
	}
	record = record.Clone()
	payload, err := json.Marshal(record)
	if err != nil {
		return memory.Memory{}, fmt.Errorf("sqlite: encode record: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return memory.Memory{}, fmt.Errorf("sqlite: begin create: %w", err)
	}
	defer tx.Rollback()
	var existing int
	err = tx.QueryRowContext(ctx, "SELECT 1 FROM gm_records WHERE "+refWhere, refArgs(record.Ref)...).Scan(&existing)
	if err == nil {
		return memory.Memory{}, fmt.Errorf("%w: %s", memory.ErrAlreadyExists, record.Ref.ID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return memory.Memory{}, fmt.Errorf("sqlite: check create: %w", err)
	}
	args := append(refArgs(record.Ref), int64(1), payload)
	if _, err = tx.ExecContext(ctx, "INSERT INTO gm_records(tenant,namespace,owner_type,owner_id,layer,id,version,payload) VALUES(?,?,?,?,?,?,?,?)", args...); err != nil {
		return memory.Memory{}, rollbackError(tx, fmt.Errorf("sqlite: create record: %w", err))
	}
	if err = ctx.Err(); err != nil {
		return memory.Memory{}, rollbackError(tx, err)
	}
	if err = tx.Commit(); err != nil {
		return memory.Memory{}, errors.Join(store.ErrOutcomeUnknown, fmt.Errorf("sqlite: create commit: %w", err))
	}
	return record.Clone(), nil
}

func (s *Store) Get(ctx context.Context, ref memory.MemoryRef) (memory.Memory, error) {
	if err := ctx.Err(); err != nil {
		return memory.Memory{}, err
	}
	if err := ref.Validate(); err != nil {
		return memory.Memory{}, err
	}
	return getRecord(ctx, s.db, ref)
}

type recordQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func getRecord(ctx context.Context, q recordQuerier, ref memory.MemoryRef) (memory.Memory, error) {
	var version int64
	var payload []byte
	err := q.QueryRowContext(ctx, "SELECT version,payload FROM gm_records WHERE "+refWhere, refArgs(ref)...).Scan(&version, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return memory.Memory{}, fmt.Errorf("%w: %s", memory.ErrNotFound, ref.ID)
	}
	if err != nil {
		return memory.Memory{}, fmt.Errorf("sqlite: get record: %w", err)
	}
	return decodeRecord(payload, ref, version)
}

// ListMissingVectors returns records whose current version is not indexed in space.
// It is resumable: successfully indexed rows disappear from subsequent pages.
func (s *Store) ListMissingVectors(ctx context.Context, space embedding.Space, limit int) ([]memory.Memory, error) {
	if err := s.validateSpace(space); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, fmt.Errorf("%w: positive page size required", memory.ErrInvalid)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT r.tenant,r.namespace,r.owner_type,r.owner_id,r.layer,r.id,r.version,r.payload
		FROM gm_records r WHERE NOT EXISTS (
		SELECT 1 FROM gm_vectors v WHERE v.space_id=? AND v.tenant=r.tenant AND v.namespace=r.namespace
		AND v.owner_type=r.owner_type AND v.owner_id=r.owner_id AND v.layer=r.layer AND v.id=r.id
		AND v.version=r.version AND v.action=CASE WHEN json_extract(r.payload, '$.Status')='active' THEN 'upsert' ELSE 'remove' END)
		ORDER BY r.tenant,r.namespace,r.owner_type,r.owner_id,r.layer,r.id LIMIT ?`, space.ID, limit)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list records missing vectors: %w", err)
	}
	defer rows.Close()
	var records []memory.Memory
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var partition memory.Partition
		var id string
		var version int64
		var payload []byte
		if err := rows.Scan(&partition.Scope.Tenant, &partition.Scope.Namespace, &partition.Scope.OwnerType, &partition.Scope.OwnerID, &partition.Layer, &id, &version, &payload); err != nil {
			return nil, fmt.Errorf("sqlite: scan missing vector record: %w", err)
		}
		record, err := decodeRecord(payload, memory.MemoryRef{Partition: partition, ID: id}, version)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list records missing vectors: %w", err)
	}
	return records, ctx.Err()
}

func (s *Store) List(ctx context.Context, partition memory.Partition) ([]memory.Memory, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := partition.Validate(); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT id,version,payload FROM gm_records WHERE "+partitionWhere, partitionArgs(partition)...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list records: %w", err)
	}
	defer rows.Close()
	records := make([]memory.Memory, 0)
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var id string
		var version int64
		var payload []byte
		if err := rows.Scan(&id, &version, &payload); err != nil {
			return nil, fmt.Errorf("sqlite: scan record: %w", err)
		}
		record, err := decodeRecord(payload, memory.MemoryRef{Partition: partition, ID: id}, version)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list records: %w", err)
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].RecordedAt.Equal(records[j].RecordedAt) {
			return records[i].Ref.ID < records[j].Ref.ID
		}
		return records[i].RecordedAt.After(records[j].RecordedAt)
	})
	return records, ctx.Err()
}

// Commit uses the same all-or-nothing transaction as CommitAtomic. Source and
// target CAS checks run against one pre-write snapshot under BEGIN IMMEDIATE.
// OperationID is correlation only; no durable idempotency ledger is implied.
func (s *Store) Commit(ctx context.Context, set memory.ChangeSet) (store.CommitResult, error) {
	return s.CommitAtomic(ctx, set)
}

func (s *Store) CommitAtomic(ctx context.Context, set memory.ChangeSet) (store.CommitResult, error) {
	result := store.CommitResult{OperationID: set.OperationID, Outcomes: make([]store.ChangeOutcome, len(set.Changes))}
	for i, change := range set.Changes {
		result.Outcomes[i] = store.ChangeOutcome{Ref: change.Ref, Status: store.CommitRejected}
	}
	fail := func(err error) (store.CommitResult, error) {
		status := store.CommitRejected
		if errors.Is(err, store.ErrOutcomeUnknown) {
			status = store.CommitUnknown
		}
		for i := range result.Outcomes {
			result.Outcomes[i].Status = status
			result.Outcomes[i].Memory = nil
			result.Outcomes[i].Err = err
		}
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	if err := set.Validate(); err != nil {
		return fail(err)
	}
	for _, change := range set.Changes {
		if change.ExpectedVersion >= math.MaxInt64 {
			return fail(fmt.Errorf("%w: SQLite record versions must fit positive signed 64-bit integers", memory.ErrInvalid))
		}
	}
	for _, source := range set.Preconditions {
		if source.Version > math.MaxInt64 {
			return fail(fmt.Errorf("%w: source version exceeds SQLite range", memory.ErrInvalid))
		}
	}
	set = set.Clone()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fail(fmt.Errorf("sqlite: begin commit: %w", err))
	}
	defer tx.Rollback()
	abort := func(err error) (store.CommitResult, error) { return fail(rollbackError(tx, err)) }
	for _, source := range set.Preconditions {
		record, err := getRecord(ctx, tx, source.Ref)
		if errors.Is(err, memory.ErrNotFound) || (err == nil && record.Version != source.Version) {
			return abort(fmt.Errorf("%w: source %s", store.ErrConflict, source.Ref.ID))
		}
		if err != nil {
			return abort(err)
		}
	}
	staged := make([]memory.Memory, len(set.Changes))
	now := time.Now().UTC()
	for i, change := range set.Changes {
		current, err := getRecord(ctx, tx, change.Ref)
		exists := err == nil
		if err != nil && !errors.Is(err, memory.ErrNotFound) {
			return abort(err)
		}
		if (change.Kind == memory.ChangeCreate && exists) || (change.Kind != memory.ChangeCreate && (!exists || current.Version != change.ExpectedVersion)) {
			return abort(fmt.Errorf("%w: target %s", store.ErrConflict, change.Ref.ID))
		}
		record := current.Clone()
		if change.Draft != nil {
			draft := change.Draft.Clone()
			record = memory.Memory{Ref: change.Ref, Kind: draft.Kind, Content: draft.Content, Attributes: draft.Attributes, Status: memory.StatusActive, RecordedAt: now, ValidFrom: draft.ValidFrom, ValidUntil: draft.ValidUntil, ExpiresAt: draft.ExpiresAt, Sources: draft.Sources}
		}
		record.Version = change.ExpectedVersion + 1
		switch change.Kind {
		case memory.ChangeSupersede:
			record.Status = memory.StatusSuperseded
		case memory.ChangeForget:
			record.Status = memory.StatusDeleted
		}
		staged[i] = record
	}
	for _, record := range staged {
		payload, err := json.Marshal(record)
		if err != nil {
			return abort(fmt.Errorf("sqlite: encode changed record: %w", err))
		}
		args := append(refArgs(record.Ref), int64(record.Version), payload)
		if _, err = tx.ExecContext(ctx, "INSERT INTO gm_records(tenant,namespace,owner_type,owner_id,layer,id,version,payload) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(tenant,namespace,owner_type,owner_id,layer,id) DO UPDATE SET version=excluded.version,payload=excluded.payload", args...); err != nil {
			return abort(fmt.Errorf("sqlite: write changed record: %w", err))
		}
	}
	if err := ctx.Err(); err != nil {
		return abort(err)
	}
	if err := tx.Commit(); err != nil {
		return fail(errors.Join(store.ErrOutcomeUnknown, fmt.Errorf("sqlite: commit: %w", err)))
	}
	for i, record := range staged {
		copy := record.Clone()
		result.Outcomes[i].Status = store.CommitApplied
		result.Outcomes[i].Memory = &copy
	}
	return result, nil
}
