package memory

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Scope is an exact ownership boundary, not an implicit inheritance tree.
// Applications authorize scopes before invoking the engine.
type Scope struct {
	Tenant    string
	Namespace string
	OwnerType string
	OwnerID   string
}

func (s Scope) Validate() error {
	if strings.TrimSpace(s.Tenant) == "" || strings.TrimSpace(s.Namespace) == "" ||
		strings.TrimSpace(s.OwnerType) == "" || strings.TrimSpace(s.OwnerID) == "" {
		return fmt.Errorf("%w: tenant, namespace, owner type and owner ID are required", ErrInvalid)
	}
	return nil
}

// Partition identifies a logical layer within an ownership scope.
type Partition struct {
	Scope Scope
	Layer string
}

func (p Partition) Validate() error {
	if err := p.Scope.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(p.Layer) == "" {
		return fmt.Errorf("%w: layer is required", ErrInvalid)
	}
	return nil
}

// MemoryRef always includes scope and layer; IDs alone are not lookup keys.
type MemoryRef struct {
	Partition Partition
	ID        string
}

func (r MemoryRef) Validate() error {
	if err := r.Partition.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(r.ID) == "" {
		return fmt.Errorf("%w: memory ID is required", ErrInvalid)
	}
	return nil
}

type Kind string

const (
	KindRaw        Kind = "raw"
	KindFact       Kind = "fact"
	KindPreference Kind = "preference"
	KindEvent      Kind = "event"
	KindProcedure  Kind = "procedure"
	KindSummary    Kind = "summary"
)

type Status string

const (
	StatusActive     Status = "active"
	StatusSuperseded Status = "superseded"
	StatusDeleted    Status = "deleted"
)

type SourceRef struct {
	ID      string
	Role    string
	Memory  *MemoryRef
	Version uint64
}

// Memory is an authoritative record. Retrieval scores are deliberately separate.
// Attributes cannot override Scope, Layer or other first-class fields.
type Memory struct {
	Ref        MemoryRef
	Kind       Kind
	Content    string
	Attributes map[string]json.RawMessage
	Version    uint64
	Status     Status
	RecordedAt time.Time
	ValidFrom  *time.Time
	ValidUntil *time.Time
	ExpiresAt  *time.Time
	Sources    []SourceRef
	Supersedes []MemoryRef
}

// VisibleAt reports current-state visibility, not historical validity.
func (m Memory) VisibleAt(now time.Time) bool {
	return m.Status == StatusActive && (m.ExpiresAt == nil || now.Before(*m.ExpiresAt))
}

// Clone isolates all mutable fields from callers and concurrent consumers.
func (m Memory) Clone() Memory {
	m.Attributes = cloneAttributes(m.Attributes)
	m.ValidFrom = cloneTime(m.ValidFrom)
	m.ValidUntil = cloneTime(m.ValidUntil)
	m.ExpiresAt = cloneTime(m.ExpiresAt)
	if m.Sources != nil {
		sources := make([]SourceRef, len(m.Sources))
		copy(sources, m.Sources)
		for i := range sources {
			if sources[i].Memory != nil {
				ref := *sources[i].Memory
				sources[i].Memory = &ref
			}
		}
		m.Sources = sources
	}
	if m.Supersedes != nil {
		m.Supersedes = append([]MemoryRef{}, m.Supersedes...)
	}
	return m
}

func cloneAttributes(attrs map[string]json.RawMessage) map[string]json.RawMessage {
	if attrs == nil {
		return nil
	}
	cloned := make(map[string]json.RawMessage, len(attrs))
	for k, v := range attrs {
		cloned[k] = append(json.RawMessage(nil), v...)
	}
	return cloned
}

func cloneTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	value := *t
	return &value
}
