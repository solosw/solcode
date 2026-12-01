package read

import (
	"context"
	"errors"
	"fmt"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/pack"
	"github.com/solosw/gomemory/rank"
	"github.com/solosw/gomemory/store"
)

type contextGroup struct {
	items  []pack.Item
	ranked rank.RankedCandidate
}

// finalize removes an entire derived group if any of its snapshots expires.
// It does not claim a transactional snapshot across backend/model calls.
func (r *LayeredContext) finalize(ctx context.Context, result *ContextResult, groups []contextGroup, budget int) error {
	// Canonical evidence may replace an equivalent working copy. Ranked only
	// describes root records whose snapshots remain in the rendered payload.
	defer func() {
		refs := make(map[memory.VersionedRef]bool)
		for _, item := range result.Bundle.Items {
			refs[item.Snapshot] = true
		}
		kept := result.Ranked[:0]
		for _, candidate := range result.Ranked {
			if refs[snapshotOf(candidate.Candidate.Memory)] {
				kept = append(kept, candidate)
			}
		}
		result.Ranked = kept
	}()
	var failures []error
	changed := false
	for {
		now := time.Now()
		kept := make([]contextGroup, 0, len(groups))
		removed := false
		for _, group := range groups {
			valid := true
			for _, item := range group.items {
				if item.Metadata != nil && item.Metadata.ExpiresAt != nil && !now.Before(*item.Metadata.ExpiresAt) {
					valid = false
					break
				}
			}
			if valid {
				kept = append(kept, group)
				continue
			}
			root := group.items[0]
			result.Omissions = append(result.Omissions, ContextOmission{Snapshot: root.Snapshot, Section: root.Metadata.Section, Reason: "expired_during_assembly"})
			removed = true
		}
		// Diagnostic recall also obeys the final visibility boundary.
		candidates := result.Recall.Candidates[:0]
		for _, candidate := range result.Recall.Candidates {
			if candidate.Memory.VisibleAt(now) {
				candidates = append(candidates, candidate)
			}
		}
		result.Recall.Candidates = candidates
		if removed {
			changed = true
			failures = append(failures, store.ErrConflict)
		}
		groups = kept
		if !changed {
			return nil
		}
		// If counting the reduced output fails, its previous TokenCount is no longer
		// valid. Clear the payload rather than return an uncounted/expired bundle.
		result.Bundle = pack.Bundle{}
		result.Ranked = nil
		var next pack.Bundle
		var ranked []rank.RankedCandidate
		for _, group := range groups {
			merged, err := mergeContext(next, group.items)
			if err != nil {
				return errors.Join(append(failures, err)...)
			}
			next = merged
			ranked = append(ranked, group.ranked)
		}
		if len(groups) == 0 {
			return errors.Join(failures...)
		}
		count, err := r.count(ctx, next)
		if err != nil {
			return errors.Join(append(failures, err)...)
		}
		if count > budget {
			return errors.Join(append(failures, fmt.Errorf("%w: tokenizer returned inconsistent context budget", memory.ErrInvalid))...)
		}
		next.TokenCount = count
		result.Bundle = next
		result.Ranked = ranked
		// Counting may itself cross a TTL. Each repeat must remove at least one
		// group, so this process is bounded by the accepted group count.
		expired := false
		now = time.Now()
		for _, group := range groups {
			for _, item := range group.items {
				if item.Metadata != nil && item.Metadata.ExpiresAt != nil && !now.Before(*item.Metadata.ExpiresAt) {
					expired = true
				}
			}
		}
		if !expired {
			return errors.Join(failures...)
		}
	}
}
