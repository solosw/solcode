package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	gomemory "github.com/solosw/gomemory"
	memorymodel "github.com/solosw/solcode/internal/memory"
	"github.com/solosw/solcode/internal/session"
	"github.com/solosw/solcode/internal/tool"
)

func (a *App) WriteMemory(ctx context.Context, req tool.MemoryWriteRequest) (tool.MemoryWriteResult, error) {
	if a == nil || a.memory == nil || !a.Config.Memory.Enabled {
		return tool.MemoryWriteResult{}, fmt.Errorf("memory is not enabled")
	}
	kind := gomemory.Kind(strings.ToLower(strings.TrimSpace(req.Kind)))
	if kind == "" {
		kind = gomemory.KindFact
	}
	projectKind := string(kind)
	switch kind {
	case gomemory.KindFact, gomemory.KindPreference, gomemory.KindEvent:
	case "rule", "habit":
		kind = gomemory.KindFact
	default:
		return tool.MemoryWriteResult{}, fmt.Errorf("invalid memory kind %q: expected fact, preference, rule, habit, or event", kind)
	}
	scopeName := strings.ToLower(strings.TrimSpace(req.Scope))
	if scopeName == "" {
		scopeName = "project"
	}
	if scopeName != "session" && scopeName != "project" {
		return tool.MemoryWriteResult{}, fmt.Errorf("invalid memory scope %q: expected session or project", scopeName)
	}
	if memorymodel.LooksSensitive(req.Text) {
		return tool.MemoryWriteResult{Reason: "sensitive content was not stored"}, nil
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		sessionID = a.Config.Session.DefaultSession
	}
	workDir := strings.TrimSpace(req.WorkDir)
	if workDir == "" {
		workDir = a.Config.WorkDir
	}
	layer := semanticLayer
	if scopeName == "session" {
		layer = workingLayer
	} else if projectKind == "preference" || projectKind == "rule" || projectKind == "habit" {
		layer = projectLayer
	} else if kind == gomemory.KindEvent {
		layer = episodicLayer
	}
	tags, _ := json.Marshal(req.Tags)
	meta, _ := json.Marshal(map[string]any{"reason": req.Reason, "importance": req.Importance})
	attributes := map[string]json.RawMessage{"tags": tags, "solcode": meta}
	if layer == projectLayer {
		attributes["project_kind"], _ = json.Marshal(projectKind)
	}
	item, err := a.memory.remember(ctx, layer, a.memory.scope(workDir, sessionID, layer), kind, req.Text, attributes, []gomemory.SourceRef{{ID: sessionID, Role: "session"}})
	if err != nil {
		return tool.MemoryWriteResult{}, err
	}
	return tool.MemoryWriteResult{ID: item.Ref.ID, Text: item.Content, Tier: layer, Kind: projectKind, Scope: scopeName, Stored: true}, nil
}

// saveProcedure is reached only by the local user command, never a model tool.
func (a *App) saveProcedure(ctx context.Context, workDir, sessionID, text string) (tool.MemoryWriteResult, error) {
	if a == nil || a.memory == nil || !a.Config.Memory.Enabled {
		return tool.MemoryWriteResult{}, fmt.Errorf("memory is not enabled")
	}
	if memorymodel.LooksSensitive(text) {
		return tool.MemoryWriteResult{Reason: "sensitive content was not stored"}, nil
	}
	if strings.TrimSpace(workDir) == "" {
		workDir = a.Config.WorkDir
	}
	if strings.TrimSpace(sessionID) == "" {
		sessionID = a.Config.Session.DefaultSession
	}
	item, err := a.memory.remember(ctx, proceduralLayer, a.memory.scope(workDir, sessionID, proceduralLayer), gomemory.KindProcedure, text, nil, []gomemory.SourceRef{{ID: sessionID, Role: "user_confirmed"}})
	if err != nil {
		return tool.MemoryWriteResult{}, err
	}
	return tool.MemoryWriteResult{ID: item.Ref.ID, Text: item.Content, Tier: proceduralLayer, Kind: string(item.Kind), Scope: "project", Stored: true}, nil
}

