package contextcompression

import (
	"encoding/json"
	"fmt"
	"io"

	sdk "github.com/anthropics/anthropic-sdk-go"
)

// A disk entry holds the open snapshot, not its path: replacing or deleting the
// session must not change evidence retained by a clone or a child fork.
type diskEntry struct {
	reader       io.ReaderAt
	offset, size int64
}

// DiskEntry retains one validated JSON entry without decoding its SDK payload.
// The reader must remain immutable and usable for the lifetime of the entry.
func DiskEntry(ref string, reader io.ReaderAt, offset, size int64) Entry {
	return Entry{Ref: ref, disk: &diskEntry{reader: reader, offset: offset, size: size}}
}

func (e Entry) message() (sdk.MessageParam, error) {
	if e.disk == nil {
		return e.Message, nil
	}
	// Decode the complete entry to preserve duplicate/null SDK field semantics.
	type plain Entry
	var decoded plain
	if err := json.NewDecoder(io.NewSectionReader(e.disk.reader, e.disk.offset, e.disk.size)).Decode(&decoded); err != nil {
		return sdk.MessageParam{}, fmt.Errorf("read archived context %q: %w", e.Ref, err)
	}
	return decoded.Message, nil
}

func (e Entry) MarshalJSON() ([]byte, error) {
	message, err := e.message()
	if err != nil {
		return nil, err
	}
	// Normal encoding remains canonical, including for the fork snapshot hash.
	return json.Marshal(struct {
		Ref     string           `json:"ref"`
		Message sdk.MessageParam `json:"message"`
	}{e.Ref, message})
}
