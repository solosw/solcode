package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	gomemory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/adapters/sqlite"
	"github.com/solosw/gomemory/read"
	"github.com/solosw/gomemory/retrieve"
	"github.com/solosw/gomemory/write"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/engine"
	memorymodel "github.com/solosw/solcode/internal/memory"
	"github.com/solosw/solcode/internal/organizer"
	"github.com/solosw/solcode/internal/session"
)

const (
	projectLayer    = "project"
	workingLayer    = "working"
	episodicLayer   = "episodic"
	semanticLayer   = "semantic"
	proceduralLayer = "procedural"
)

type memoryRuntime struct {
	writeMu      sync.Mutex
	store        *sqlite.Store
	engines      map[string]*gomemory.Engine
	graphWalks   map[string]*retrieve.Walk
	graphMu      sync.Mutex
	graphQueueMu sync.Mutex
	graphQueued  map[gomemory.Partition]bool
	projectID    string
	path         string
	embeddings   *memoryEmbeddings
	indexer      write.Indexer
	bgMu         sync.Mutex
	closing      bool
	jobs         sync.WaitGroup
	cancel       context.CancelFunc
	ctx          context.Context
}

func memoryConfigurationChanged(previous, next config.Config) bool {
	return previous.WorkDir != next.WorkDir || previous.Memory.Enabled != next.Memory.Enabled || previous.Memory.Path != next.Memory.Path || !reflect.DeepEqual(previous.Memory.Embedding, next.Memory.Embedding)
}

const memoryInitializationTimeout = 10 * time.Second

// Memory is optional: an unavailable store must not reject an ACP session or
// prevent a settings reload. Keep the configured preference for later retries.
func (a *App) openOptionalMemory(cfg config.Config) *memoryRuntime {
	runtime, err := openMemoryRuntime(context.Background(), cfg)
	if err != nil {
		message := "Memory unavailable; continuing without memory: " + err.Error()
		fmt.Fprintln(os.Stderr, "warning: "+message)
		if a.onStatus != nil {
			a.onStatus(message)
		}
	}
	return runtime
}

func openMemoryRuntime(ctx context.Context, cfg config.Config) (*memoryRuntime, error) {
	ctx, cancel := context.WithTimeout(ctx, memoryInitializationTimeout)
	defer cancel()
	path := cfg.Memory.Path
	if path == "" {
		path = config.DefaultMemoryPath(cfg.WorkDir)
	}
	return openConfiguredMemoryRuntime(ctx, cfg.WorkDir, path, cfg.Memory.Embedding)
}

func openMemoryRuntimeAt(ctx context.Context, workDir, path string) (*memoryRuntime, error) {
	return openConfiguredMemoryRuntime(ctx, workDir, path, config.EmbeddingConfig{})
}