func (a *App) ReadMemory(ctx context.Context, req tool.MemoryReadRequest) (tool.MemoryReadResult, error) {
	if a == nil || a.memory == nil || !a.Config.Memory.Enabled {
		return tool.MemoryReadResult{}, fmt.Errorf("memory is not enabled")
	}
	scopeName := strings.ToLower(strings.TrimSpace(req.Scope))
	if scopeName != "" && scopeName != "session" && scopeName != "project" {
		return tool.MemoryReadResult{}, fmt.Errorf("invalid memory scope %q: expected session or project", scopeName)
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		sessionID = a.Config.Session.DefaultSession
	}
	workDir := strings.TrimSpace(req.WorkDir)
	if workDir == "" {
		workDir = a.Config.WorkDir
	}
	allowCross := a.sessionAllowsCrossSessionMemoryInWorkDir(ctx, sessionID, workDir)
	result := tool.MemoryReadResult{CrossSessionAllowed: allowCross}
	limit := req.Limit
	if limit <= 0 {
		limit = 8
	}
	if limit > 25 {
		limit = 25
	}
	layers := []string{projectLayer, workingLayer, semanticLayer, episodicLayer, proceduralLayer}
	if scopeName == "session" {
		layers = []string{workingLayer}
	} else if scopeName == "project" {
		layers = []string{projectLayer, semanticLayer, episodicLayer, proceduralLayer}
	}
	for _, layer := range layers {
		scope := a.memory.scope(workDir, sessionID, layer)
		var items []gomemory.Memory
		if id := strings.TrimSpace(req.ID); id != "" {
			ref := gomemory.MemoryRef{Partition: gomemory.Partition{Scope: scope, Layer: layer}, ID: id}
			item, err := a.memory.store.Get(ctx, ref)
			if errors.Is(err, gomemory.ErrNotFound) {
				continue
			}
			if err != nil {
				return tool.MemoryReadResult{}, err
			}
			if item.Ref != ref || !item.VisibleAt(time.Now()) || (layer != projectLayer && !allowCross && itemHasForeignSource(item, sessionID)) {
				continue
			}
			items = []gomemory.Memory{item}
		} else {
			var err error
			items, err = a.memory.recallAuthorized(ctx, layer, scope, req.Query, limit, sessionID, allowCross || layer == workingLayer || layer == projectLayer)
			if err != nil {
				return tool.MemoryReadResult{}, err
			}
		}
		for _, item := range items {
			kind := string(item.Kind)
			if layer == projectLayer {
				_ = json.Unmarshal(item.Attributes["project_kind"], &kind)
			}
			if req.Kind != "" && kind != req.Kind {
				continue
			}
			var tags []string
			_ = json.Unmarshal(item.Attributes["tags"], &tags)
			result.Entries = append(result.Entries, tool.MemoryEntry{ID: item.Ref.ID, Text: item.Content, Tier: layer, Kind: kind, Scope: item.Ref.Partition.Scope.OwnerType, Tags: tags, OtherSession: itemHasForeignSource(item, sessionID)})
			if len(result.Entries) >= limit {
				break
			}
		}
		if len(result.Entries) >= limit {
			break
		}
	}
	if len(result.Entries) == 0 {
		result.Note = "No matching memories."
	}
	return result, nil
}

func itemHasForeignSource(item gomemory.Memory, sessionID string) bool {
	if sessionID == "" || len(item.Sources) == 0 {
		return true
	}
	for _, source := range item.Sources {
		owner := source.ID
		switch source.Role {
		case "session", "user_confirmed", "compaction":
		case "completed_turn", "completed_session":
			split := strings.LastIndexByte(owner, ':')
			if split < 1 {
				return true
			}
			if _, err := strconv.Atoi(owner[split+1:]); err != nil {
				return true
			}
			owner = owner[:split]
		default:
			return true
		}
		if owner != sessionID {
			return true
		}
	}
	return false
}

func (a *App) sessionAllowsCrossSessionMemoryByID(ctx context.Context, sessionID string) bool {
	if a == nil {
		return false
	}
	return a.sessionAllowsCrossSessionMemoryInWorkDir(ctx, sessionID, a.Config.WorkDir)
}

func (a *App) sessionAllowsCrossSessionMemoryInWorkDir(ctx context.Context, sessionID, workDir string) bool {
	if a == nil || a.Sessions == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	current, err := a.Sessions.Load(ctx, session.SessionID(sessionID))
	if err != nil || current.Metadata.WorkDir == "" || projectMemoryID(current.Metadata.WorkDir) != projectMemoryID(workDir) {
		return false
	}
	return sessionAllowsCrossSessionMemory(current)
}
