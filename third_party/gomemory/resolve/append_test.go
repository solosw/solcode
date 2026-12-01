package resolve_test

import (
	"context"
	"errors"
	"testing"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/resolve"
)

func TestAppendPinsSourcesAndClonesDrafts(t *testing.T) {
	partition := memory.Partition{Scope: memory.Scope{Tenant: "tenant", Namespace: "test", OwnerType: "user", OwnerID: "alice"}, Layer: "facts"}
	source := memory.MemoryRef{Partition: partition, ID: "source"}
	req := resolve.Request{OperationID: "op", Partition: partition, Drafts: []memory.Draft{
		{Kind: memory.KindFact, Content: "one", Sources: []memory.SourceRef{{Memory: &source, Version: 2}}},
		{Kind: memory.KindFact, Content: "two", Sources: []memory.SourceRef{{Memory: &source, Version: 2}}},
	}}
	result, err := resolve.Append().Resolve(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if err := result.Changes.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(result.Changes.Preconditions) != 1 || len(result.Changes.Changes) != 2 {
		t.Fatalf("missing dependency or draft: %+v", result)
	}
	a, b := result.Changes.Changes[0], result.Changes.Changes[1]
	if a.Ref.ID == "" || a.Ref.ID == b.Ref.ID || a.Kind != memory.ChangeCreate {
		t.Fatalf("invalid assigned IDs: %+v", result)
	}
	req.Drafts[0].Content = "mutated"
	source.ID = "mutated"
	if a.Draft.Content != "one" || a.Draft.Sources[0].Memory.ID != "source" {
		t.Fatal("resolver retained mutable inputs")
	}
}

func TestAppendRejectsInconsistentSourcesAndCancellation(t *testing.T) {
	partition := memory.Partition{Scope: memory.Scope{Tenant: "tenant", Namespace: "test", OwnerType: "user", OwnerID: "alice"}, Layer: "facts"}
	source := memory.MemoryRef{Partition: partition, ID: "source"}
	req := resolve.Request{OperationID: "op", Partition: partition, Drafts: []memory.Draft{{Kind: memory.KindFact, Content: "one", Sources: []memory.SourceRef{{Memory: &source, Version: 1}, {Memory: &source, Version: 2}}}}}
	if _, err := resolve.Append().Resolve(context.Background(), req); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("expected conflicting source rejection, got %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := resolve.Append().Resolve(ctx, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}
