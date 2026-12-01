package inmemory

import (
	"context"
	"encoding/json"
	"errors"
	memory "github.com/solosw/gomemory"
	"reflect"
	"testing"
	"time"
)

func snapshotFixture() memory.Memory {
	at := time.Date(2023, 5, 8, 12, 3, 4, 123, time.FixedZone("source", 3600))
	until := at.Add(time.Hour)
	ref := memory.MemoryRef{Partition: memory.Partition{Scope: memory.Scope{Tenant: "t", Namespace: "n", OwnerType: "user", OwnerID: "alice"}, Layer: "semantic"}, ID: "fact"}
	source := ref
	source.ID = "episode"
	source.Partition.Layer = "episodic"
	return memory.Memory{Ref: ref, Kind: memory.KindPreference, Content: "Go", Version: 7, Status: memory.StatusSuperseded, RecordedAt: at, ValidFrom: &at, ValidUntil: &until, ExpiresAt: &until, Attributes: map[string]json.RawMessage{"key": json.RawMessage(`{"x":1}`)}, Sources: []memory.SourceRef{{Memory: &source, Version: 3}}, Supersedes: []memory.MemoryRef{source}}
}
func TestRestorePreservesSnapshotsAndIsolation(t *testing.T) {
	ctx := context.Background()
	m := snapshotFixture()
	want := m.Clone()
	r := New()
	if err := r.Restore(ctx, []memory.Memory{m}); err != nil {
		t.Fatal(err)
	}
	m.Attributes["key"][0] = 0
	m.Sources[0].Memory.ID = "changed"
	*m.ExpiresAt = time.Now()
	m.Supersedes[0].ID = "changed"
	got, err := r.Get(ctx, want.Ref)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("snapshot changed: %+v %v", got, err)
	}
	got.Sources[0].Memory.ID = "changed"
	again, _ := r.Get(ctx, want.Ref)
	if !reflect.DeepEqual(again, want) {
		t.Fatal("returned alias")
	}
	if err := r.Restore(ctx, []memory.Memory{want}); !errors.Is(err, memory.ErrAlreadyExists) {
		t.Fatal(err)
	}
}
func TestRestoreRejectsInvalidAtomicallyAndHonorsCancellation(t *testing.T) {
	for _, change := range []func(*memory.Memory){
		func(m *memory.Memory) { m.Version = 0 }, func(m *memory.Memory) { m.RecordedAt = time.Time{} }, func(m *memory.Memory) { m.Status = "bad" }, func(m *memory.Memory) { m.Ref.Partition.Scope.OwnerID = "" }, func(m *memory.Memory) { m.Attributes["bad"] = json.RawMessage("invalid") }, func(m *memory.Memory) { m.Sources[0].Version = 0 }, func(m *memory.Memory) { m.ValidUntil = m.ValidFrom },
	} {
		r := New()
		valid := snapshotFixture()
		bad := valid.Clone()
		bad.Ref.ID = "bad"
		change(&bad)
		if err := r.Restore(context.Background(), []memory.Memory{valid, bad}); err == nil {
			t.Fatal("accepted invalid")
		}
		if len(r.records) != 0 {
			t.Fatal("partial restore")
		}
	}
	r := New()
	m := snapshotFixture()
	if err := r.Restore(context.Background(), []memory.Memory{m, m}); err == nil {
		t.Fatal("accepted duplicate")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.Restore(ctx, []memory.Memory{m}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(r.records) != 0 {
		t.Fatal("changed after cancel")
	}
}
