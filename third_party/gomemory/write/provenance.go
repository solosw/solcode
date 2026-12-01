package write

import (
	"fmt"

	memory "github.com/solosw/gomemory"
)

type sourceKey struct {
	id        string
	role      string
	ref       memory.MemoryRef
	version   uint64
	hasMemory bool
}

func keyOf(source memory.SourceRef) sourceKey {
	key := sourceKey{id: source.ID, role: source.Role, version: source.Version, hasMemory: source.Memory != nil}
	if source.Memory != nil {
		key.ref = *source.Memory
	}
	return key
}

func sourceSet(input memory.WriteRequest, existing []memory.Memory) map[sourceKey]bool {
	allowed := make(map[sourceKey]bool)
	for _, source := range input.Sources {
		allowed[keyOf(source)] = true
	}
	for _, record := range existing {
		allowed[keyOf(memory.SourceRef{Memory: &record.Ref, Version: record.Version})] = true
		for _, source := range record.Sources {
			allowed[keyOf(source)] = true
		}
	}
	return allowed
}

func validateSources(draft memory.Draft, allowed map[sourceKey]bool) error {
	for _, source := range draft.Sources {
		if !allowed[keyOf(source)] {
			return fmt.Errorf("%w: draft cites a source not supplied to this processing request", memory.ErrInvalid)
		}
	}
	return nil
}
