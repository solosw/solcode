package contextcompression

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime"
	"sync"

	sdk "github.com/anthropics/anthropic-sdk-go"
)

// DiskArchive shares an immutable snapshot and a lazy, disk-backed canonical
// message cache between its entries, clones and forks. No SDK payload is cached
// in memory. The reader must remain immutable and usable for its lifetime.
type DiskArchive struct {
	reader io.ReaderAt
	mu     sync.Mutex
	cache  *os.File
	end    int64
}

// NewDiskArchive does not read the snapshot or create a cache file.
func NewDiskArchive(reader io.ReaderAt) *DiskArchive {
	return &DiskArchive{reader: reader}
}

// A disk entry holds the open snapshot, not its path: replacing or deleting the
// session must not change evidence retained by a clone or a child fork.
type diskEntry struct {
	snapshotRef  string
	snapshot     bool
	archive      *DiskArchive
	offset, size int64
	// Protected by archive.mu; published ranges never change.
	canonicalOffset, canonicalSize int64
	cached                         bool
}

// Entry retains one validated JSON entry without decoding its SDK payload.
func (a *DiskArchive) Entry(ref string, offset, size int64) Entry {
	return Entry{Ref: ref, disk: &diskEntry{archive: a, offset: offset, size: size}}
}

// SnapshotEntry is for ranges already validated by the session JSON scanner.
// The immutable open file remains the source even after a checkpoint rename.
func (a *DiskArchive) SnapshotEntry(ref string, offset, size int64) Entry {
	entry := a.Entry(ref, offset, size)
	entry.disk.snapshot = true
	entry.disk.snapshotRef = ref
	return entry
}

// WriteSnapshotJSON preserves unchanged cold entries verbatim. Fork hashes
// and renamed references still use the canonical SDK encoding.
func (e Entry) WriteSnapshotJSON(w io.Writer, scratch []byte) error {
	d := e.disk
	if d == nil || !d.snapshot || d.snapshotRef != e.Ref || len(scratch) == 0 {
		return e.WriteJSON(w, scratch)
	}
	for pos, left := d.offset, d.size; left > 0; {
		chunk := scratch[:min(int64(len(scratch)), left)]
		n, err := d.archive.reader.ReadAt(chunk, pos)
		if n != len(chunk) {
			if err == nil || err == io.EOF {
				return io.ErrUnexpectedEOF
			}
			return err
		}
		written, err := w.Write(chunk)
		if err != nil {
			return err
		}
		if written != n {
			return io.ErrShortWrite
		}
		pos += int64(n)
		left -= int64(n)
	}
	return nil
}

// DiskEntry retains a standalone entry. Use a shared DiskArchive for entries
// from the same snapshot so they also share a single cache file.
func DiskEntry(ref string, reader io.ReaderAt, offset, size int64) Entry {
	return NewDiskArchive(reader).Entry(ref, offset, size)
}

func (e Entry) message() (sdk.MessageParam, error) {
	if e.disk == nil {
		return e.Message, nil
	}
	// Decode the complete entry to preserve duplicate/null SDK field semantics.
	type plain Entry
	var decoded plain
	if err := json.NewDecoder(io.NewSectionReader(e.disk.archive.reader, e.disk.offset, e.disk.size)).Decode(&decoded); err != nil {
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

func (e Entry) canonicalMessage() (*io.SectionReader, error) {
	a := e.disk.archive
	a.mu.Lock()
	defer a.mu.Unlock()
	if !e.disk.cached {
		message, err := e.message()
		if err != nil {
			return nil, err
		}
		data, err := json.Marshal(message)
		if err != nil {
			return nil, err
		}
		if a.cache == nil {
			file, err := os.CreateTemp("", "solcode-archive-*")
			if err != nil {
				return nil, err
			}
			// Unlink before writing sensitive history. The open descriptor remains
			// usable and is reclaimed by os.File even on process exit without GC.
			if err := os.Remove(file.Name()); err != nil {
				file.Close()
				os.Remove(file.Name())
				return nil, err
			}
			a.cache = file
		}
		n, err := a.cache.WriteAt(data, a.end)
		if err != nil {
			return nil, err
		}
		if n != len(data) {
			return nil, io.ErrShortWrite
		}
		e.disk.canonicalOffset, e.disk.canonicalSize = a.end, int64(n)
		a.end += int64(n)
		e.disk.cached = true
	}
	return io.NewSectionReader(a.cache, e.disk.canonicalOffset, e.disk.canonicalSize), nil
}

// WriteJSON streams the same canonical entry as MarshalJSON, reusing a
// disk-backed message after its first successful encoding. Ref is encoded on
// every call, since a copied Entry may have a different ref. scratch is reused
// by the caller across entries; nil uses io.CopyBuffer's default allocation.
// The cache optimization is Unix-specific: Windows uses the original encoder
// rather than leaving a named temporary copy of sensitive history.
func (e Entry) WriteJSON(w io.Writer, scratch []byte) error {
	if e.disk == nil || runtime.GOOS == "windows" {
		return json.NewEncoder(w).Encode(e)
	}
	defer runtime.KeepAlive(e.disk.archive)
	message, err := e.canonicalMessage()
	if err != nil {
		return err
	}
	ref, err := json.Marshal(e.Ref)
	if err != nil {
		return err
	}
	prefix := append([]byte("{\"ref\":"), ref...)
	prefix = append(prefix, ",\"message\":"...)
	if n, err := w.Write(prefix); err != nil {
		return err
	} else if n != len(prefix) {
		return io.ErrShortWrite
	}
	if n, err := io.CopyBuffer(w, message, scratch); err != nil {
		return err
	} else if n != message.Size() {
		return io.ErrUnexpectedEOF
	}
	n, err := io.WriteString(w, "}")
	if err == nil && n != 1 {
		err = io.ErrShortWrite
	}
	return err
}