func openConfiguredMemoryRuntime(ctx context.Context, workDir, path string, embeddingCfg config.EmbeddingConfig) (*memoryRuntime, error) {
	components, err := openMemoryEmbeddings(ctx, embeddingCfg)
	if err != nil {
		return nil, err
	}
	ready := false
	defer func() {
		if !ready {
			_ = components.Close()
		}
	}()
	db, err := sqlite.Open(ctx, sqlite.Config{Path: path, Space: components.space(), AllowSpaceChanges: true})
	if err != nil {
		return nil, fmt.Errorf("open memory database: %w", err)
	}
	defer func() {
		if !ready {
			_ = db.Close()
		}
	}()
	raw, err := write.NewRaw(db)
	if err != nil {
		return nil, err
	}
	lexical, err := retrieve.NewBM25(retrieve.BM25Config{Repository: db})
	if err != nil {
		return nil, err
	}
	browse, err := retrieve.NewRepository(db)
	if err != nil {
		return nil, err
	}
	ranked, err := components.newRetriever(db, lexical)
	if err != nil {
		return nil, err
	}
	indexer, err := components.newIndexer(db)
	if err != nil {
		return nil, err
	}
	retriever := memoryRetriever{ranked: ranked, recent: browse}
	layers := []gomemory.LayerSpec{
		{Name: projectLayer, Writer: raw, Retriever: retriever},
		{Name: workingLayer, Writer: raw, Retriever: retriever},
		{Name: episodicLayer, Writer: raw, Retriever: retriever},
		{Name: semanticLayer, Writer: raw, Retriever: retriever},
		{Name: proceduralLayer, Writer: raw, Retriever: retriever},
	}
	engines := make(map[string]*gomemory.Engine, len(layers))
	graphWalks := make(map[string]*retrieve.Walk, len(graphMemoryLayers))
	for _, layer := range layers {
		engine, err := gomemory.New(gomemory.Config{Layers: layers, WritePlan: write.To(layer.Name), ReadPlan: read.From(layer.Name)})
		if err != nil {
			return nil, err
		}
		engines[layer.Name] = engine
		if graphMemoryLayer(layer.Name) {
			walk, err := newMemoryGraphWalk(retriever, db, db)
			if err != nil {
				return nil, err
			}
			graphWalks[layer.Name] = walk
		}
	}
	bgCtx, cancel := context.WithCancel(context.Background())
	runtime := &memoryRuntime{store: db, engines: engines, graphWalks: graphWalks, graphQueued: make(map[gomemory.Partition]bool), projectID: projectMemoryID(workDir), path: path, embeddings: components, indexer: indexer, ctx: bgCtx, cancel: cancel}
	ready = true
	for _, layer := range graphMemoryLayers {
		partition := gomemory.Partition{Scope: runtime.scope(workDir, "", layer), Layer: layer}
		runtime.scheduleMemoryGraph(partition)
	}
	if indexer != nil {
		runtime.background(func(ctx context.Context) {
			for {
				if err := runtime.backfillVectors(ctx); err == nil {
					return
				} else {
					jevLog("memory vector backfill incomplete; retrying: " + err.Error())
				}
				timer := time.NewTimer(30 * time.Second)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
		})
	}
	return runtime, nil
}

// Browsing recent records is distinct from ranked text/vector search.
type memoryRetriever struct{ ranked, recent gomemory.Retriever }

func (r memoryRetriever) Retrieve(ctx context.Context, req gomemory.RetrieveRequest) ([]gomemory.Candidate, error) {
	if strings.TrimSpace(req.Text) == "" {
		return r.recent.Retrieve(ctx, req)
	}
	items, err := r.ranked.Retrieve(ctx, req)
	if err != nil || len(items) > 0 {
		return items, err
	}
	return r.recent.Retrieve(ctx, req)
}

func (m *memoryRuntime) backfillVectors(ctx context.Context) error {
	const pageSize = 64
	for {
		records, err := m.store.ListMissingVectors(ctx, m.embeddings.space(), pageSize)
		if err != nil {
			return err
		}
		if len(records) == 0 {
			return nil
		}
		for start := 0; start < len(records); {
			partition := records[start].Ref.Partition
			end := start + 1
			for end < len(records) && records[end].Ref.Partition == partition {
				end++
			}
			batch := records[start:end]
			operationID := fmt.Sprintf("backfill:%s:%s:%d", m.embeddings.space().ID, batch[0].Ref.ID, batch[0].Version)
			if _, err := m.indexer.Index(ctx, write.IndexRequest{OperationID: operationID, Partition: partition, Memories: batch}); err != nil {
				return fmt.Errorf("index %s/%s: %w", partition.Layer, batch[0].Ref.ID, err)
			}
			start = end
		}
	}
}

func (m *memoryRuntime) background(run func(context.Context)) bool {
	m.bgMu.Lock()
	defer m.bgMu.Unlock()
	if m.closing {
		return false
	}
	m.jobs.Add(1)
	go func() { defer m.jobs.Done(); run(m.ctx) }()
	return true
}

func (m *memoryRuntime) close() error {
	if m == nil {
		return nil
	}
	m.bgMu.Lock()
	m.closing = true
	m.cancel()
	m.bgMu.Unlock()
	m.jobs.Wait()
	err := m.store.Close()
	if closeErr := m.embeddings.Close(); err == nil {
		err = closeErr
	}
	return err
}

func (m *memoryRuntime) scope(workDir, sessionID, layer string) gomemory.Scope {
	if layer == workingLayer {
		return gomemory.Scope{Tenant: "solcode", Namespace: projectMemoryID(workDir), OwnerType: "session", OwnerID: sessionID}
	}
	return gomemory.Scope{Tenant: "solcode", Namespace: "project", OwnerType: "project", OwnerID: projectMemoryID(workDir)}
}

func truncateMemoryText(text string, maxRunes int) string {
	runes := []rune(text)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes])
	}
	return text
}

