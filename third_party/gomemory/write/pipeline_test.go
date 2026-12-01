package write_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/consolidate"
	"github.com/solosw/gomemory/extract"
	"github.com/solosw/gomemory/resolve"
	"github.com/solosw/gomemory/store"
	"github.com/solosw/gomemory/write"
)

type pipelineCommitFunc func(context.Context, memory.ChangeSet) (store.CommitResult, error)

func (f pipelineCommitFunc) Commit(ctx context.Context, set memory.ChangeSet) (store.CommitResult, error) {
	return f(ctx, set)
}

type pipelineIndexFunc func(context.Context, write.IndexRequest) (write.IndexReceipt, error)

func (f pipelineIndexFunc) Index(ctx context.Context, req write.IndexRequest) (write.IndexReceipt, error) {
	return f(ctx, req)
}

func processingInput() write.ProcessingRequest {
	return write.ProcessingRequest{OperationID: "operation", Input: memory.WriteRequest{
		RememberRequest: memory.RememberRequest{
			Scope:   memory.Scope{Tenant: "tenant", Namespace: "app", OwnerType: "user", OwnerID: "alice"},
			Content: "input", Sources: []memory.SourceRef{{ID: "message-1", Role: "user"}},
		}, Layer: "facts",
	}}
}

func pipelineConfig() write.ProcessingConfig {
	return write.ProcessingConfig{
		Preparer: write.PreparerFunc(func(_ context.Context, req write.PreparationRequest) (write.Preparation, error) {
			return write.Preparation{Drafts: []memory.Draft{{Kind: memory.KindFact, Content: req.Input.Content, Sources: req.Input.Sources}}}, nil
		}),
		Resolver: resolve.ResolverFunc(func(_ context.Context, req resolve.Request) (resolve.Result, error) {
			set := memory.ChangeSet{OperationID: req.OperationID, Partition: req.Partition}
			for i, d := range req.Drafts {
				draft := d.Clone()
				set.Changes = append(set.Changes, memory.Change{Ref: memory.MemoryRef{Partition: req.Partition, ID: fmt.Sprintf("memory-%d", i)}, Kind: memory.ChangeCreate, Draft: &draft})
				for _, source := range draft.Sources {
					if source.Memory != nil {
						set.Preconditions = append(set.Preconditions, memory.VersionedRef{Ref: *source.Memory, Version: source.Version})
					}
				}
			}
			return resolve.Result{Changes: set}, nil
		}),
		Committer: pipelineCommitFunc(func(_ context.Context, set memory.ChangeSet) (store.CommitResult, error) {
			return acknowledge(set), nil
		}),
	}
}

func acknowledge(set memory.ChangeSet) store.CommitResult {
	result := store.CommitResult{OperationID: set.OperationID}
	for _, change := range set.Changes {
		record := memory.Memory{Ref: change.Ref, Version: change.ExpectedVersion + 1, Status: memory.StatusActive}
		if change.Draft != nil {
			record.Kind = change.Draft.Kind
			record.Content = change.Draft.Content
			record.Sources = change.Draft.Clone().Sources
		}
		if change.Kind == memory.ChangeForget {
			record.Status = memory.StatusDeleted
		}
		if change.Kind == memory.ChangeSupersede {
			record.Status = memory.StatusSuperseded
		}
		result.Outcomes = append(result.Outcomes, store.ChangeOutcome{Ref: change.Ref, Status: store.CommitApplied, Memory: &record})
	}
	return result
}

func runProcessor(t *testing.T, config write.ProcessingConfig) (write.ProcessingResult, error) {
	t.Helper()
	processor, err := write.NewProcessor(config)
	if err != nil {
		t.Fatal(err)
	}
	return processor.Process(context.Background(), processingInput())
}

func TestProcessingStagesAndIndexReceipt(t *testing.T) {
	config := pipelineConfig()
	indexCalled := false
	config.Indexer = pipelineIndexFunc(func(_ context.Context, req write.IndexRequest) (write.IndexReceipt, error) {
		indexCalled = true
		if req.OperationID != "operation" || len(req.Memories) != 1 || req.Memories[0].Version != 1 {
			t.Fatal("index did not receive committed snapshots")
		}
		return write.IndexReceipt{State: write.IndexSearchable, Snapshots: []memory.VersionedRef{{Ref: req.Memories[0].Ref, Version: 1}}}, nil
	})
	result, err := runProcessor(t, config)
	if err != nil || !indexCalled || result.Index.State != write.IndexSearchable || result.Commit.Outcomes[0].Memory.Content != "input" {
		t.Fatalf("processing flow: %+v, %v", result, err)
	}
}

