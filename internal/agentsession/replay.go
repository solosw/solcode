package agentsession

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
)

// ListReplayRecords discovers ownership without decoding transcripts or archives.
func (s *FileStore) ListReplayRecords(ctx context.Context) ([]*agent.Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(s.dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	parser := mailboxJSON{ctx: ctx, replay: true}
	var out []*agent.Record
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		r, err := s.readReplayRecord(ctx, agent.AgentID(strings.TrimSuffix(entry.Name(), ".json")), &parser)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// LoadReplayRecord reads one visible transcript, never its compression archive.
func (s *FileStore) LoadReplayRecord(ctx context.Context, id agent.AgentID) (*agent.Record, error) {
	parser := mailboxJSON{ctx: ctx, replay: true, messages: true}
	return s.readReplayRecord(ctx, id, &parser)
}

func (s *FileStore) readReplayRecord(ctx context.Context, id agent.AgentID, parser *mailboxJSON) (*agent.Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !agent.ValidID(string(id)) {
		return nil, fmt.Errorf("invalid agent id")
	}
	file, err := os.Open(filepath.Join(s.dir, string(id)+".json"))
	if os.IsNotExist(err) {
		return nil, fmt.Errorf("%w: %s", agent.ErrNotFound, id)
	}
	if err != nil {
		return nil, err
	}
	var saved struct {
		Subagent json.RawMessage    `json:"subagent"`
		Messages []sdk.MessageParam `json:"messages"`
	}
	parser.r, parser.pos, parser.end, parser.offset, parser.readErr = file, 0, 0, 0, nil
	parser.out = parser.out[:0]
	parseErr := parser.decode(&saved)
	closeErr := file.Close()
	if parseErr != nil {
		return nil, fmt.Errorf("parse agent %q: %w", id, parseErr)
	}
	if closeErr != nil {
		return nil, closeErr
	}
	var r agent.Record
	if err := json.Unmarshal(saved.Subagent, &r); err != nil {
		return nil, fmt.Errorf("parse agent %q metadata: %w", id, err)
	}
	if r.Status.ID != id || r.Config.ID != id {
		return nil, fmt.Errorf("agent metadata id mismatch")
	}
	// Load has always used top-level messages, including when empty in old files.
	r.Messages = saved.Messages
	return &r, nil
}
