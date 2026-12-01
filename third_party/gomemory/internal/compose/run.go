// Package compose shares bounded scheduling between typed read and write plans.
package compose

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	memory "github.com/solosw/gomemory"
)

type Step[T any] struct {
	Name     string
	Required bool
	Run      func(context.Context) (T, error)
}

type Outcome[T any] struct {
	Step    Step[T]
	Value   T
	Err     error
	Skipped bool
}

// Run snapshots results in declaration order. parallel=0 means sequential;
// positive values bound concurrency within this group (not across nested groups).
func Run[T any](ctx context.Context, parallel int, steps []Step[T]) ([]Outcome[T], error) {
	if parallel < 0 || len(steps) == 0 {
		return nil, fmt.Errorf("%w: non-empty branches and valid concurrency are required", memory.ErrInvalid)
	}
	seen := make(map[string]bool, len(steps))
	outcomes := make([]Outcome[T], len(steps))
	for i, step := range steps {
		if strings.TrimSpace(step.Name) == "" || seen[step.Name] || step.Run == nil {
			return nil, fmt.Errorf("%w: branch names must be non-empty and unique, plans must be non-nil", memory.ErrInvalid)
		}
		seen[step.Name] = true
		outcomes[i] = Outcome[T]{Step: step, Skipped: true}
	}
	run := func(i int) {
		if ctx.Err() != nil {
			return
		}
		outcomes[i].Skipped = false
		outcomes[i].Value, outcomes[i].Err = steps[i].Run(ctx)
	}
	if parallel == 0 {
		for i := range steps {
			if ctx.Err() != nil {
				break
			}
			run(i)
			if outcomes[i].Err != nil && steps[i].Required {
				break
			}
		}
	} else {
		jobs := make(chan int, len(steps))
		for i := range steps {
			jobs <- i
		}
		close(jobs)
		var wg sync.WaitGroup
		for worker := 0; worker < min(parallel, len(steps)); worker++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range jobs {
					run(i)
				}
			}()
		}
		// Never return while a child may still commit writes. Plugins must honor ctx.
		wg.Wait()
	}
	var failures []error
	for _, outcome := range outcomes {
		if outcome.Step.Required && outcome.Err != nil {
			failures = append(failures, fmt.Errorf("branch %q: %w", outcome.Step.Name, outcome.Err))
		}
	}
	if err := ctx.Err(); err != nil {
		failures = append(failures, err)
	}
	return outcomes, errors.Join(failures...)
}