func TestMalformedCommitCannotBecomeAcknowledgedWrite(t *testing.T) {
	config := pipelineConfig()
	config.Committer = pipelineCommitFunc(func(_ context.Context, set memory.ChangeSet) (store.CommitResult, error) {
		receipt := acknowledge(set)
		receipt.OperationID = "wrong-operation"
		return receipt, nil
	})
	indexed := false
	config.Indexer = pipelineIndexFunc(func(context.Context, write.IndexRequest) (write.IndexReceipt, error) {
		indexed = true
		return write.IndexReceipt{}, nil
	})
	processor, err := write.NewProcessor(config)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := write.BindProcessor(processor, func(context.Context, memory.WriteRequest) (string, error) { return "operation", nil })
	if err != nil {
		t.Fatal(err)
	}
	result, err := writer.Write(context.Background(), processingInput().Input)
	var failure *write.ProcessingError
	if !errors.Is(err, store.ErrOutcomeUnknown) || !errors.As(err, &failure) || len(result.Memories) != 0 || indexed {
		t.Fatalf("malformed receipt certified: %+v, %v", result, err)
	}
	if failure.Result.Commit.OperationID != "wrong-operation" {
		t.Fatal("receipt lost for reconciliation")
	}
}

func TestIndexFailureDoesNotEraseCommitSuccess(t *testing.T) {
	for _, invalid := range []func(write.IndexRequest) write.IndexReceipt{
		func(write.IndexRequest) write.IndexReceipt { return write.IndexReceipt{State: write.IndexSearchable} },
		func(req write.IndexRequest) write.IndexReceipt {
			return write.IndexReceipt{State: write.IndexSearchable, Snapshots: []memory.VersionedRef{{Ref: req.Memories[0].Ref, Version: 42}}}
		},
		func(req write.IndexRequest) write.IndexReceipt {
			snapshot := memory.VersionedRef{Ref: req.Memories[0].Ref, Version: 1}
			return write.IndexReceipt{State: write.IndexSearchable, Snapshots: []memory.VersionedRef{snapshot}, Details: []store.IndexResult{{OperationID: req.OperationID, Outcomes: []store.IndexOutcome{{Snapshot: snapshot, Status: store.IndexRejected}}}}}
		},
	} {
		config := pipelineConfig()
		config.Indexer = pipelineIndexFunc(func(_ context.Context, req write.IndexRequest) (write.IndexReceipt, error) { return invalid(req), nil })
		result, err := runProcessor(t, config)
		if !errors.Is(err, memory.ErrInvalid) || result.Index.State != write.IndexIndeterminate || result.Commit.Outcomes[0].Status != store.CommitApplied {
			t.Fatalf("invalid searchable acknowledgement accepted: %+v, %v", result, err)
		}
	}
}

func TestUnknownCommitNeverGetsIndexed(t *testing.T) {
	config := pipelineConfig()
	config.Committer = pipelineCommitFunc(func(_ context.Context, set memory.ChangeSet) (store.CommitResult, error) {
		return store.CommitResult{OperationID: set.OperationID, Outcomes: []store.ChangeOutcome{{Ref: set.Changes[0].Ref, Status: store.CommitUnknown}}}, nil
	})
	called := false
	config.Indexer = pipelineIndexFunc(func(context.Context, write.IndexRequest) (write.IndexReceipt, error) {
		called = true
		return write.IndexReceipt{}, nil
	})
	result, err := runProcessor(t, config)
	if !errors.Is(err, store.ErrOutcomeUnknown) || called || result.Index.State != write.IndexNotRequested {
		t.Fatalf("unknown commit indexed: %+v, %v", result, err)
	}
}

func TestProcessingRejectsFabricatedProvenance(t *testing.T) {
	for _, atResolver := range []bool{false, true} {
		config := pipelineConfig()
		if atResolver {
			base := config.Resolver
			config.Resolver = resolve.ResolverFunc(func(ctx context.Context, req resolve.Request) (resolve.Result, error) {
				result, err := base.Resolve(ctx, req)
				ref := memory.MemoryRef{Partition: req.Partition, ID: "never-loaded"}
				result.Changes.Changes[0].Draft.Sources = []memory.SourceRef{{Memory: &ref, Version: 5}}
				result.Changes.Preconditions = []memory.VersionedRef{{Ref: ref, Version: 5}}
				return result, err
			})
		} else {
			config.Preparer = write.PreparerFunc(func(context.Context, write.PreparationRequest) (write.Preparation, error) {
				return write.Preparation{Drafts: []memory.Draft{{Kind: memory.KindFact, Content: "invented", Sources: []memory.SourceRef{{ID: "never-supplied"}}}}}, nil
			})
		}
		called := false
		config.Committer = pipelineCommitFunc(func(context.Context, memory.ChangeSet) (store.CommitResult, error) {
			called = true
			return store.CommitResult{}, nil
		})
		_, err := runProcessor(t, config)
		if !errors.Is(err, memory.ErrInvalid) || called {
			t.Fatalf("fabricated provenance committed: %v", err)
		}
	}
}

