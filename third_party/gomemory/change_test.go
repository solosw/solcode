package memory_test

import (
	"errors"
	"testing"
	"time"

	memory "github.com/solosw/gomemory"
)

func validChangeSet() memory.ChangeSet {
	partition := memory.Partition{Scope: testScope(), Layer: "facts"}
	return memory.ChangeSet{OperationID: "operation", Partition: partition, Changes: []memory.Change{{
		Ref: memory.MemoryRef{Partition: partition, ID: "target"}, Kind: memory.ChangeCreate,
		Draft: &memory.Draft{Kind: memory.KindFact, Content: "fact"},
	}}}
}

func TestChangeSetRejectsUnsafeProposals(t *testing.T) {
	tests := map[string]func(*memory.ChangeSet){
		"missing operation":       func(s *memory.ChangeSet) { s.OperationID = " " },
		"empty changes":           func(s *memory.ChangeSet) { s.Changes = nil },
		"wrong partition":         func(s *memory.ChangeSet) { s.Changes[0].Ref.Partition.Layer = "other" },
		"duplicate target":        func(s *memory.ChangeSet) { s.Changes = append(s.Changes, s.Changes[0]) },
		"create existing version": func(s *memory.ChangeSet) { s.Changes[0].ExpectedVersion = 1 },
		"replace without CAS":     func(s *memory.ChangeSet) { s.Changes[0].Kind = memory.ChangeReplace },
		"forget carries draft":    func(s *memory.ChangeSet) { s.Changes[0].Kind = memory.ChangeForget; s.Changes[0].ExpectedVersion = 1 },
		"unsupported operation":   func(s *memory.ChangeSet) { s.Changes[0].Kind = "hard_delete_everything" },
		"source without version check": func(s *memory.ChangeSet) {
			ref := s.Changes[0].Ref
			ref.ID = "source"
			s.Changes[0].Draft.Sources = []memory.SourceRef{{Memory: &ref, Version: 3}}
		},
		"inconsistent dependencies": func(s *memory.ChangeSet) {
			ref := s.Changes[0].Ref
			ref.ID = "source"
			s.Preconditions = []memory.VersionedRef{{Ref: ref, Version: 1}, {Ref: ref, Version: 2}}
		},
		"foreign dependency": func(s *memory.ChangeSet) {
			ref := s.Changes[0].Ref
			ref.Partition.Scope.OwnerID = "bob"
			s.Preconditions = []memory.VersionedRef{{Ref: ref, Version: 1}}
		},
		"contradicting target version": func(s *memory.ChangeSet) {
			s.Changes[0].Kind = memory.ChangeReplace
			s.Changes[0].ExpectedVersion = 2
			s.Preconditions = []memory.VersionedRef{{Ref: s.Changes[0].Ref, Version: 1}}
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			set := validChangeSet()
			mutate(&set)
			if err := set.Validate(); !errors.Is(err, memory.ErrInvalid) {
				t.Fatalf("unsafe proposal accepted: %v", err)
			}
		})
	}
}

func TestVersionedSummaryAndStatusChanges(t *testing.T) {
	set := validChangeSet()
	source := set.Changes[0].Ref
	source.Partition.Layer = "session"
	source.ID = "message"
	set.Changes[0].Draft.Kind = memory.KindSummary
	set.Changes[0].Draft.Sources = []memory.SourceRef{{Memory: &source, Version: 3}}
	set.Preconditions = []memory.VersionedRef{{Ref: source, Version: 3}}
	if err := set.Validate(); err != nil {
		t.Fatal(err)
	}
	cloned := set.Clone()
	cloned.Changes[0].Draft.Sources[0].Memory.ID = "changed"
	cloned.Changes[0].Draft.Content = "changed"
	cloned.Preconditions[0].Version = 4
	if set.Changes[0].Draft.Sources[0].Memory.ID != "message" || set.Changes[0].Draft.Content != "fact" || set.Preconditions[0].Version != 3 {
		t.Fatal("clone shared memory")
	}
	for _, kind := range []memory.ChangeKind{memory.ChangeForget, memory.ChangeSupersede} {
		status := validChangeSet()
		status.Changes[0].Kind = kind
		status.Changes[0].ExpectedVersion = 5
		status.Changes[0].Draft = nil
		if err := status.Validate(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDraftValidation(t *testing.T) {
	now := time.Now()
	cases := []memory.Draft{
		{Kind: memory.KindFact},
		{Content: "no kind"},
		{Kind: memory.KindFact, Content: "x", Sources: []memory.SourceRef{{}}},
		{Kind: memory.KindFact, Content: "x", ValidFrom: &now, ValidUntil: &now},
	}
	for _, draft := range cases {
		if err := draft.Validate(); !errors.Is(err, memory.ErrInvalid) {
			t.Fatalf("invalid draft accepted: %+v, %v", draft, err)
		}
	}
}
