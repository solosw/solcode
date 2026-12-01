package memory

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// VersionedRef identifies an immutable snapshot, not just a logical record.
// Source-dependent processing must verify this version before committing.
type VersionedRef struct {
	Ref     MemoryRef
	Version uint64
}

func (r VersionedRef) Validate() error {
	if err := r.Ref.Validate(); err != nil {
		return err
	}
	if r.Version == 0 {
		return fmt.Errorf("%w: snapshot version must be positive", ErrInvalid)
	}
	return nil
}

// Draft is uncommitted content. It has no ID, scope, version or commit status:
// the application assigns the target partition and validates model proposals.
type Draft struct {
	Kind       Kind
	Content    string
	Attributes map[string]json.RawMessage
	ValidFrom  *time.Time
	ValidUntil *time.Time
	ExpiresAt  *time.Time
	Sources    []SourceRef
}

func (d Draft) Validate() error {
	if strings.TrimSpace(d.Content) == "" || strings.TrimSpace(string(d.Kind)) == "" {
		return fmt.Errorf("%w: draft kind and content are required", ErrInvalid)
	}
	for key, value := range d.Attributes {
		if !json.Valid(value) {
			return fmt.Errorf("%w: attribute %q must be valid JSON", ErrInvalid, key)
		}
	}
	if d.ValidFrom != nil && d.ValidUntil != nil && !d.ValidUntil.After(*d.ValidFrom) {
		return fmt.Errorf("%w: valid-until must be after valid-from", ErrInvalid)
	}
	for _, source := range d.Sources {
		if source.Memory != nil {
			if err := (VersionedRef{Ref: *source.Memory, Version: source.Version}).Validate(); err != nil {
				return err
			}
		} else if strings.TrimSpace(source.ID) == "" {
			return fmt.Errorf("%w: external source ID is required", ErrInvalid)
		}
	}
	return nil
}

func (d Draft) Clone() Draft {
	record := (Memory{Kind: d.Kind, Content: d.Content, Attributes: d.Attributes,
		ValidFrom: d.ValidFrom, ValidUntil: d.ValidUntil, ExpiresAt: d.ExpiresAt, Sources: d.Sources}).Clone()
	return Draft{Kind: record.Kind, Content: record.Content, Attributes: record.Attributes,
		ValidFrom: record.ValidFrom, ValidUntil: record.ValidUntil, ExpiresAt: record.ExpiresAt, Sources: record.Sources}
}