func projectMemoryID(workDir string) string {
	abs, err := filepath.Abs(workDir)
	if err != nil {
		abs = filepath.Clean(workDir)
	}
	sum := sha256.Sum256([]byte(filepath.Clean(abs)))
	return hex.EncodeToString(sum[:])
}

func (a *App) projectMemoryContext(ctx context.Context, workDir string) (string, error) {
	if a == nil || a.memory == nil || !a.Config.Memory.Enabled {
		return "", nil
	}
	if workDir == "" {
		workDir = a.Config.WorkDir
	}
	partition := gomemory.Partition{Scope: a.memory.scope(workDir, "", projectLayer), Layer: projectLayer}
	items, err := a.memory.store.List(ctx, partition)
	if err != nil {
		return "", err
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Ref.ID < items[j].Ref.ID })
	now := time.Now()
	seen := make(map[string]bool)
	var lines []string
	for _, item := range items {
		text := strings.TrimSpace(item.Content)
		if item.Ref.Partition != partition || !item.VisibleAt(now) || text == "" || seen[text] {
			continue
		}
		seen[text] = true
		lines = append(lines, "- "+text)
	}
	// Rules are a complete project snapshot, not a ranked retrieval result.
	// Never silently drop rules to fit the conversation retrieval budget.
	return strings.Join(lines, "\n"), nil
}

// Only an explicit synopsis or structured metadata may enter a model request.
// A body prefix can expose an entire short record or raw turn JSON.
func memoryIndexSummary(item gomemory.Memory) string {
	var summary string
	_ = json.Unmarshal(item.Attributes["summary"], &summary)
	summary = strings.Join(strings.Fields(summary), " ")
	if summary == "" || summary == strings.Join(strings.Fields(item.Content), " ") || memorymodel.LooksSensitive(summary) {
		summary = string(item.Kind)
		var turn int
		if json.Unmarshal(item.Attributes["turn"], &turn) == nil && turn > 0 {
			summary = fmt.Sprintf("Completed turn %d", turn)
		}
		var tags []string
		if json.Unmarshal(item.Attributes["tags"], &tags) == nil && len(tags) > 0 {
			text := strings.Join(strings.Fields(strings.Join(tags[:min(3, len(tags))], ", ")), " ")
			if text != "" && !memorymodel.LooksSensitive(text) && text != strings.TrimSpace(item.Content) {
				summary += " · " + text
			}
		}
	}
	if len([]rune(summary)) > 80 {
		return truncateMemoryText(summary, 79) + "…"
	}
	return summary
}

func (a *App) retrieveGomemoryContext(ctx context.Context, query string, current *session.Session) ([]engine.ContextItem, error) {
	if a == nil || a.memory == nil || !a.Config.Memory.Enabled || current == nil {
		return nil, nil
	}
	sessionID := string(current.Metadata.ID)
	workDir := current.Metadata.WorkDir
	if workDir == "" {
		workDir = a.Config.WorkDir
	}
	layers := []string{workingLayer, semanticLayer, proceduralLayer, episodicLayer}
	limit := a.Config.Memory.RetrievalLimit
	if limit <= 0 {
		limit = 4
	}
	limit = min(limit, 4)
	budget := a.memoryRetrievalTokenBudget()
	if budget <= 0 {
		budget = 512
	}
	budget = min(budget, 512)
	// Query every layer before spending either the result or context budget.
	candidates := make([][]gomemory.Memory, len(layers))
	used := make([][]bool, len(layers))
	active := 0
	allowCross := sessionAllowsCrossSessionMemory(current)
	for i, layer := range layers {
		q := query
		if layer == workingLayer {
			q = ""
		}
		items, err := a.memory.recallAuthorized(ctx, layer, a.memory.scope(workDir, sessionID, layer), q, limit, sessionID, layer == workingLayer || allowCross)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if strings.TrimSpace(item.Content) == "" || (layer != workingLayer && !allowCross && itemHasForeignSource(item, sessionID)) {
				continue
			}
			candidates[i] = append(candidates[i], item)
		}
		used[i] = make([]bool, len(candidates[i]))
		if len(candidates[i]) > 0 {
			active++
		}
	}
	out := make([]engine.ContextItem, 0, limit)
	if active == 0 {
		return out, nil
	}
	represented := make([]bool, len(layers))
	// Only candidate summaries enter the conversation; full records stay behind IDs.
	take := func(layer int, allowance int) bool {
		if len(out) >= limit || allowance <= 0 {
			return false
		}
		for i, item := range candidates[layer] {
			if used[layer][i] {
				continue
			}
			content := memoryIndexSummary(item)
			// Include the complete identifier and display framing in the budget.
			index := engine.ContextItem{Title: layers[layer], Content: content, Source: item.Ref.ID, Importance: 0.7}
			cost := max(engine.MemoryContextTokens([]engine.ContextItem{index})+1, len([]rune(content))+len([]rune(item.Ref.ID))+len([]rune(layers[layer]))+10)
			if content == "" || cost > allowance {
				continue
			}
			out = append(out, index)
			budget -= cost
			used[layer][i] = true
			represented[layer] = true
			return true
		}
		return false
	}
	// Reserve a first share for every nonempty layer before reusing unused space.
	share := budget / min(active, limit)
	for i := range layers {
		take(i, min(share, budget))
	}
	// A complete candidate may exceed its first share but fit the unused balance.
	for i := range layers {
		if !represented[i] {
			take(i, budget)
		}
	}
	for len(out) < limit {
		progress := false
		for i := range layers {
			if take(i, budget) {
				progress = true
			}
		}
		if !progress {
			break
		}
	}
	return out, nil
}

