package read_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/read"
)

type evidenceDocument struct {
	Memories []struct {
		ID   int
		Text string
	}
	Relations []struct {
		From, To    int
		Type, Basis string
	}
	Paths [][]int
}

func evidenceFixture() (memory.RetrieveRequest, memory.RecallResult, map[memory.MemoryRef]memory.Memory) {
	a := contextRecord("facts", "a", "设备甲使用协议乙。原始内容 <tag> & 保留。")
	b := contextRecord("facts", "b", "协议乙依赖服务丙，这份记录是必要中间依据。")
	c := contextRecord("facts", "c", "服务丙运行在区域丁。目标事实保持原文。")
	x := contextRecord("facts", "x", "独立的简短事实。")
	for _, m := range []*memory.Memory{&a, &b, &c, &x} {
		m.Sources = []memory.SourceRef{{ID: "source-" + m.Ref.ID, Role: "user"}}
	}
	edges := []memory.Relation{{From: contextRef(b), To: contextRef(a), Type: "protocol/required-by", Basis: "host configuration <raw> & exact", Strength: 1}, {From: contextRef(b), To: contextRef(c), Type: "runtime/depends-on", Basis: "host declared runtime dependency", Strength: .5}}
	result := memory.RecallResult{Candidates: []memory.Candidate{{Memory: c.Clone(), RawScore: 1}, {Memory: x.Clone(), RawScore: 5}}, Subgraph: &memory.Subgraph{Nodes: []memory.Memory{a, b, c, x}, Edges: edges, Paths: []memory.GraphPath{{Query: "dependency question", Nodes: []memory.VersionedRef{contextRef(a), contextRef(b), contextRef(c)}, Edges: []int{0, 1}, Score: 20, Scored: true}, {Query: "dependency question", Nodes: []memory.VersionedRef{contextRef(c)}, Rank: 9, Score: 1, Scored: true}, {Query: "dependency question", Nodes: []memory.VersionedRef{contextRef(x)}, Rank: 1, Score: 5, Scored: true}}}}
	records := map[memory.MemoryRef]memory.Memory{}
	for _, m := range result.Subgraph.Nodes {
		records[m.Ref] = m.Clone()
	}
	return memory.RetrieveRequest{Query: memory.Query{Scope: contextScope(), Text: "dependency question", Limit: 4}, Layer: "facts"}, result, records
}
func evidenceReader(records map[memory.MemoryRef]memory.Memory) contextGetFunc {
	return contextGetFunc(func(ctx context.Context, ref memory.MemoryRef) (memory.Memory, error) {
		if err := ctx.Err(); err != nil {
			return memory.Memory{}, err
		}
		m, ok := records[ref]
		if !ok {
			return memory.Memory{}, memory.ErrNotFound
		}
		return m.Clone(), nil
	})
}
func evidenceReason(out read.EvidenceContext, reason string) bool {
	for _, value := range out.StopReasons {
		if value == reason {
			return true
		}
	}
	return false
}
func evidenceDecode(t *testing.T, out read.EvidenceContext) evidenceDocument {
	t.Helper()
	var document evidenceDocument
	if err := json.Unmarshal([]byte(out.Text), &document); err != nil {
		t.Fatal(err)
	}
	if utf8.RuneCountInString(out.Text) != out.Chars {
		t.Fatalf("rendered JSON character count mismatches: %d %d", utf8.RuneCountInString(out.Text), out.Chars)
	}
	for i, m := range document.Memories {
		if m.ID != i+1 || m.Text != out.Graph.Nodes[i].Content {
			t.Fatal("rendered record diverges from raw graph node")
		}
	}
	return document
}

