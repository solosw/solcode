package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/store"
)

func (s *Store) ReplaceGraph(ctx context.Context, p memory.Partition, edges []store.GraphEdge) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := store.ValidateGraph(p, edges); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	checked := map[memory.VersionedRef]bool{}
	for _, edge := range edges {
		for _, v := range []memory.VersionedRef{edge.From, edge.To} {
			if v.Version > math.MaxInt64 {
				return fmt.Errorf("%w: graph version exceeds SQLite range", memory.ErrInvalid)
			}
			if checked[v] {
				continue
			}
			checked[v] = true
			m, err := getRecord(ctx, tx, v.Ref)
			if err != nil {
				return err
			}
			if m.Version != v.Version || !m.VisibleAt(time.Now()) {
				return fmt.Errorf("%w: graph endpoint changed", store.ErrConflict)
			}
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM gm_edges WHERE "+partitionWhere, partitionArgs(p)...); err != nil {
		return rollbackError(tx, err)
	}
	for _, edge := range edges {
		data, err := json.Marshal(edge)
		if err != nil {
			return rollbackError(tx, err)
		}
		args := append(partitionArgs(p), edge.From.Ref.ID, edge.To.Ref.ID, edge.Relation, int64(edge.From.Version), int64(edge.To.Version), edge.Strength, data)
		if _, err := tx.ExecContext(ctx, "INSERT INTO gm_edges(tenant,namespace,owner_type,owner_id,layer,from_id,to_id,relation,from_version,to_version,strength,payload) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)", args...); err != nil {
			return rollbackError(tx, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return rollbackError(tx, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%w: graph commit: %v", store.ErrIndexOutcomeUnknown, err)
	}
	return nil
}

func (s *Store) Neighbors(ctx context.Context, q store.GraphQuery) ([]store.GraphEdge, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := q.Validate(); err != nil {
		return nil, err
	}
	if q.Source.Version > math.MaxInt64 {
		return nil, fmt.Errorf("%w: graph version exceeds SQLite range", memory.ErrInvalid)
	}
	args := append(partitionArgs(q.Source.Ref.Partition), q.Source.Ref.ID, int64(q.Source.Version), q.Source.Ref.ID, int64(q.Source.Version), q.Limit)
	rows, err := s.db.QueryContext(ctx, "SELECT payload FROM gm_edges WHERE "+partitionWhere+" AND ((from_id=? AND from_version=?) OR (to_id=? AND to_version=?)) ORDER BY strength DESC,relation,from_id,to_id LIMIT ?", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	edges := []store.GraphEdge{}
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var edge store.GraphEdge
		if err := json.Unmarshal(data, &edge); err != nil {
			return nil, err
		}
		if err := edge.Validate(q.Source.Ref.Partition); err != nil {
			return nil, err
		}
		if edge.From != q.Source && edge.To != q.Source {
			return nil, fmt.Errorf("%w: inconsistent graph payload", memory.ErrInvalid)
		}
		edges = append(edges, edge)
	}
	return edges, rows.Err()
}

var _ store.GraphReader = (*Store)(nil)
var _ store.GraphWriter = (*Store)(nil)
