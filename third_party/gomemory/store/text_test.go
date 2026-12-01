package store_test

import (
	"errors"
	"testing"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/store"
)

func TestTextBatchValidate(t *testing.T) {
	partition := memory.Partition{Scope: memory.Scope{Tenant: "t", Namespace: "app", OwnerType: "user", OwnerID: "a"}, Layer: "facts"}
	valid := func() store.TextBatch {
		return store.TextBatch{OperationID: "op", Partition: partition, Changes: []store.TextChange{{
			Snapshot: memory.VersionedRef{Ref: memory.MemoryRef{Partition: partition, ID: "1"}, Version: 2},
			Action:   store.IndexUpsert, Text: "original document",
		}}}
	}
	if err := valid().Validate(); err != nil {
		t.Fatal(err)
	}
	removal := valid()
	removal.Changes[0].Action, removal.Changes[0].Text = store.IndexRemove, ""
	if err := removal.Validate(); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*store.TextBatch){
		"operation":     func(b *store.TextBatch) { b.OperationID = " " },
		"partition":     func(b *store.TextBatch) { b.Partition.Scope.Tenant = "" },
		"empty":         func(b *store.TextBatch) { b.Changes = nil },
		"zero version":  func(b *store.TextBatch) { b.Changes[0].Snapshot.Version = 0 },
		"empty ref":     func(b *store.TextBatch) { b.Changes[0].Snapshot.Ref.ID = "" },
		"foreign scope": func(b *store.TextBatch) { b.Changes[0].Snapshot.Ref.Partition.Scope.OwnerID = "other" },
		"foreign layer": func(b *store.TextBatch) { b.Changes[0].Snapshot.Ref.Partition.Layer = "other" },
		"duplicate versions": func(b *store.TextBatch) {
			other := b.Changes[0]
			other.Snapshot.Version++
			b.Changes = append(b.Changes, other)
		},
		"empty upsert":   func(b *store.TextBatch) { b.Changes[0].Text = " " },
		"remove payload": func(b *store.TextBatch) { b.Changes[0].Action = store.IndexRemove },
		"unknown action": func(b *store.TextBatch) { b.Changes[0].Action = "other" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			batch := valid()
			mutate(&batch)
			if err := batch.Validate(); !errors.Is(err, memory.ErrInvalid) {
				t.Fatalf("expected invalid batch, got %v", err)
			}
		})
	}
}
