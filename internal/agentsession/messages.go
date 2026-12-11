package agentsession

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/session"
)

func (s *FileStore) LoadMessages(ctx context.Context) ([]agent.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(filepath.Join(s.dir, "mailbox"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []agent.Message
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".json")
		if !agent.ValidID(id) {
			return nil, fmt.Errorf("invalid mailbox message id")
		}
		saved, err := s.mailbox.Load(ctx, session.SessionID(id))
		if err != nil {
			return nil, err
		}
		var m agent.Message
		if err := json.Unmarshal(saved.Subagent, &m); err != nil {
			return nil, err
		}
		if m.ID != id {
			return nil, fmt.Errorf("message metadata id mismatch")
		}
		out = append(out, m)
	}
	return out, nil
}

func (s *FileStore) SaveMessage(ctx context.Context, m agent.Message) error {
	if !agent.ValidID(m.ID) {
		return fmt.Errorf("invalid mailbox message id")
	}
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	saved := session.NewSession(session.SessionID(m.ID), m.ProjectDir, "")
	saved.Subagent = data
	saved.Metadata.CreatedAt = m.CreatedAt
	return s.mailbox.Save(ctx, saved)
}

var _ agent.MessageStore = (*FileStore)(nil)