func (a *App) rememberCompletedTurn(ctx context.Context, current *session.Session, prompt, assistant string) error {
	if a == nil || a.memory == nil || !a.Config.Memory.Enabled || current == nil {
		return nil
	}
	prompt = truncateMemoryText(strings.TrimSpace(prompt), 3000)
	assistant = truncateMemoryText(strings.TrimSpace(assistant), 3000)
	if prompt == "" && assistant == "" {
		return nil
	}
	if memorymodel.LooksSensitive(prompt) || memorymodel.LooksSensitive(assistant) {
		return nil
	}
	m := a.memory
	sessionID := string(current.Metadata.ID)
	workDir := current.Metadata.WorkDir
	if workDir == "" {
		workDir = a.Config.WorkDir
	}
	turn, _ := a.checkpointTurnAndFiles(sessionID, workDir)
	payload, _ := json.Marshal(map[string]string{"prompt": prompt, "response": assistant})
	source := gomemory.SourceRef{ID: fmt.Sprintf("%s:%d", sessionID, turn), Role: "completed_turn"}
	attrs := map[string]json.RawMessage{"turn": json.RawMessage(fmt.Sprintf("%d", turn))}
	if _, err := m.remember(ctx, workingLayer, m.scope(workDir, sessionID, workingLayer), gomemory.KindRaw, string(payload), attrs, []gomemory.SourceRef{source}); err != nil {
		return err
	}
	episode, err := m.remember(ctx, episodicLayer, m.scope(workDir, sessionID, episodicLayer), gomemory.KindRaw, string(payload), attrs, []gomemory.SourceRef{source})
	if err != nil {
		return err
	}
	if !a.Config.OrganizerEnabled() && a.Client != nil {
		extractor := memorymodel.AnthropicExtractor{Client: a.Client, Model: memoryModelName(a.Config)}
		decide := memoryFactDecider(a.Client, memoryModelName(a.Config))
		allowCross := sessionAllowsCrossSessionMemory(current)
		m.background(func(parent context.Context) {
			runCtx, cancel := context.WithTimeout(parent, 90*time.Second)
			defer cancel()
			transcript := "user: " + prompt + "\nassistant: " + assistant
			facts, err := extractor.ExtractMemories(runCtx, memorymodel.ExtractionInput{SourceSessionID: sessionID, WorkDir: workDir, UserPrompt: prompt, Transcript: transcript, TriggerReason: "completed_turn"})
			if err != nil {
				jevLog("memory extraction failed: " + err.Error())
				return
			}
			var drafts []gomemory.Draft
			for _, fact := range facts {
				if !fact.ShouldStore || fact.Confidence < 0.6 || strings.TrimSpace(fact.CanonicalText) == "" || memorymodel.LooksSensitive(fact.CanonicalText) || fact.Kind == gomemory.KindProcedure {
					continue
				}
				tags, _ := json.Marshal(fact.Tags)
				attrs := map[string]json.RawMessage{"tags": tags}
				sources := []gomemory.SourceRef{{ID: source.ID, Role: source.Role, Memory: &episode.Ref, Version: episode.Version}}
				switch fact.Kind {
				case "rule", "habit", gomemory.KindPreference:
					if !organizer.ProjectConventionEvidence(string(fact.Kind), fact.CanonicalText, fact.UserEvidence, prompt) {
						continue
					}
					attrs["project_kind"], _ = json.Marshal(string(fact.Kind))
					kind := gomemory.KindFact
					if fact.Kind == gomemory.KindPreference {
						kind = gomemory.KindPreference
					}
					if _, err := m.remember(runCtx, projectLayer, m.scope(workDir, sessionID, projectLayer), kind, fact.CanonicalText, attrs, sources); err != nil {
						jevLog("project memory extraction failed: " + err.Error())
					}
					continue
				case gomemory.KindFact, gomemory.KindEvent:
				default:
					continue
				}
				drafts = append(drafts, gomemory.Draft{Kind: fact.Kind, Content: fact.CanonicalText, Attributes: attrs, Sources: sources})
			}
			if len(drafts) == 0 {
				return
			}
			snapshots, err := m.resolveFacts(runCtx, m.scope(workDir, sessionID, semanticLayer), drafts, sessionID, allowCross, decide)
			if err != nil {
				jevLog("memory resolution failed: " + err.Error())
				return
			}
			m.indexCommitted(runCtx, snapshots)
		})
	}
	return nil
}

