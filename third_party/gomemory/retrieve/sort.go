package retrieve

import (
	"sort"

	memory "github.com/solosw/gomemory"
)

func sortRecords(records []memory.Memory) {
	sort.Slice(records, func(i, j int) bool {
		if records[i].RecordedAt.Equal(records[j].RecordedAt) {
			return records[i].Ref.ID < records[j].Ref.ID
		}
		return records[i].RecordedAt.After(records[j].RecordedAt)
	})
}