func TestEvidenceContextDoesNotReinsertRecordExpiringDuringBatchRead(t *testing.T) {
	req, result, records := evidenceFixture()
	target := result.Candidates[0].Memory.Ref
	expiry := time.Now().Add(20 * time.Millisecond)
	for i := range result.Subgraph.Nodes {
		if result.Subgraph.Nodes[i].Ref == target {
			result.Subgraph.Nodes[i].ExpiresAt = &expiry
			records[target] = result.Subgraph.Nodes[i].Clone()
			result.Candidates[0].Memory = result.Subgraph.Nodes[i].Clone()
		}
	}
	baseReader := evidenceReader(records)
	reader := contextGetFunc(func(ctx context.Context, ref memory.MemoryRef) (memory.Memory, error) {
		if ref.ID == "x" {
			time.Sleep(40 * time.Millisecond)
		}
		return baseReader.Get(ctx, ref)
	})
	out, err := read.BuildEvidenceContext(context.Background(), reader, req, result, read.EvidenceContextConfig{MaxChars: 12000, MaxNodes: 4})
	if err != nil {
		t.Fatal(err)
	}
	if !evidenceReason(out, "records_changed") {
		t.Fatal("mid-read expiry was not reported")
	}
	for _, node := range out.Graph.Nodes {
		if node.Ref == target {
			t.Fatal("expired record reinserted from pre-filter cache")
		}
	}
	if strings.Contains(out.Text, result.Candidates[0].Memory.Content) {
		t.Fatal("expired body sent to answer context")
	}
}

func TestEvidenceContextPacksWholeScoredChainWithOriginalBodiesAndRelations(t *testing.T) {
	req, result, records := evidenceFixture()
	projected := result.Subgraph.Project(result.Candidates)
	if len(projected.Paths) != 3 || projected.Paths[0].Score != 20 || !projected.Paths[0].Scored || projected.Paths[1].Rank != 9 {
		t.Fatal("projection discarded path scoring or direct origin rank")
	}
	out, err := read.BuildEvidenceContext(context.Background(), evidenceReader(records), req, result, read.EvidenceContextConfig{MaxChars: 12000, MaxNodes: 4})
	if err != nil {
		t.Fatal(err)
	}
	document := evidenceDecode(t, out)
	if out.Truncated || len(out.Graph.Nodes) != 4 || len(document.Relations) != 2 || len(document.Paths) != 1 || !reflect.DeepEqual(document.Paths[0], []int{1, 2, 3}) {
		t.Fatalf("whole chain context incomplete: %+v", out)
	}
	if document.Relations[0].From != 2 || document.Relations[0].To != 1 || document.Relations[0].Type != "protocol/required-by" || document.Relations[0].Basis != result.Subgraph.Edges[0].Basis {
		t.Fatal("stored orientation/type/basis was rewritten")
	}
	if len(out.Graph.Paths) != 2 || len(out.Graph.Paths[0].Edges) != 2 || out.Graph.Paths[0].Score != 20 || out.Graph.Paths[1].Rank != 1 {
		t.Fatal("highest scoring complete chain was not selected")
	}
	bodies := 0
	for _, m := range out.Graph.Nodes {
		bodies += utf8.RuneCountInString(m.Content)
		if !reflect.DeepEqual(m, records[m.Ref]) {
			t.Fatal("prompt rendering changed authoritative memory")
		}
	}
	if out.Chars <= bodies || len(out.Text) == out.Chars || !strings.Contains(out.Text, `\u003c`) || !strings.Contains(out.Text, `\u0026`) {
		t.Fatal("JSON/Unicode metadata overhead not included in budget")
	}
	out.Graph.Nodes[0].Content = "mutated"
	out.Graph.Nodes[0].Sources[0].ID = "mutated"
	out.Graph.Paths[0].Nodes[0].Ref.ID = "mutated"
	out.Graph.Paths[0].Score = -1
	out.Graph.Edges[0].Basis = "mutated"
	if result.Subgraph.Nodes[0].Content == "mutated" || result.Subgraph.Nodes[0].Sources[0].ID == "mutated" || result.Subgraph.Paths[0].Nodes[0].Ref.ID == "mutated" || result.Subgraph.Paths[0].Score != 20 || result.Subgraph.Edges[0].Basis == "mutated" {
		t.Fatal("context graph aliases input snapshots")
	}
	again, err := read.BuildEvidenceContext(context.Background(), evidenceReader(records), req, result, read.EvidenceContextConfig{MaxChars: 12000, MaxNodes: 4})
	if err != nil || again.Graph.Nodes[0].Content == "mutated" {
		t.Fatal("mutating one result changed subsequent calls", err)
	}
}

