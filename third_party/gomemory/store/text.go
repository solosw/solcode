package store

import (
	"context"
	"fmt"
	"strings"

	memory "github.com/solosw/gomemory"
)

// TextChange updates one versioned lexical document. Text is the original
// document content for upsert and must be empty for remove. Tokenization and
// ranking (for example BM25) belong to the injected index implementation.
type TextChange struct {
	Snapshot memory.VersionedRef
	Action   IndexAction
	Text     string
}

// TextBatch targets exactly one partition. OperationID is correlation only;
// it does not make updates to the authoritative store and index atomic.
type TextBatch struct {
	OperationID string
	Partition   memory.Partition
	Changes     []TextChange
}

func (b TextBatch) Validate() error {
	if strings.TrimSpace(b.OperationID) == "" || len(b.Changes) == 0 {
		return fmt.Errorf("%w: operation ID and text changes required", memory.ErrInvalid)
	}
	if err := b.Partition.Validate(); err != nil {
		return err
	}
	seen := make(map[memory.MemoryRef]bool, len(b.Changes))
	for _, change := range b.Changes {
		if err := change.Snapshot.Validate(); err != nil {
			return err
		}
		ref := change.Snapshot.Ref
		if ref.Partition != b.Partition || seen[ref] {
			return fmt.Errorf("%w: duplicate or foreign text index target", memory.ErrInvalid)
		}
		seen[ref] = true
		switch change.Action {
		case IndexUpsert:
			if strings.TrimSpace(change.Text) == "" {
				return fmt.Errorf("%w: text upsert content required", memory.ErrInvalid)
			}
		case IndexRemove:
			if change.Text != "" {
				return fmt.Errorf("%w: text remove must not carry content", memory.ErrInvalid)
			}
		default:
			return fmt.Errorf("%w: unsupported text index action", memory.ErrInvalid)
		}
	}
	return nil
}

// TextWriter is an optional capability, independent of VectorWriter and
// Repository. Implementations validate the complete batch before I/O and enforce
// exact partition isolation and version-monotonic updates. Replays of the same
// version/action/content are idempotent; conflicting same-version payloads are
// rejected. Remove retains a version watermark so old updates cannot resurrect
// the document. Outcomes align with input order, including partial failures.
// Applied means visible to SearchText on this index. Tokenization, BM25 k1/b,
// corpus statistics and physical persistence are implementation configuration;
// the library does not require a particular lexical algorithm or backend.
type TextWriter interface {
	ApplyText(context.Context, TextBatch) (IndexResult, error)
}
