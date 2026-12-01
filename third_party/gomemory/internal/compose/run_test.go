package compose

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	memory "github.com/solosw/gomemory"
)

func TestParallelBoundAndDeterministicResults(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var active, maximum atomic.Int32
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	steps := make([]Step[int], 8)
	for i := range steps {
		steps[i] = Step[int]{Name: string(rune('a' + i)), Required: true, Run: func(ctx context.Context) (int, error) {
			running := active.Add(1)
			defer active.Add(-1)
			for old := maximum.Load(); running > old; old = maximum.Load() {
				if maximum.CompareAndSwap(old, running) {
					break
				}
			}
			started <- struct{}{}
			select {
			case <-release:
				return i, nil
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}}
	}
	done := make(chan struct{})
	var outcomes []Outcome[int]
	var err error
	go func() { outcomes, err = Run(ctx, 2, steps); close(done) }()
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("workers did not start concurrently")
		}
	}
	close(release)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("workers did not finish")
	}
	if err != nil {
		t.Fatal(err)
	}
	if maximum.Load() != 2 {
		t.Fatalf("concurrency bound: %d", maximum.Load())
	}
	for i, outcome := range outcomes {
		if outcome.Value != i || outcome.Skipped {
			t.Fatalf("unstable declaration order: %+v", outcomes)
		}
	}
}

func TestRequiredFailuresDoNotCancelParallelSiblings(t *testing.T) {
	failure := errors.New("unavailable")
	var completed atomic.Int32
	outcomes, err := Run(context.Background(), 2, []Step[int]{
		{Name: "required", Required: true, Run: func(context.Context) (int, error) { return 7, failure }},
		{Name: "sibling", Required: true, Run: func(context.Context) (int, error) { completed.Add(1); return 8, nil }},
	})
	if !errors.Is(err, failure) || completed.Load() != 1 || outcomes[0].Value != 7 || outcomes[1].Value != 8 {
		t.Fatalf("parallel lost completed work: %+v, %v", outcomes, err)
	}
}

func TestParentCancellationCannotBeSuppressedByOptionalBranch(t *testing.T) {
	for _, concurrency := range []int{0, 1} {
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		outcomes, err := Run(ctx, concurrency, []Step[int]{
			{Name: "cancel", Run: func(context.Context) (int, error) { cancel(); return 1, context.Canceled }},
			{Name: "never", Run: func(context.Context) (int, error) { calls++; return 2, nil }},
		})
		cancel()
		if !errors.Is(err, context.Canceled) || calls != 0 || !outcomes[1].Skipped {
			t.Fatalf("cancellation lost: %+v, %v", outcomes, err)
		}
	}
}

func TestValidateAllBranchesBeforeExecution(t *testing.T) {
	calls := 0
	valid := Step[int]{Name: "same", Run: func(context.Context) (int, error) { calls++; return 1, nil }}
	for _, steps := range [][]Step[int]{nil, {valid, valid}, {valid, {Name: "nil"}}, {valid, {Name: " ", Run: valid.Run}}} {
		if _, err := Run(context.Background(), 0, steps); !errors.Is(err, memory.ErrInvalid) {
			t.Fatalf("expected configuration error: %v", err)
		}
	}
	if calls != 0 {
		t.Fatal("invalid plan executed a branch")
	}
}