func TestEvidenceContextRejectsWholeOverBudgetChainThenFitsOtherEvidence(t *testing.T) {
	req, result, records := evidenceFixture()
	chainOnly := result
	chainOnly.Candidates = result.Candidates[:1]
	whole, err := read.BuildEvidenceContext(context.Background(), evidenceReader(records), req, chainOnly, read.EvidenceContextConfig{MaxChars: 12000, MaxNodes: 3})
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"characters", "nodes"} {
		t.Run(mode, func(t *testing.T) {
			config := read.EvidenceContextConfig{MaxChars: whole.Chars - 1, MaxNodes: 4}
			reason := "context_chars"
			if mode == "nodes" {
				config.MaxChars = 12000
				config.MaxNodes = 2
				reason = "node_limit"
			}
			out, err := read.BuildEvidenceContext(context.Background(), evidenceReader(records), req, result, config)
			if err != nil {
				t.Fatal(err)
			}
			document := evidenceDecode(t, out)
			if !out.Truncated || !evidenceReason(out, reason) || out.Chars > config.MaxChars || len(out.Graph.Nodes) != 1 || out.Graph.Nodes[0].Ref.ID != "x" || len(document.Relations) != 0 || len(document.Paths) != 0 {
				t.Fatalf("half a chain survived or fitting independent evidence was lost: %+v", out)
			}
			if len(document.Memories) != 1 || document.Memories[0].Text != records[out.Graph.Nodes[0].Ref].Content {
				t.Fatal("body was truncated to force a chain into budget")
			}
		})
	}
	exact, err := read.BuildEvidenceContext(context.Background(), evidenceReader(records), req, chainOnly, read.EvidenceContextConfig{MaxChars: whole.Chars, MaxNodes: 3})
	if err != nil || exact.Text != whole.Text || exact.Truncated {
		t.Fatal("exact total JSON boundary did not admit complete chain", err)
	}
}