func TestBoundProcessorPreCommitFailureIsNotUnknownOutcome(t *testing.T) {
	for _, cancellation := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		config := pipelineConfig()
		base := config.Resolver
		config.Resolver = resolve.ResolverFunc(func(ctx context.Context, req resolve.Request) (resolve.Result, error) {
			result, err := base.Resolve(ctx, req)
			if cancellation {
				cancel()
			} else {
				result.Changes.Changes[0].Draft.Sources = []memory.SourceRef{{ID: "fabricated"}}
			}
			return result, err
		})
		called := false
		config.Committer = pipelineCommitFunc(func(context.Context, memory.ChangeSet) (store.CommitResult, error) {
			called = true
			return store.CommitResult{}, nil
		})
		processor, err := write.NewProcessor(config)
		if err != nil {
			t.Fatal(err)
		}
		writer, err := write.BindProcessor(processor, func(context.Context, memory.WriteRequest) (string, error) { return "operation", nil })
		if err != nil {
			t.Fatal(err)
		}
		result, err := writer.Write(ctx, processingInput().Input)
		cancel()
		expected := memory.ErrInvalid
		if cancellation {
			expected = context.Canceled
		}
		var failure *write.ProcessingError
		if !errors.Is(err, expected) || errors.Is(err, store.ErrOutcomeUnknown) || called || len(result.Memories) != 0 ||
			!errors.As(err, &failure) || failure.Result.CommitAttempted {
			t.Fatalf("pre-commit error misclassified: %+v, %v", result, err)
		}
	}
}

func TestProcessingRejectsResolverScopeChange(t *testing.T) {
	config := pipelineConfig()
	base := config.Resolver
	config.Resolver = resolve.ResolverFunc(func(ctx context.Context, req resolve.Request) (resolve.Result, error) {
		result, err := base.Resolve(ctx, req)
		result.Changes.Partition.Scope.OwnerID = "bob"
		return result, err
	})
	_, err := runProcessor(t, config)
	if !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("resolver scope change accepted: %v", err)
	}
}

func TestProcessingNoOpDoesNotCommit(t *testing.T) {
	config := pipelineConfig()
	config.Resolver = resolve.ResolverFunc(func(_ context.Context, req resolve.Request) (resolve.Result, error) {
		return resolve.Result{Changes: memory.ChangeSet{OperationID: req.OperationID, Partition: req.Partition}}, nil
	})
	called := false
	config.Committer = pipelineCommitFunc(func(context.Context, memory.ChangeSet) (store.CommitResult, error) {
		called = true
		return store.CommitResult{}, nil
	})
	result, err := runProcessor(t, config)
	if err != nil || called || len(result.Commit.Outcomes) != 0 {
		t.Fatalf("no-op was committed: %+v, %v", result, err)
	}
}

func TestModelPreparersPreserveInputsAndSources(t *testing.T) {
	req := processingInput().Input
	extractor := extract.ExtractorFunc(func(_ context.Context, input extract.Request) (extract.Result, error) {
		if input.Partition.Scope != req.Scope || input.Messages[0].Sources[0].ID != "message-1" {
			t.Fatal("extractor input lost provenance")
		}
		return extract.Result{Drafts: []memory.Draft{{Kind: memory.KindFact, Content: "extracted", Sources: input.Messages[0].Sources}}}, nil
	})
	preparer, err := write.Extracting(extractor, "facts only")
	if err != nil {
		t.Fatal(err)
	}
	result, err := preparer.Prepare(context.Background(), write.PreparationRequest{Input: req})
	if err != nil || result.Drafts[0].Content != "extracted" {
		t.Fatalf("extract adapter: %+v, %v", result, err)
	}
	ref := memory.MemoryRef{Partition: memory.Partition{Scope: req.Scope, Layer: req.Layer}, ID: "source"}
	summarizer := consolidate.SummarizerFunc(func(_ context.Context, input consolidate.SummaryRequest) (consolidate.SummaryResult, error) {
		if len(input.Items) != 2 || input.Items[1].Sources[0].Version != 3 || input.MaxOutputTokens != 128 {
			t.Fatal("summary inputs missing version/budget")
		}
		return consolidate.SummaryResult{Content: "summary", Sources: input.Items[1].Sources}, nil
	})
	preparer, err = write.Summarizing(summarizer, 128, "compress")
	if err != nil {
		t.Fatal(err)
	}
	result, err = preparer.Prepare(context.Background(), write.PreparationRequest{Input: req, Existing: []memory.Memory{{Ref: ref, Content: "previous", Version: 3}}})
	if err != nil || result.Drafts[0].Kind != memory.KindSummary || result.Drafts[0].Sources[0].Version != 3 {
		t.Fatalf("summary adapter: %+v, %v", result, err)
	}
}
