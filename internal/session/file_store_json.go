package session

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/solosw/solcode/internal/contextcompression"
)

// Encode archive and transcript entries separately: json.Encoder buffers each
// value in full, so encoding the whole session would still buffer its history.
func writeSessionJSON(w io.Writer, session *Session) error {
	header := *session
	header.Compression = nil
	header.Messages = nil
	header.MessageTimestamps = nil
	if err := writeJSONHeader(w, &header); err != nil {
		return err
	}
	if session.Compression != nil {
		if _, err := io.WriteString(w, ",\"compression\":"); err != nil {
			return err
		}
		if err := writeCompressionJSON(w, session.Compression); err != nil {
			return err
		}
	}
	if err := writeJSONArray(w, "messages", session.Messages); err != nil {
		return err
	}
	if err := writeJSONArray(w, "message_timestamps", session.MessageTimestamps); err != nil {
		return err
	}
	_, err := io.WriteString(w, "}\n")
	return err
}

func writeCompressionJSON(w io.Writer, state *contextcompression.State) error {
	header := *state
	header.Sources = nil
	header.Blocks = nil
	header.Active = nil
	if err := writeJSONHeader(w, &header); err != nil {
		return err
	}
	if len(state.Sources) > 0 {
		if _, err := io.WriteString(w, ",\"sources\":["); err != nil {
			return err
		}
		scratch := make([]byte, 32<<10)
		for i := range state.Sources {
			if i > 0 {
				if _, err := io.WriteString(w, ","); err != nil {
					return err
				}
			}
			if err := state.Sources[i].WriteSnapshotJSON(w, scratch); err != nil {
				return err
			}
		}
		if _, err := io.WriteString(w, "]"); err != nil {
			return err
		}
	}
	if err := writeJSONArray(w, "blocks", state.Blocks); err != nil {
		return err
	}
	if err := writeJSONArray(w, "active", state.Active); err != nil {
		return err
	}
	_, err := io.WriteString(w, "}")
	return err
}

// Headers retain their normal JSON field/omitempty handling; the large arrays
// are appended before closing the object. Both headers have required fields.
func writeJSONHeader(w io.Writer, header any) error {
	data, err := json.Marshal(header)
	if err != nil {
		return err
	}
	_, err = w.Write(data[:len(data)-1])
	return err
}

func writeJSONArray[T any](w io.Writer, name string, values []T) error {
	if len(values) == 0 {
		return nil
	}
	if _, err := fmt.Fprintf(w, ",%q:[", name); err != nil {
		return err
	}
	encoder := json.NewEncoder(w)
	for i := range values {
		if i > 0 {
			if _, err := io.WriteString(w, ","); err != nil {
				return err
			}
		}
		if err := encoder.Encode(&values[i]); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "]")
	return err
}