func TestEvidenceContextKeepsKeyHitAndDeduplicatesSharedSupport(t *testing.T) {
	req, result, records := evidenceFixture()
	out, err := read.BuildEvidenceContext(context.Background(), evidenceReader(records), req, result, read.EvidenceContextConfig{MaxChars: 12000, MaxNodes: 3, AnchorCount: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Graph.Nodes) != 3 || out.Graph.Nodes[0].Ref.ID != "c" || len(out.Graph.Edges) != 2 || len(out.Graph.Paths) != 1 {
		t.Fatalf("key hit or shared complete support was displaced: %+v", out)
	}
	seen := map[memory.MemoryRef]bool{}
	for _, m := range out.Graph.Nodes {
		if seen[m.Ref] {
			t.Fatal("shared key hit rendered twice")
		}
		seen[m.Ref] = true
	}
	document := evidenceDecode(t, out)
	if !reflect.DeepEqual(document.Paths, [][]int{{2, 3, 1}}) {
		t.Fatalf("path labels were not remapped to actual context order: %+v", document.Paths)
	}
}

func TestEvidenceContextRechecksAndRemovesInvalidBridgePaths(t *testing.T) {
	for _, mode := range []string{"updated", "expired", "deleted", "missing", "forged"} {
		t.Run(mode, func(t *testing.T) {
			req, result, records := evidenceFixture()
			bridge := result.Subgraph.Nodes[1].Clone()
			switch mode {
			case "updated":
				bridge.Version++
				records[bridge.Ref] = bridge
			case "expired":
				past := time.Now().Add(-time.Hour)
				bridge.ExpiresAt = &past
				records[bridge.Ref] = bridge
			case "deleted":
				bridge.Status = memory.StatusDeleted
				records[bridge.Ref] = bridge
			case "missing":
				delete(records, bridge.Ref)
			case "forged":
				bridge.Content = "same version, different body"
				records[bridge.Ref] = bridge
			}
			reads := map[memory.MemoryRef]int{}
			reader := contextGetFunc(func(ctx context.Context, ref memory.MemoryRef) (memory.Memory, error) {
				reads[ref]++
				return evidenceReader(records).Get(ctx, ref)
			})
			out, err := read.BuildEvidenceContext(context.Background(), reader, req, result, read.EvidenceContextConfig{MaxChars: 12000, MaxNodes: 4})
			if mode == "forged" {
				if !errors.Is(err, memory.ErrInvalid) {
					t.Fatalf("forged raw bridge accepted: %+v %v", out, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(reads) != len(result.Subgraph.Nodes) || !out.Truncated || !evidenceReason(out, "records_changed") || len(out.Graph.Edges) != 0 {
				t.Fatalf("bridge was not rechecked or its relations survived: %+v", out)
			}
			for _, m := range out.Graph.Nodes {
				if m.Ref == bridge.Ref {
					t.Fatal("invalid bridge rendered")
				}
			}
			for _, path := range out.Graph.Paths {
				if len(path.Edges) > 0 {
					t.Fatal("broken route retained")
				}
			}
			document := evidenceDecode(t, out)
			if len(document.Relations) != 0 || len(document.Paths) != 0 || len(document.Memories) != 2 {
				t.Fatal("valid standalone targets were dropped or dangling path retained")
			}
		})
	}
}

func TestEvidenceContextRejectsForeignForgedAndNonfiniteInputs(t *testing.T) {
	for _, mode := range []string{"tenant", "namespace", "owner-type", "owner-id", "layer", "candidate", "score"} {
		t.Run(mode, func(t *testing.T) {
			req, result, records := evidenceFixture()
			switch mode {
			case "tenant":
				result.Subgraph.Nodes[0].Ref.Partition.Scope.Tenant = "other"
			case "namespace":
				result.Subgraph.Nodes[0].Ref.Partition.Scope.Namespace = "other"
			case "owner-type":
				result.Subgraph.Nodes[0].Ref.Partition.Scope.OwnerType = "session"
			case "owner-id":
				result.Subgraph.Nodes[0].Ref.Partition.Scope.OwnerID = "other"
			case "layer":
				result.Subgraph.Nodes[0].Ref.Partition.Layer = "other"
			case "candidate":
				result.Candidates[0].Memory.Content = "forged candidate"
			case "score":
				result.Subgraph.Paths[0].Score = math.NaN()
			}
			out, err := read.BuildEvidenceContext(context.Background(), evidenceReader(records), req, result, read.EvidenceContextConfig{MaxChars: 12000, MaxNodes: 4})
			if !errors.Is(err, memory.ErrInvalid) || len(out.Graph.Nodes) != 0 || out.Text != "" {
				t.Fatalf("invalid evidence leaked into context: %+v %v", out, err)
			}
		})
	}
}

func TestEvidenceContextStandaloneFallbackAndCancellation(t *testing.T) {
	req, result, records := evidenceFixture()
	result.Subgraph = nil
	result.Candidates = result.Candidates[:1]
	out, err := read.BuildEvidenceContext(context.Background(), evidenceReader(records), req, result, read.EvidenceContextConfig{MaxChars: 12000, MaxNodes: 1})
	if err != nil {
		t.Fatal(err)
	}
	document := evidenceDecode(t, out)
	if len(document.Memories) != 1 || len(out.Graph.Edges) != 0 || len(out.Graph.Paths) != 0 {
		t.Fatal("plain recall invented graph provenance")
	}
	tiny, err := read.BuildEvidenceContext(context.Background(), evidenceReader(records), req, result, read.EvidenceContextConfig{MaxChars: 2, MaxNodes: 1})
	if err != nil || tiny.Text != "{}" || tiny.Chars != 2 || !evidenceReason(tiny, "context_chars") || len(tiny.Graph.Nodes) != 0 {
		t.Fatalf("empty fallback exceeded budget: %+v %v", tiny, err)
	}
	for _, alreadyCancelled := range []bool{false, true} {
		t.Run(map[bool]string{false: "during-read", true: "before-read"}[alreadyCancelled], func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if alreadyCancelled {
				cancel()
			}
			reads := 0
			reader := contextGetFunc(func(context.Context, memory.MemoryRef) (memory.Memory, error) {
				reads++
				cancel()
				return memory.Memory{}, context.Canceled
			})
			out, err := read.BuildEvidenceContext(ctx, reader, req, result, read.EvidenceContextConfig{MaxChars: 12000, MaxNodes: 1})
			if !errors.Is(err, context.Canceled) || out.Text != "" || len(out.Graph.Nodes) != 0 || (alreadyCancelled && reads != 0) {
				t.Fatalf("cancellation was swallowed: %+v %v", out, err)
			}
		})
	}
}
