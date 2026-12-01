package read_test

import (
	"context"
	"errors"
	"testing"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/read"
)

func TestLayeredContextCanonicalEvidenceReplacesWorkingCopyBeforeBudget(t *testing.T) {
	original := contextRecord("episodic", "event", "I left my home country four years ago.")
	original.Sources = []memory.SourceRef{{ID: "turn-A", Role: "user"}}
	working := original.Clone()
	working.Ref.Partition.Layer = "working"
	working.Ref.Partition.Scope.OwnerType = "session"
	working.Ref.Partition.Scope.OwnerID = "session-one"
	working.Ref.ID = "working-copy"
	fact := contextRecord("semantic", "fact", "Alice moved away four years before the original message.")
	fact.Kind = memory.KindFact
	fact.Sources = []memory.SourceRef{contextMemorySource(original)}
	c := contextConfig(fact)
	c.Reader = contextStore(t, original)
	c.Inputs = append([]read.ContextInput{{Name: "working", Layer: "working", Scope: working.Ref.Partition.Scope, Recent: true, Source: contextSource(working)}}, c.Inputs...)
	r := contextReader(t, c)
	result, err := r.ReadContext(context.Background(), contextRequest())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Bundle.Items) != 2 || len(result.Ranked) != 1 {
		t.Fatalf("working copy was not replaced by canonical original: %+v", result)
	}
	for _, item := range result.Bundle.Items {
		if item.Snapshot.Ref == working.Ref {
			t.Fatal("duplicate working content survived")
		}
	}
	req := contextRequest()
	req.MaxTokens = result.Bundle.TokenCount
	bounded, err := r.ReadContext(context.Background(), req)
	if err != nil || len(bounded.Bundle.Items) != 2 || bounded.Bundle.TokenCount != req.MaxTokens {
		t.Fatalf("duplicate copy displaced complete fact group: %+v %v", bounded, err)
	}
}

func TestLayeredContextRejectsUnrelatedExtraResolvedSource(t *testing.T) {
	a := contextRecord("episodic", "A", "Claimed source.")
	a.Sources = []memory.SourceRef{{ID: "turn-A", Role: "user"}}
	b := contextRecord("episodic", "B", "Unrelated source.")
	b.Sources = []memory.SourceRef{{ID: "turn-B", Role: "user"}}
	fact := contextRecord("semantic", "F", "A derived fact.")
	fact.Kind = memory.KindFact
	fact.Sources = []memory.SourceRef{{ID: "turn-A", Role: "user"}}
	c := contextConfig(fact)
	c.Reader = contextStore(t, a, b)
	c.ResolveSources = func(context.Context, memory.Memory) ([]memory.VersionedRef, error) {
		return []memory.VersionedRef{contextRef(a), contextRef(b)}, nil
	}
	result, err := contextReader(t, c).ReadContext(context.Background(), contextRequest())
	if !errors.Is(err, memory.ErrInvalid) || len(result.Bundle.Items) != 0 {
		t.Fatalf("unrelated record accepted as evidence: %+v %v", result, err)
	}
}