func (m *memoryRuntime) remember(ctx context.Context, layer string, scope gomemory.Scope, kind gomemory.Kind, text string, attrs map[string]json.RawMessage, sources []gomemory.SourceRef) (gomemory.Memory, error) {
	return m.rememberWithExpiry(ctx, layer, scope, kind, text, attrs, sources, nil)
}

func (m *memoryRuntime) rememberWithExpiry(ctx context.Context, layer string, scope gomemory.Scope, kind gomemory.Kind, text string, attrs map[string]json.RawMessage, sources []gomemory.SourceRef, expires *time.Time) (gomemory.Memory, error) {
	text = strings.TrimSpace(text)
	if layer == workingLayer && expires == nil {
		expiry := time.Now().Add(24 * time.Hour)
		expires = &expiry
	}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	if layer == semanticLayer {
		records, err := m.store.List(ctx, gomemory.Partition{Scope: scope, Layer: layer})
		if err != nil {
			return gomemory.Memory{}, err
		}
		for _, record := range records {
			if record.VisibleAt(time.Now()) && record.Kind == kind && strings.EqualFold(record.Content, text) && reflect.DeepEqual(record.Sources, sources) {
				return record, nil
			}
		}
	}
	engine := m.engines[layer]
	if engine == nil {
		return gomemory.Memory{}, fmt.Errorf("unknown memory layer %q", layer)
	}
	result, err := engine.Remember(ctx, gomemory.RememberRequest{Scope: scope, Content: text, Kind: kind, Attributes: attrs, Sources: sources, ExpiresAt: expires})
	if err != nil {
		return gomemory.Memory{}, err
	}
	if len(result.Memories) == 0 {
		return gomemory.Memory{}, fmt.Errorf("memory write to %s produced no record", layer)
	}
	m.indexCommitted(ctx, result.Memories)
	return result.Memories[0], nil
}

// Index failure does not turn an already committed record into a failed write.
func (m *memoryRuntime) indexCommitted(ctx context.Context, records []gomemory.Memory) {
	if len(records) == 0 {
		return
	}
	if m.indexer != nil {
		_, err := m.indexer.Index(ctx, write.IndexRequest{OperationID: fmt.Sprintf("index:%s:%d", records[0].Ref.ID, records[0].Version), Partition: records[0].Ref.Partition, Memories: records})
		if err != nil {
			jevLog("memory index failed; text record retained: " + err.Error())
		}
	}
	for _, record := range records {
		m.scheduleMemoryGraph(record.Ref.Partition)
	}
}

func (m *memoryRuntime) recall(ctx context.Context, layer string, scope gomemory.Scope, query string, limit int) ([]gomemory.Memory, error) {
	if graphMemoryLayer(layer) && strings.TrimSpace(query) != "" {
		return m.recallGraph(ctx, layer, scope, query, limit, nil, m.store)
	}
	engine := m.engines[layer]
	if engine == nil {
		return nil, fmt.Errorf("unknown memory layer %q", layer)
	}
	result, err := engine.Recall(ctx, gomemory.Query{Scope: scope, Text: query, Limit: limit})
	if err != nil {
		return nil, err
	}
	items := make([]gomemory.Memory, 0, len(result.Candidates))
	for _, candidate := range result.Candidates {
		items = append(items, candidate.Memory)
	}
	return items, nil
}
